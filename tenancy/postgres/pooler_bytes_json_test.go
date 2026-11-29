package postgres_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

// A driver.Valuer returning []byte (json.Marshal output) and plain []byte /
// json.RawMessage values bind to json and jsonb columns, while []byte still
// binds to bytea, in every exec mode, direct and behind PgBouncer.
func (s *PoolerSuite) TestBytesJSONParameters() {
	s.ensureRegressionTable()
	blob := []byte{0x00, 0x01, '\\', 'x', '\'', 0xff, '{'}
	for _, target := range regressionTargets(s) {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode),
					tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				tenant := "json-" + target.name + "-" + mode
				ctx := claimsFor(tenant)
				gdb := db.WithContext(ctx)

				row := &regressionDoc{
					TenantID: tenant, PartitionID: "p", Name: tenant + "/a",
					Doc:     bytesJSON{"k": "v", "n": float64(1)},
					DocJSON: bytesJSON{"j": true},
					RawDoc:  []byte(`{"raw": 1}`),
					RawMsg:  json.RawMessage(`{"msg": "m"}`),
					Blob:    blob,
				}
				s.Require().NoError(gdb.Create(row).Error)
				s.Require().NoError(gdb.Model(row).Update("doc", bytesJSON{"k": "v2"}).Error)
				s.Require().NoError(gdb.Model(row).Updates(map[string]any{
					"doc_json": bytesJSON{"j": false}, "raw_doc": []byte(`{"raw": 2}`),
				}).Error)

				var n int64
				s.Require().NoError(gdb.Model(&regressionDoc{}).
					Where("doc @> ?", []byte(`{"k":"v2"}`)).Count(&n).Error)
				s.Equal(int64(1), n, "[]byte jsonb predicate")
				s.Require().NoError(gdb.Model(&regressionDoc{}).
					Where("blob = ?", blob).Count(&n).Error)
				s.Equal(int64(1), n, "[]byte bytea predicate")

				var got regressionDoc
				s.Require().NoError(gdb.First(&got, row.ID).Error)
				s.Equal("v2", got.Doc["k"])
				s.Equal(false, got.DocJSON["j"])
				s.JSONEq(`{"raw": 2}`, string(got.RawDoc))
				s.JSONEq(`{"msg": "m"}`, string(got.RawMsg))
				s.Equal(blob, got.Blob)

				s.Require().NoError(gdb.Transaction(func(tx *gorm.DB) error {
					return tx.Create(&regressionDoc{
						TenantID: tenant, PartitionID: "p", Name: tenant + "/tx",
						Doc: bytesJSON{"in": "tx"}, Blob: blob,
					}).Error
				}))

				sqlDB, err := db.DB()
				s.Require().NoError(err)
				var text string
				s.Require().NoError(sqlDB.QueryRowContext(ctx,
					"SELECT $1::jsonb ->> 'q'", bytesJSON{"q": "direct"}).Scan(&text))
				s.Equal("direct", text)
				stmt, err := sqlDB.PrepareContext(ctx, "SELECT $1::jsonb ->> 'q'")
				s.Require().NoError(err)
				defer stmt.Close()
				s.Require().NoError(stmt.QueryRowContext(ctx, []byte(`{"q":"prepared"}`)).Scan(&text))
				s.Equal("prepared", text)
			})
		}
	}
}

// countingValuer counts Value calls; it returns a string.
type countingValuer struct{ calls *atomic.Int64 }

func (v countingValuer) Value() (driver.Value, error) {
	v.calls.Add(1)
	return "counted", nil
}

// Typed []byte statements on a pool without a tenancy provider, behind
// transaction-mode PgBouncer, while other clients run their own unnamed
// statements. Each statement must be re-parsed in the round trip that
// executes it: a separate Prepare followed by an unnamed Bind (pgx
// describe_exec) can be routed to another server connection and silently
// execute another client's statement with our parameters.
func (s *PoolerSuite) TestTypedBytesBehindTransactionPoolerWithoutProvider() {
	admin := s.open(s.admin, nil, dialect.ConnectionOptions{MaxOpen: 2}, false)
	s.Require().NoError(admin.Exec(`DROP TABLE IF EXISTS typed_bytes_rows`).Error)
	s.Require().NoError(admin.Exec(
		`CREATE TABLE typed_bytes_rows (id serial PRIMARY KEY, doc jsonb, k int, note text)`).Error)
	s.Require().NoError(admin.Exec(`GRANT ALL ON typed_bytes_rows TO ` + poolerAppUser).Error)
	s.Require().NoError(admin.Exec(`GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO ` + poolerAppUser).Error)

	for _, extra := range []string{"", "&description_cache_capacity=0"} {
		for _, mode := range []string{"simple_protocol", "exec"} {
			s.Run(mode+extra, func() {
				s.Require().NoError(admin.Exec(`TRUNCATE typed_bytes_rows`).Error)
				victim := s.open(withExecMode(s.txnPooler, "exec"), nil, dialect.ConnectionOptions{MaxOpen: 8}, false)
				db := s.open(withExecMode(s.txnPooler, mode)+extra, nil, dialect.ConnectionOptions{MaxOpen: 8}, false)
				vsql, err := victim.DB()
				s.Require().NoError(err)
				dsql, err := db.DB()
				s.Require().NoError(err)

				stop := runVictims(vsql, 8)
				ok, failed, calls := runTypedInserts(dsql, 8, 250)
				stop()

				var rows, good int64
				s.Require().NoError(admin.Raw(`SELECT count(*) FROM typed_bytes_rows`).Scan(&rows).Error)
				s.Require().NoError(admin.Raw(`SELECT count(*) FROM typed_bytes_rows ` +
					`WHERE doc = '{"a":1}' AND note = 'counted'`).Scan(&good).Error)
				s.Zero(failed)
				s.Equal(ok, rows, "every successful Exec inserted its row")
				s.Equal(rows, good)
				s.Equal(ok, calls, "Value runs once per execution")

				var doc string
				s.Require().NoError(dsql.QueryRowContext(context.Background(),
					`SELECT $1::jsonb ->> 'a'`, []byte(`{"a":"q"}`)).Scan(&doc))
				s.Equal("q", doc)
			})
		}
	}
}

// runVictims runs n clients issuing their own unnamed statements until the
// returned stop is called.
func runVictims(db *sql.DB, n int) func() {
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				var a string
				var b int
				_ = db.QueryRowContext(context.Background(), `SELECT $1::text, $2::int`, "victim", 7).Scan(&a, &b)
			}
		})
	}
	return func() { close(done); wg.Wait() }
}

// runTypedInserts runs workers*perWorker typed []byte inserts and returns
// the successes, failures and Value calls.
func runTypedInserts(db *sql.DB, workers, perWorker int) (int64, int64, int64) {
	var ok, failed, calls atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range perWorker {
				_, err := db.ExecContext(context.Background(),
					`INSERT INTO typed_bytes_rows (doc, k, note) VALUES ($1, $2, $3)`,
					[]byte(`{"a":1}`), i, countingValuer{&calls})
				if err != nil {
					failed.Add(1)
					continue
				}
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	return ok.Load(), failed.Load(), calls.Load()
}
