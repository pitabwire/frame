package postgres_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// benchStringJSON / benchBytesJSON are custom JSON column types whose Value
// returns string and []byte respectively.
type benchStringJSON map[string]any

func (j benchStringJSON) Value() (driver.Value, error) {
	b, err := json.Marshal(map[string]any(j))
	return string(b), err
}

type benchBytesJSON map[string]any

func (j benchBytesJSON) Value() (driver.Value, error) { return json.Marshal(map[string]any(j)) }

func benchModeDB(b *testing.B, dsn string, opts dialect.ConnectionOptions) *gorm.DB {
	b.Helper()
	adapter := dialectpg.New()
	if err := tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)).WireAdapter(adapter); err != nil {
		b.Fatal(err)
	}
	dialector, _, closeFn, err := adapter.OpenConnection(context.Background(), dsn, opts)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = closeFn() })
	db, err := gorm.Open(dialector, &gorm.Config{
		DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Discard,
	})
	if err != nil {
		b.Fatal(err)
	}
	return db
}

// benchStructJSON is a plain struct bound to a jsonb column; pgx marshals
// it by the parameter's type.
type benchStructJSON struct {
	K string `json:"k"`
	N int    `json:"n"`
}

// BenchmarkBoundModes runs the common operations in Frame's default pool
// mode (simple protocol) and in the pgx statement-cache mode, serially.
func BenchmarkBoundModes(b *testing.B) {
	env := benchSetup(b)
	errInner := errors.New("roll back the savepoint")
	ops := []struct {
		name string
		run  func(db *gorm.DB, i int) error
	}{
		{"point-select", func(db *gorm.DB, i int) error {
			var name string
			return db.Raw("SELECT name FROM bench_rows WHERE id = ?", int64(i%16000)+1).Scan(&name).Error
		}},
		{"insert-string-json", func(db *gorm.DB, _ int) error {
			return db.Exec("INSERT INTO bench_rows (tenant_id, partition_id, name, doc) VALUES (?, 'p', 's', ?)",
				"tenant-5", benchStringJSON{"k": "v", "n": 1}).Error
		}},
		{"insert-bytes-json", func(db *gorm.DB, _ int) error {
			return db.Exec("INSERT INTO bench_rows (tenant_id, partition_id, name, doc) VALUES (?, 'p', 'b', ?)",
				"tenant-5", benchBytesJSON{"k": "v", "n": 1}).Error
		}},
		{"point-select-pointer-arg", func(db *gorm.DB, i int) error {
			var name string
			id := int64(i%16000) + 1
			return db.Raw("SELECT name FROM bench_rows WHERE id = ?", &id).Scan(&name).Error
		}},
		{"insert-struct-json", func(db *gorm.DB, _ int) error {
			return db.Exec("INSERT INTO bench_rows (tenant_id, partition_id, name, doc) VALUES (?, 'p', 'c', ?)",
				"tenant-5", benchStructJSON{K: "v", N: 1}).Error
		}},
		{"nested-tx-ok", func(db *gorm.DB, i int) error {
			return db.Transaction(func(tx *gorm.DB) error {
				return tx.Transaction(func(inner *gorm.DB) error {
					var n int64
					return inner.Raw("SELECT count(*) FROM bench_rows WHERE id = ?", int64(i%16000)+1).Scan(&n).Error
				})
			})
		}},
		{"nested-tx-inner-fails", func(db *gorm.DB, i int) error {
			return db.Transaction(func(tx *gorm.DB) error {
				_ = tx.Transaction(func(inner *gorm.DB) error {
					if err := inner.Exec("SELECT 1/0").Error; err == nil {
						return errInner
					}
					return errInner
				})
				var n int64
				return tx.Raw("SELECT count(*) FROM bench_rows WHERE id = ?", int64(i%16000)+1).Scan(&n).Error
			})
		}},
	}
	modes := []struct {
		name string
		opts dialect.ConnectionOptions
	}{
		{"simple-protocol(default)", dialect.ConnectionOptions{MaxOpen: 4, PreferSimpleProtocol: true,
			PreparedStatements: true}},
		{"cache-statement", dialect.ConnectionOptions{MaxOpen: 4, PreparedStatements: true}},
	}
	for _, mode := range modes {
		for _, op := range ops {
			b.Run(mode.name+"/"+op.name, func(b *testing.B) {
				runModeBench(b, env.direct, mode.opts, op.run)
			})
		}
	}
}

func runModeBench(b *testing.B, dsn string, opts dialect.ConnectionOptions, run func(*gorm.DB, int) error) {
	b.Helper()
	proxy, proxied := newRTTProxy(b, dsn)
	db := benchModeDB(b, proxied, opts).WithContext(benchCtx(5))
	for i := range 20 {
		if err := run(db, i); err != nil {
			b.Skipf("fails: %v", err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	start := proxy.ready.Load()
	defer func() { b.ReportMetric(float64(proxy.ready.Load()-start)/float64(b.N), "roundtrips/op") }()
	for i := range b.N {
		if err := run(db, i); err != nil {
			b.Fatal(err)
		}
	}
}
