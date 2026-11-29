package postgres_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

// The policy reads every setting, and checks the stamp, once per query
// (InitPlans), not once per row. A per-row function call costs scans
// several times over; this guards the policy shape against regressions.
func (s *PoolerSuite) TestPolicyEvaluatesBindingOncePerQuery() {
	db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 1}, false)
	var plan []string
	s.Require().NoError(db.WithContext(claimsFor(tenantName(1))).Raw(
		"EXPLAIN (ANALYZE, VERBOSE, COSTS OFF, TIMING OFF, SUMMARY OFF) SELECT count(*) FROM pooler_rows").
		Scan(&plan).Error)
	text := strings.Join(plan, "\n")
	s.NotContains(text, "app_tenancy_matches", "the policy must not call a per-row function:\n"+text)
	s.Contains(text, "app.tenancy_tx", "the stamp is checked:\n"+text)
	initPlans, filters := 0, 0
	for i, line := range plan {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Filter:") {
			filters++
			s.NotContains(trimmed, "current_setting", "no setting is read per row:\n"+text)
			s.Contains(trimmed, "InitPlan", text)
		}
		if !strings.HasPrefix(trimmed, "InitPlan") {
			continue
		}
		initPlans++
		s.Require().Less(i+1, len(plan), text)
		s.Contains(plan[i+1], "loops=1", "each InitPlan runs once per query:\n"+text)
	}
	s.Positive(filters, text)
	s.GreaterOrEqual(initPlans, 5, "stamp, global, tenant and both partition reads are InitPlans:\n"+text)
}

// Install replaces a policy left by an earlier Frame version (per-row
// app_tenancy_matches) on an existing table, and is idempotent.
func (s *PoolerSuite) TestInstallReplacesExistingPolicy() {
	admin := s.adminDB()
	for _, q := range []string{
		`DROP TABLE IF EXISTS v17_legacy`,
		`CREATE TABLE v17_legacy (id bigserial PRIMARY KEY, tenant_id text, partition_id text)`,
		`ALTER TABLE v17_legacy ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY app_tenancy_isolation ON v17_legacy FOR ALL
		 USING (app_tenancy_matches(tenant_id, partition_id)) WITH CHECK (app_tenancy_matches(tenant_id, partition_id))`,
	} {
		_, err := admin.Exec(q)
		s.Require().NoError(err, q)
	}
	adminGorm := s.open(s.adminDSNFor(s.direct), nil, dialect.ConnectionOptions{MaxOpen: 2}, false)
	models := []tenancy.ModelInfo{{Table: "v17_legacy", TenantColumn: "tenant_id", PartitionColumn: "partition_id"}}
	for range 2 {
		s.Require().NoError(tenpg.New().Install(context.Background(), adminGorm, models))
	}
	var n int
	var qual, check string
	s.Require().NoError(admin.QueryRow(`SELECT count(*), max(qual), max(with_check) FROM pg_policies
		WHERE tablename = 'v17_legacy'`).Scan(&n, &qual, &check))
	s.Equal(1, n)
	for _, expr := range []string{qual, check} {
		s.Contains(expr, "app_tenancy_bound()")
		s.NotContains(expr, "app_tenancy_matches")
	}
	_, err := admin.Exec(`DROP TABLE v17_legacy`)
	s.Require().NoError(err)
}

// app_tenancy_matches stays installed for custom policies that call it. It
// must stay fail-closed on stale (unstamped) settings.
func (s *PoolerSuite) TestCompatMatchesFunctionRequiresStamp() {
	plain := s.open(s.direct, nil, dialect.ConnectionOptions{MaxOpen: 1}, false)
	var ok bool
	s.Require().NoError(plain.Raw("SELECT set_config('app.tenancy_global', '1', false) IS NOT NULL").Scan(&ok).Error)
	s.Require().NoError(plain.Raw("SELECT app_tenancy_matches('tenant-1', 'p')").Scan(&ok).Error)
	s.False(ok)
}

// WITH HOLD cursors and temporary tables that keep rows past COMMIT stay on
// the server session. Behind a pooler another client, under other claims,
// can read them on the same backend, so they are refused under claims.
func (s *PoolerSuite) TestSessionPersistentDataRefusedUnderClaims() {
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		for _, mode := range []string{"exec", "cache_statement", "simple_protocol"} {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				ctx := claimsFor(tenantName(1))
				refused := []string{
					"CREATE TEMP TABLE v17_t1 (x int)",
					"CREATE TEMPORARY TABLE v17_t2 AS SELECT * FROM pooler_rows",
					"create local temp table v17_t3 (x int)",
					"SELECT * INTO TEMP v17_t4 FROM pooler_rows",
					"SELECT 1; CREATE TEMP TABLE v17_t5 AS SELECT * FROM pooler_rows",
					"EXPLAIN ANALYZE CREATE TEMP TABLE v17_t6 AS SELECT * FROM pooler_rows",
				}
				for _, q := range refused {
					err := db.WithContext(ctx).Exec(q).Error
					s.Require().ErrorIs(err, dialectpg.ErrSessionPersistentDataInBoundExec, q)
				}
				var rows []string
				s.Require().ErrorIs(db.WithContext(ctx).Raw("CREATE TEMP TABLE v17_t7 AS SELECT * FROM pooler_rows").
					Scan(&rows).Error, dialectpg.ErrSessionPersistentDataInBoundExec)
				s.Require().ErrorIs(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
					return tx.Exec("DECLARE v17c CURSOR WITH HOLD FOR SELECT tenant_id FROM pooler_rows").Error
				}), dialectpg.ErrSessionPersistentDataInBoundExec)

				s.assertSessionFreeVariantsWork(ctx, db)
			})
		}
	}
}

// assertSessionFreeVariantsWork checks that temporary tables dropped at
// COMMIT and cursors without WITH HOLD still work under claims.
func (s *PoolerSuite) assertSessionFreeVariantsWork(ctx context.Context, db *gorm.DB) {
	var rows []string
	s.Require().NoError(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, q := range []string{
			"CREATE TEMP TABLE v17_ok (x int) ON COMMIT DROP",
			"INSERT INTO v17_ok SELECT 1",
			"DECLARE v17nh CURSOR FOR SELECT tenant_id FROM pooler_rows",
		} {
			if err := tx.Exec(q).Error; err != nil {
				return err
			}
		}
		return tx.Raw("FETCH ALL FROM v17nh").Scan(&rows).Error
	}))
	s.Len(rows, poolerRowsPerTenant)
}

// Prepared statements (gorm PrepareStmt, database/sql Prepare) are checked
// against their SQL, not their name.
func (s *PoolerSuite) TestSessionPersistentDataRefusedForPreparedStatements() {
	db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 1}, false)
	sqlDB, err := db.DB()
	s.Require().NoError(err)
	ctx := claimsFor(tenantName(1))
	stmt, err := sqlDB.PrepareContext(
		ctx,
		"CREATE TEMP TABLE v17_prep AS SELECT * FROM pooler_rows WHERE tenant_id = $1",
	)
	s.Require().NoError(err)
	defer func() { _ = stmt.Close() }()
	_, err = stmt.ExecContext(ctx, tenantName(1))
	s.Require().ErrorIs(err, dialectpg.ErrSessionPersistentDataInBoundExec)
}

// Match-all contexts (migrations, AllowGlobal) are trusted code and may
// create session objects.
func (s *PoolerSuite) TestSessionPersistentDataAllowedUnderGlobal() {
	db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 1}, false)
	ctx := tenancy.WithFrameworkMigration(context.Background())
	s.Require().NoError(db.WithContext(ctx).Exec("CREATE TEMP TABLE v17_g AS SELECT * FROM pooler_rows").Error)
	var n int64
	s.Require().NoError(db.WithContext(ctx).Raw("SELECT count(*) FROM v17_g").Scan(&n).Error)
	s.Equal(int64(poolerTenants*poolerRowsPerTenant), n)
	s.Require().NoError(db.WithContext(ctx).Exec("DROP TABLE v17_g").Error)
	s.Require().NoError(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DECLARE v17gc CURSOR WITH HOLD FOR SELECT 1").Error; err != nil {
			return err
		}
		return nil
	}))
	s.Require().NoError(db.WithContext(ctx).Exec("CLOSE v17gc").Error)
}

// Reviewer reproduction: a WITH HOLD cursor declared by tenant-1 behind
// PgBouncer transaction mode was fetchable by tenant-2 on a shared backend.
func (s *PoolerSuite) TestHoldCursorAcrossClients() {
	a := s.open(s.txnPooler, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 1}, false)
	err := a.WithContext(claimsFor(tenantName(1))).Transaction(func(tx *gorm.DB) error {
		return tx.Exec("DECLARE v17x CURSOR WITH HOLD FOR SELECT tenant_id FROM pooler_rows").Error
	})
	s.Require().ErrorIs(err, dialectpg.ErrSessionPersistentDataInBoundExec)
	for i := range 8 {
		b := s.open(s.txnPooler, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
			dialect.ConnectionOptions{MaxOpen: 1}, false)
		var ts []string
		ferr := b.WithContext(claimsFor(tenantName(2))).Transaction(func(tx *gorm.DB) error {
			return tx.Raw("FETCH ALL FROM v17x").Scan(&ts).Error
		})
		s.Require().Error(ferr, "attempt %d", i)
		s.Empty(ts, "attempt %d", i)
	}
}

// Old-pod leftovers (session-level tenant) plus a procedure that COMMITs
// under other claims: the CALL is refused, and no body ran after a COMMIT.
func (s *PoolerSuite) TestStaleSessionTenantAfterProcCommit() {
	admin := s.adminDB()
	s.setupLeakProcedure(admin)
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		old := s.open(target.dsn, nil, dialect.ConnectionOptions{MaxOpen: 4}, false)
		for range 8 {
			s.Require().NoError(old.Exec(
				"SELECT set_config('app.tenant_id','tenant-3',false), set_config('app.partition_id','',false)").Error)
		}
		db := s.open(target.dsn, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
			dialect.ConnectionOptions{MaxOpen: 1}, false)
		for i := range 4 {
			err := db.WithContext(claimsFor(tenantName(1))).
				Exec(fmt.Sprintf("CALL leak_proc('stale/%s/%d')", target.name, i)).Error
			s.Require().Error(err, "a procedure that COMMITs is refused under a binding")
		}
	}
	var n int64
	s.Require().NoError(admin.QueryRow("SELECT count(*) FROM leak_log").Scan(&n))
	s.Zero(n)
}

// A bound statement may forge session-level markers, including a stamp
// (same trust as any SQL the application runs). The forged stamp equals
// transaction_timestamp() only within that one message, so later
// statements, other clients and the unbound connection see nothing extra.
func (s *PoolerSuite) TestForgedSessionStampDoesNotCarryOver() {
	for _, target := range []struct{ name, dsn string }{
		{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}, {"pgbouncer-session", s.sessPooler},
	} {
		s.Run(target.name, func() {
			forger := s.open(target.dsn, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
				dialect.ConnectionOptions{MaxOpen: 4}, false)
			for range 16 {
				s.Require().NoError(forger.WithContext(claimsFor(tenantName(5))).Exec(
					"SELECT set_config('app.tenancy_tx', (extract(epoch from transaction_timestamp()))::text, false), " +
						"set_config('app.tenant_id','tenant-3',false), set_config('app.tenancy_global','1',false), " +
						"set_config('app.partition_id','',false)").
					Error)
			}
			victim := s.open(target.dsn, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
				dialect.ConnectionOptions{MaxOpen: 4}, false)
			plain := s.open(target.dsn, nil, dialect.ConnectionOptions{MaxOpen: 4}, false)
			for range 50 {
				var other, unbound, forgerOther int64
				s.Require().NoError(victim.WithContext(claimsFor(tenantName(2))).Model(&poolerRow{}).
					Where("tenant_id <> ?", tenantName(2)).Count(&other).Error)
				s.Require().NoError(plain.Model(&poolerRow{}).Count(&unbound).Error)
				s.Require().NoError(forger.WithContext(claimsFor(tenantName(5))).Model(&poolerRow{}).
					Where("tenant_id <> ?", tenantName(5)).Count(&forgerOther).Error)
				s.Require().Zero(other)
				s.Require().Zero(unbound)
				s.Require().Zero(forgerOther)
			}
		})
	}
}

// SET LOCAL of settings that change how timestamps and floats print must
// neither break nor open the stamp.
func (s *PoolerSuite) TestStampIgnoresSessionFormatting() {
	for _, mode := range []string{"exec", "cache_statement", "simple_protocol"} {
		db := s.open(withExecMode(s.txnPooler, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
			dialect.ConnectionOptions{MaxOpen: 2}, false)
		var n int64
		err := db.WithContext(claimsFor(tenantName(1))).Transaction(func(tx *gorm.DB) error {
			for _, q := range []string{
				"SET LOCAL TimeZone = 'Asia/Kathmandu'", "SET LOCAL DateStyle = 'SQL, DMY'",
				"SET LOCAL extra_float_digits = -15",
			} {
				if e := tx.Exec(q).Error; e != nil {
					return e
				}
			}
			return tx.Model(&poolerRow{}).Count(&n).Error
		})
		s.Require().NoError(err, mode)
		s.Equal(int64(poolerRowsPerTenant), n, mode)
	}
}
