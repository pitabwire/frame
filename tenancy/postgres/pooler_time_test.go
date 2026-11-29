package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

// A time.Time binds to timestamp, timestamptz and date parameters as the
// typed exec modes (and Frame v2) bind it: timestamp and date take its wall
// clock in its own location, timestamptz the instant. In the untyped modes
// pgx encodes it as UTC text, which a timestamp or date parameter would
// store as UTC wall time, so the stored value depended on the exec mode
// and on the other arguments of the statement.

type timeCase struct {
	name string
	t    time.Time
}

func timeCases() []timeCase {
	nairobi := time.FixedZone("EAT", 3*60*60)
	lmt := time.FixedZone("LMT", 2*60*60+27*60+16)
	west := time.FixedZone("W", -(9*60*60 + 30*60))
	return []timeCase{
		{"offset crossing midnight", time.Date(2026, 11, 29, 1, 30, 0, 123456789, nairobi)},
		{"negative offset", time.Date(2026, 2, 28, 20, 0, 0, 0, west)},
		{"offset with seconds", time.Date(1890, 6, 1, 0, 10, 5, 0, lmt)},
		{"utc", time.Date(2026, 11, 29, 23, 59, 59, 999999000, time.UTC)},
		{"local zone", time.Date(2026, 7, 1, 0, 0, 0, 0, time.Local)},
		{"year above 9999", time.Date(12000, 1, 1, 2, 0, 0, 0, nairobi)},
		{"BC", time.Date(-43, 3, 15, 1, 0, 0, 0, nairobi)},
	}
}

// wallText is t's wall clock as Postgres prints a timestamp.
func wallText(t time.Time) string {
	year, bc := t.Year(), ""
	if year <= 0 {
		year, bc = 1-year, " BC"
	}
	s := fmt.Sprintf("%04d-%s", year, t.Format("01-02 15:04:05.999999"))
	return strings.TrimSuffix(s, ".") + bc
}

// wallDate is t's wall-clock date as Postgres prints a date.
func wallDate(t time.Time) string {
	w := wallText(t)
	date, _, _ := strings.Cut(w, " ")
	if strings.HasSuffix(w, " BC") {
		return date + " BC"
	}
	return date
}

func (s *PoolerSuite) ensureTimeTables() {
	ctx := s.T().Context()
	admin := s.open(s.admin, nil, dialect.ConnectionOptions{MaxOpen: 2}, false)
	for _, t := range []string{"time_docs", "time_plain"} {
		s.Require().NoError(admin.Exec(`CREATE TABLE IF NOT EXISTS ` + t + ` (
			id bigserial PRIMARY KEY, tenant_id text, partition_id text, name text UNIQUE,
			ts timestamp, tstz timestamptz, d date, doc jsonb)`).Error)
		s.Require().NoError(admin.Exec(`GRANT SELECT, INSERT, UPDATE, DELETE ON ` + t + ` TO ` + poolerAppUser).Error)
	}
	s.Require().NoError(tenpg.New().Install(ctx, admin, []tenancy.ModelInfo{
		{Table: "time_docs", TenantColumn: "tenant_id", PartitionColumn: "partition_id"},
	}))
	s.Require().NoError(admin.Exec(`GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO ` + poolerAppUser).Error)
}

// timeEnv is where a time binder writes one row.
type timeEnv struct {
	ctx                 context.Context
	db                  *sql.DB
	gdb                 *gorm.DB
	table, tenant, name string
}

func (e timeEnv) insert(ts, tstz, d, doc any) error {
	_, err := e.db.ExecContext(e.ctx, `INSERT INTO `+e.table+` (tenant_id, partition_id, name, ts, tstz, d, doc) `+
		`VALUES ($1, 'p', $2, $3, $4, $5, $6)`, e.tenant, e.name, ts, tstz, d, doc)
	return err
}

// timeBinders bind t in the ways an application does: alone, beside a
// composite argument (which sends the statement typed), as *time.Time, as
// a driver.Valuer (sql.NullTime), and through gorm.
func timeBinders() []struct {
	name string
	run  func(timeEnv, time.Time) error
} {
	return []struct {
		name string
		run  func(timeEnv, time.Time) error
	}{
		{"alone", func(e timeEnv, t time.Time) error { return e.insert(t, t, t, nil) }},
		{"beside a composite", func(e timeEnv, t time.Time) error {
			return e.insert(t, t, t, map[string]any{"k": 1})
		}},
		{"pointer", func(e timeEnv, t time.Time) error { return e.insert(&t, &t, &t, nil) }},
		{"sql.NullTime", func(e timeEnv, t time.Time) error {
			nt := sql.NullTime{Time: t, Valid: true}
			return e.insert(nt, nt, nt, nil)
		}},
		{"gorm", func(e timeEnv, t time.Time) error {
			return e.gdb.Table(e.table).Create(map[string]any{
				"tenant_id": e.tenant, "partition_id": "p", "name": e.name, "ts": t, "tstz": t, "d": t,
			}).Error
		}},
	}
}

// TestTimeParameters binds non-UTC times to timestamp, timestamptz and date
// columns in every exec mode, direct and behind transaction-mode PgBouncer,
// with the RLS provider (bound statements) and without one, and expects
// what the typed modes store.
func (s *PoolerSuite) TestTimeParameters() {
	s.ensureTimeTables()
	for _, target := range regressionTargets(s) {
		for _, mode := range execModes {
			for _, bound := range []bool{true, false} {
				prefix := target.name + "/" + mode + "/unbound"
				var prov *tenpg.Provider
				table := "time_plain"
				if bound {
					prefix = target.name + "/" + mode + "/bound"
					prov = tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed))
					table = "time_docs"
				}
				db := s.open(withExecMode(target.dsn, mode), prov, dialect.ConnectionOptions{MaxOpen: 2}, false)
				sqlDB, err := db.DB()
				s.Require().NoError(err)
				tenant := "time-" + prefix
				ctx := claimsFor(tenant)
				for _, binder := range timeBinders() {
					for _, tc := range timeCases() {
						s.Run(prefix+"/"+binder.name+"/"+tc.name, func() {
							name := prefix + "/" + binder.name + "/" + tc.name
							s.Require().NoError(binder.run(timeEnv{ctx: ctx, db: sqlDB, gdb: db.WithContext(ctx),
								table: table, tenant: tenant, name: name}, tc.t))
							s.checkStoredTime(ctx, sqlDB, table, name, tc.t)
						})
					}
				}
			}
		}
	}
}

func (s *PoolerSuite) checkStoredTime(ctx context.Context, db *sql.DB, table, name string, t time.Time) {
	var ts, d string
	var epoch float64
	s.Require().NoError(db.QueryRowContext(ctx,
		`SELECT ts::text, d::text, extract(epoch FROM tstz)::float8 FROM `+table+` WHERE name = $1`, name).
		Scan(&ts, &d, &epoch))
	s.Equal(wallText(t), ts, "timestamp stores the wall clock")
	s.Equal(wallDate(t), d, "date stores the wall-clock date")
	s.InDelta(float64(t.Truncate(time.Microsecond).UnixMicro())/1e6, epoch, 1e-6, "timestamptz stores the instant")

	var n int64
	s.Require().NoError(db.QueryRowContext(ctx,
		`SELECT count(*) FROM `+table+` WHERE name = $1 AND ts = $2 AND tstz = $3 AND d = $4`,
		name, t, t, t).Scan(&n))
	s.Equal(int64(1), n, "predicates match what was stored")
}
