package postgres_test

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"github.com/testcontainers/testcontainers-go"
	tcPostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Benchmarks for the cost of tenancy binding per operation. They start their
// own Postgres and PgBouncer (session mode) once per process:
//
//	go test ./tenancy/postgres/ -run '^$' -bench BenchmarkBound -benchtime 3s

type benchEnv struct {
	direct, session string
}

//nolint:gochecknoglobals // one shared container set per benchmark process
var (
	benchOnce     sync.Once
	benchDSNs     benchEnv
	errBenchSetup error
)

func benchSetup(b *testing.B) benchEnv {
	b.Helper()
	benchOnce.Do(func() { benchDSNs, errBenchSetup = startBenchEnv(context.Background()) })
	if errBenchSetup != nil {
		b.Fatal(errBenchSetup)
	}
	return benchDSNs
}

func startBenchEnv(ctx context.Context) (benchEnv, error) {
	nw, err := network.New(ctx)
	if err != nil {
		return benchEnv{}, err
	}
	pg, err := tcPostgres.Run(
		ctx,
		"postgres:17-alpine@sha256:f9cf3e1f0066f0eb0c48707d864f0ac5941e9ff454a072077d97a4d278d07d73",
		tcPostgres.WithDatabase("bench"),
		tcPostgres.WithUsername("admin"),
		tcPostgres.WithPassword("admin-pw"),
		network.WithNetwork([]string{"pg"}, nw),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		return benchEnv{}, err
	}
	adminDSN, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return benchEnv{}, err
	}
	adapter := dialectpg.New()
	dialector, _, closeFn, err := adapter.OpenConnection(ctx, adminDSN, dialect.ConnectionOptions{MaxOpen: 2})
	if err != nil {
		return benchEnv{}, err
	}
	defer func() { _ = closeFn() }()
	admin, err := gorm.Open(dialector, &gorm.Config{})
	if err != nil {
		return benchEnv{}, err
	}
	for _, q := range []string{
		`CREATE ROLE app LOGIN PASSWORD 'app-pw' NOSUPERUSER NOBYPASSRLS`,
		`CREATE TABLE bench_rows (id bigserial PRIMARY KEY, tenant_id text NOT NULL, partition_id text NOT NULL, name text, doc jsonb)`,
	} {
		if err = admin.Exec(q).Error; err != nil {
			return benchEnv{}, err
		}
	}
	if err = tenpg.New().Install(ctx, admin, []tenancy.ModelInfo{
		{Table: "bench_rows", TenantColumn: "tenant_id", PartitionColumn: "partition_id"},
	}); err != nil {
		return benchEnv{}, err
	}
	for _, q := range []string{
		`GRANT SELECT, INSERT ON bench_rows TO app`,
		`GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO app`,
		`INSERT INTO bench_rows (tenant_id, partition_id, name)
			SELECT 'tenant-' || (g % 16), 'p', 'row' FROM generate_series(1, 16000) g`,
		`ANALYZE bench_rows`,
	} {
		if err = admin.Exec(q).Error; err != nil {
			return benchEnv{}, err
		}
	}

	u, _ := url.Parse(adminDSN)
	u.User = url.UserPassword("app", "app-pw")
	env := benchEnv{direct: u.String()}

	bouncer, err := testcontainers.Run(
		ctx,
		"edoburu/pgbouncer@sha256:8638aa563607256d3c7440437534195f1066a92b68015d89ae9d6b935b444a6d",
		network.WithNetwork(nil, nw),
		testcontainers.WithEnv(map[string]string{
			"DB_HOST": "pg", "DB_USER": "app", "DB_PASSWORD": "app-pw", "DB_NAME": "bench",
			"AUTH_TYPE": "scram-sha-256", "POOL_MODE": "session", "DEFAULT_POOL_SIZE": "20",
		}),
		testcontainers.WithExposedPorts("5432/tcp"),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("5432/tcp").WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		return benchEnv{}, err
	}
	host, _ := bouncer.Host(ctx)
	port, _ := bouncer.MappedPort(ctx, "5432/tcp")
	env.session = fmt.Sprintf("postgres://app:app-pw@%s/bench?sslmode=disable", net.JoinHostPort(host, port.Port()))
	return env, nil
}

func benchDB(b *testing.B, dsn string, maxOpen int) *gorm.DB {
	b.Helper()
	adapter := dialectpg.New()
	if err := tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)).WireAdapter(adapter); err != nil {
		b.Fatal(err)
	}
	dialector, _, closeFn, err := adapter.OpenConnection(context.Background(), dsn,
		dialect.ConnectionOptions{MaxOpen: maxOpen, PreparedStatements: true})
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

func benchCtx(i int) context.Context {
	return tenancy.WithClaims(context.Background(),
		&tenancy.Claims{TenantID: fmt.Sprintf("tenant-%d", i%16), PartitionIDs: []string{"p"}})
}

// warmUp primes the pool and statement caches so round-trip counts reflect
// steady state.
func warmUp(b *testing.B, db *gorm.DB, ctx context.Context) { //nolint:revive // testing.B first (thelper)
	b.Helper()
	for i := range 50 {
		var name string
		if err := db.WithContext(ctx).
			Raw("SELECT name FROM bench_rows WHERE id = ?", int64(i)+1).
			Scan(&name).
			Error; err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBoundPointSelect: one indexed read per operation, serial.
func BenchmarkBoundPointSelect(b *testing.B) {
	env := benchSetup(b)
	for _, tc := range []struct{ name, dsn string }{{"direct", env.direct}, {"pgbouncer-session", env.session}} {
		b.Run(tc.name, func(b *testing.B) {
			proxy, dsn := newRTTProxy(b, tc.dsn)
			db := benchDB(b, dsn, 4)
			ctx := benchCtx(1)
			warmUp(b, db, ctx)
			b.ReportAllocs()
			b.ResetTimer()
			start := proxy.ready.Load()
			defer func() { b.ReportMetric(float64(proxy.ready.Load()-start)/float64(b.N), "roundtrips/op") }()
			for i := range b.N {
				var name string
				if err := db.WithContext(ctx).Raw("SELECT name FROM bench_rows WHERE id = ?", int64(i%16000)+1).
					Scan(&name).Error; err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkBoundInsert: one insert per operation, serial.
func BenchmarkBoundInsert(b *testing.B) {
	env := benchSetup(b)
	proxy, dsn := newRTTProxy(b, env.direct)
	db := benchDB(b, dsn, 4)
	ctx := benchCtx(2)
	warmUp(b, db, ctx)
	b.ReportAllocs()
	b.ResetTimer()
	start := proxy.ready.Load()
	defer func() { b.ReportMetric(float64(proxy.ready.Load()-start)/float64(b.N), "roundtrips/op") }()
	for range b.N {
		if err := db.WithContext(ctx).Exec(
			"INSERT INTO bench_rows (tenant_id, partition_id, name) VALUES (?, 'p', 'b')", "tenant-2").
			Error; err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBoundTransaction: BEGIN, two statements, COMMIT.
func BenchmarkBoundTransaction(b *testing.B) {
	env := benchSetup(b)
	proxy, dsn := newRTTProxy(b, env.direct)
	db := benchDB(b, dsn, 4)
	ctx := benchCtx(3)
	warmUp(b, db, ctx)
	b.ReportAllocs()
	b.ResetTimer()
	start := proxy.ready.Load()
	defer func() { b.ReportMetric(float64(proxy.ready.Load()-start)/float64(b.N), "roundtrips/op") }()
	for i := range b.N {
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var n int64
			if err := tx.Raw("SELECT count(*) FROM bench_rows WHERE id = ?", int64(i%16000)+1).
				Scan(&n).
				Error; err != nil {
				return err
			}
			return tx.Exec(
				"INSERT INTO bench_rows (tenant_id, partition_id, name) VALUES (?, 'p', 't')",
				"tenant-3",
			).Error
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBoundPointSelectParallel: throughput with 16 tenants contending
// for a pool of 8 connections.
func BenchmarkBoundPointSelectParallel(b *testing.B) {
	env := benchSetup(b)
	db := benchDB(b, env.direct, 8)
	b.ReportAllocs()
	b.SetParallelism(4)
	var seq int64
	var mu sync.Mutex
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		mu.Lock()
		seq++
		ctx := benchCtx(int(seq))
		mu.Unlock()
		i := 0
		for pb.Next() {
			i++
			var name string
			if err := db.WithContext(ctx).Raw("SELECT name FROM bench_rows WHERE id = ?", int64(i%16000)+1).
				Scan(&name).Error; err != nil {
				b.Fatal(err)
			}
		}
	})
}
