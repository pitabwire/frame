package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcPostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Scale / soak suite for transaction-scoped tenancy binding.
//
// The short form (scaleShortQueries per backend) runs with every `go test`.
// The full form runs with `make test-scale` (FRAME_SCALE_QUERIES=1000000 per
// backend), and on a schedule or manual dispatch in CI
// (.github/workflows/scale.yml).
//
// Environment:
//
//	FRAME_SCALE_QUERIES     tenancy-bound statements per backend (default 30000)
//	FRAME_SCALE_WORKERS     concurrent goroutines (default 300)
//	FRAME_SCALE_POOL        Frame pool size (default 10; PgBouncer pool is the same)
//	FRAME_SCALE_TOLERANCE   regression factor vs testdata/scale_baseline.json (default 3)
//	FRAME_SCALE_BASELINE    "enforce" to fail on latency/throughput regressions
//	                        (set by make test-scale), anything else only reports
const (
	scaleShortQueries   = 30000
	scaleTenants        = 1000
	scalePartitions     = 2
	scaleRowsPerPart    = 2
	scaleHeapGrowthMax  = 64 << 20 // bytes of retained heap growth allowed per backend
	scaleGoroutineSlack = 8
)

type scaleRow struct {
	ID          int64  `gorm:"primaryKey"`
	TenantID    string `gorm:"column:tenant_id"`
	PartitionID string `gorm:"column:partition_id"`
	Hits        int64
}

func (scaleRow) TableName() string { return "scale_rows" }

type scaleEvent struct {
	ID          int64  `gorm:"primaryKey"`
	TenantID    string `gorm:"column:tenant_id"`
	PartitionID string `gorm:"column:partition_id"`
	Kind        string
}

func (scaleEvent) TableName() string { return "scale_events" }

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

type scaleBackend struct {
	name     string
	dsn      string
	adminDSN string // pgbouncer admin console, empty for direct
	prepared bool
	simple   bool
}

func TestTenancyAtScale(t *testing.T) {
	queries := envInt("FRAME_SCALE_QUERIES", scaleShortQueries)
	workers := envInt("FRAME_SCALE_WORKERS", 300)
	pool := envInt("FRAME_SCALE_POOL", 10)

	ctx := t.Context()
	backends, pgAdminDSN := startScaleEnv(ctx, t, pool)
	baseline := loadScaleBaseline(t)

	var summaries []string
	for _, be := range backends {
		t.Run(be.name, func(t *testing.T) {
			res := runScale(t, be, pgAdminDSN, queries, workers, pool)
			summaries = append(summaries, res.String())
			t.Log(res.String())

			require.Zero(t, res.crossTenant, "cross-tenant rows returned")
			require.Zero(t, res.matchAll, "match-all observed by a request with claims")
			require.Zero(t, res.stale, "stale session binding observed by a global operation")
			require.Zero(t, res.errors, "unexpected errors: %v", res.firstError)
			require.GreaterOrEqual(t, res.statements, int64(queries))
			require.LessOrEqual(t, res.heapGrowth, int64(scaleHeapGrowthMax), "retained heap growth")
			require.LessOrEqual(t, res.goroutineDelta, scaleGoroutineSlack, "goroutine leak")
			require.Zero(t, res.inUseAfter, "database/sql connections still in use")
			require.LessOrEqual(t, res.maxOpen, pool, "pool exceeded its bound")
			require.LessOrEqual(t, res.maxServerBackends, pool+1, "server backends exceeded pool bound")
			require.Zero(t, res.bouncerClientsAfter, "PgBouncer still has active/waiting clients")
			require.LessOrEqual(t, res.bouncerServersAfter, pool, "PgBouncer server connections exceed its pool")

			if os.Getenv("FRAME_SCALE_BASELINE") == "enforce" {
				res.checkBaseline(t, baseline[be.name])
			}
		})
	}
	t.Logf("scale summary (%d statements/backend, %d workers, pool %d):\n%s",
		queries, workers, pool, strings.Join(summaries, "\n"))
}

func startScaleEnv(ctx context.Context, t *testing.T, pool int) ([]scaleBackend, string) {
	t.Helper()
	nw, err := network.New(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = nw.Remove(context.Background()) })

	pg, err := tcPostgres.Run(ctx, poolerPostgresImage,
		tcPostgres.WithDatabase("scale"), tcPostgres.WithUsername("admin"), tcPostgres.WithPassword("admin-pw"),
		network.WithNetwork([]string{"pg"}, nw),
		testcontainers.WithCmd("postgres", "-c", "max_connections=200"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(90*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(context.Background()) })

	adminDSN, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	seedScale(ctx, t, adminDSN)

	u, err := url.Parse(adminDSN)
	require.NoError(t, err)
	u.User = url.UserPassword("app", "app-pw")

	bouncer := func(mode string) (string, string) {
		c, runErr := testcontainers.Run(ctx, poolerPgBouncerImage,
			network.WithNetwork(nil, nw),
			testcontainers.WithEnv(map[string]string{
				"DB_HOST": "pg", "DB_USER": "app", "DB_PASSWORD": "app-pw", "DB_NAME": "scale",
				"AUTH_TYPE": "scram-sha-256", "POOL_MODE": mode, "ADMIN_USERS": "app",
				"DEFAULT_POOL_SIZE": strconv.Itoa(pool), "MAX_CLIENT_CONN": "1000",
				"MAX_PREPARED_STATEMENTS": "500",
			}),
			testcontainers.WithExposedPorts("5432/tcp"),
			testcontainers.WithWaitStrategy(wait.ForListeningPort("5432/tcp").WithStartupTimeout(60*time.Second)))
		require.NoError(t, runErr)
		t.Cleanup(func() { _ = c.Terminate(context.Background()) })
		host, _ := c.Host(ctx)
		port, _ := c.MappedPort(ctx, "5432/tcp")
		hp := net.JoinHostPort(host, port.Port())
		return fmt.Sprintf("postgres://app:app-pw@%s/scale?sslmode=disable", hp),
			fmt.Sprintf(
				"postgres://app:app-pw@%s/pgbouncer?sslmode=disable&default_query_exec_mode=simple_protocol",
				hp,
			)
	}
	txnDSN, txnAdmin := bouncer("transaction")
	sessDSN, sessAdmin := bouncer("session")

	return []scaleBackend{
		{name: "direct", dsn: u.String(), prepared: true},
		{name: "pgbouncer-transaction-prepared", dsn: txnDSN, adminDSN: txnAdmin, prepared: true},
		{name: "pgbouncer-transaction-simple", dsn: txnDSN, adminDSN: txnAdmin, simple: true},
		{name: "pgbouncer-session", dsn: sessDSN, adminDSN: sessAdmin, prepared: true},
	}, adminDSN
}

func seedScale(ctx context.Context, t *testing.T, adminDSN string) {
	t.Helper()
	adapter := dialectpg.New()
	dialector, _, closeFn, err := adapter.OpenConnection(ctx, adminDSN, dialect.ConnectionOptions{MaxOpen: 2})
	require.NoError(t, err)
	defer func() { _ = closeFn() }()
	admin, err := gorm.Open(dialector, &gorm.Config{})
	require.NoError(t, err)

	require.NoError(t, admin.Exec(`CREATE ROLE app LOGIN PASSWORD 'app-pw' NOSUPERUSER NOBYPASSRLS`).Error)
	require.NoError(t, admin.AutoMigrate(&scaleRow{}, &scaleEvent{}))
	require.NoError(t, admin.Exec(`CREATE INDEX ON scale_rows (tenant_id, partition_id)`).Error)
	require.NoError(t, tenpg.New().Install(ctx, admin, []tenancy.ModelInfo{
		{Table: "scale_rows", TenantColumn: "tenant_id", PartitionColumn: "partition_id"},
		{Table: "scale_events", TenantColumn: "tenant_id", PartitionColumn: "partition_id"},
	}))
	for _, q := range []string{
		`GRANT SELECT, INSERT, UPDATE ON scale_rows, scale_events TO app`,
		`GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO app`,
		fmt.Sprintf(`INSERT INTO scale_rows (tenant_id, partition_id, hits)
			SELECT 't' || t, 'p' || p, 0
			FROM generate_series(0, %d) t, generate_series(0, %d) p, generate_series(1, %d) r`,
			scaleTenants-1, scalePartitions-1, scaleRowsPerPart),
		`ANALYZE scale_rows`,
	} {
		require.NoError(t, admin.Exec(q).Error)
	}
}

// latencyHistogram buckets durations on a ~2% log scale.
type latencyHistogram struct{ counts [1200]int64 }

const histBase = 1.02

func (h *latencyHistogram) add(d time.Duration) {
	us := float64(d.Microseconds())
	idx := 0
	if us > 1 {
		idx = int(math.Log(us) / math.Log(histBase))
	}
	if idx >= len(h.counts) {
		idx = len(h.counts) - 1
	}
	h.counts[idx]++
}

func (h *latencyHistogram) merge(o *latencyHistogram) {
	for i := range h.counts {
		h.counts[i] += o.counts[i]
	}
}

func (h *latencyHistogram) percentile(p float64) time.Duration {
	var total int64
	for _, c := range h.counts {
		total += c
	}
	target := int64(math.Ceil(p * float64(total)))
	var seen int64
	for i, c := range h.counts {
		seen += c
		if seen >= target {
			return time.Duration(math.Pow(histBase, float64(i+1))) * time.Microsecond
		}
	}
	return 0
}

type scaleResult struct {
	backend                       string
	statements, ops               int64
	logical, roundTrips           int64
	crossTenant, matchAll, errors int64
	stale                         int64
	firstError                    string
	duration                      time.Duration
	p50, p95, p99                 time.Duration
	heapGrowth                    int64
	goroutineDelta                int
	inUseAfter, maxOpen           int
	maxServerBackends             int
	bouncerClientsAfter           int
	bouncerServersAfter           int
	serverBackendsAfter           int
}

func (r scaleResult) qps() float64 { return float64(r.statements) / r.duration.Seconds() }

func (r scaleResult) String() string {
	return fmt.Sprintf("%-32s physical statements=%d round trips=%d logical=%d ops=%d in %s (%.0f stmt/s) "+
		"op latency p50=%s p95=%s p99=%s | "+
		"cross-tenant=%d match-all=%d stale=%d errors=%d | heap+%dKiB goroutines%+d sqlInUseAfter=%d maxOpen=%d "+
		"maxServerBackends=%d serverBackendsAfter=%d bouncerClientsAfter=%d bouncerServersAfter=%d",
		r.backend, r.statements, r.roundTrips, r.logical, r.ops, r.duration.Round(time.Millisecond), r.qps(),
		r.p50, r.p95, r.p99,
		r.crossTenant, r.matchAll, r.stale, r.errors, r.heapGrowth>>10, r.goroutineDelta, r.inUseAfter, r.maxOpen,
		r.maxServerBackends, r.serverBackendsAfter, r.bouncerClientsAfter, r.bouncerServersAfter)
}

type scaleBaselineEntry struct {
	P99Ms  float64 `json:"p99_ms"`
	MinQPS float64 `json:"min_qps"`
}

func loadScaleBaseline(t *testing.T) map[string]scaleBaselineEntry {
	t.Helper()
	raw, err := os.ReadFile("testdata/scale_baseline.json")
	require.NoError(t, err)
	var b struct {
		Backends map[string]scaleBaselineEntry `json:"backends"`
	}
	require.NoError(t, json.Unmarshal(raw, &b))
	return b.Backends
}

// checkBaseline fails on regressions beyond FRAME_SCALE_TOLERANCE x baseline.
func (r scaleResult) checkBaseline(t *testing.T, b scaleBaselineEntry) {
	t.Helper()
	tol := float64(envInt("FRAME_SCALE_TOLERANCE", 3))
	require.NotZero(t, b.P99Ms, "no baseline for %s", r.backend)
	require.LessOrEqual(t, float64(r.p99)/float64(time.Millisecond), b.P99Ms*tol, "p99 regression")
	require.GreaterOrEqual(t, r.qps(), b.MinQPS/tol, "throughput regression")
}

func heapInUse() int64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapInuse)
}

func runScale(t *testing.T, be scaleBackend, pgAdminDSN string, queries, workers, pool int) scaleResult {
	t.Helper()
	ctx := t.Context()
	res := scaleResult{backend: be.name}
	goroutinesBefore := runtime.NumGoroutine()

	// Every statement goes through a protocol-counting proxy so the suite
	// reports physical statements and round trips, not logical operations.
	proxy, proxiedDSN := newRTTProxy(t, be.dsn)
	adapter := dialectpg.New()
	require.NoError(t, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed),
		tenpg.WithAllowGlobalServices(scaleAdminService)).WireAdapter(adapter))
	dialector, sqlDB, closeFn, err := adapter.OpenConnection(ctx, proxiedDSN,
		dialect.ConnectionOptions{MaxOpen: pool, PreparedStatements: be.prepared, PreferSimpleProtocol: be.simple})
	require.NoError(t, err)
	db, err := gorm.Open(dialector, &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	require.NoError(t, err)

	// Warm up the pool and statement caches before measuring heap.
	warmStart := proxy.commands.Load()
	runScaleLoad(db, workers, int64(workers*10), func() int64 { return proxy.commands.Load() - warmStart },
		&scaleResult{})
	heapBefore := heapInUse()

	var stopSampling atomic.Bool
	var samplerWG sync.WaitGroup
	samplerWG.Add(1)
	go func() {
		defer samplerWG.Done()
		for !stopSampling.Load() {
			res.maxOpen = max(res.maxOpen, sqlDB.Stats().OpenConnections)
			res.maxServerBackends = max(res.maxServerBackends, serverBackends(ctx, pgAdminDSN))
			time.Sleep(100 * time.Millisecond)
		}
	}()

	start := time.Now()
	cmdStart, rttStart := proxy.commands.Load(), proxy.ready.Load()
	hist := runScaleLoad(db, workers, int64(queries), func() int64 { return proxy.commands.Load() - cmdStart }, &res)
	res.duration = time.Since(start)
	res.statements = proxy.commands.Load() - cmdStart
	res.roundTrips = proxy.ready.Load() - rttStart
	stopSampling.Store(true)
	samplerWG.Wait()

	res.p50, res.p95, res.p99 = hist.percentile(0.50), hist.percentile(0.95), hist.percentile(0.99)
	res.inUseAfter = sqlDB.Stats().InUse
	res.heapGrowth = heapInUse() - heapBefore

	if gormSQL, dbErr := db.DB(); dbErr == nil {
		_ = gormSQL.Close()
	}
	require.NoError(t, closeFn())

	// Leaks after close: goroutines settle, server backends drain (direct),
	// PgBouncer has no active or waiting clients.
	deadline := time.Now().Add(10 * time.Second)
	for {
		res.goroutineDelta = runtime.NumGoroutine() - goroutinesBefore
		res.serverBackendsAfter = serverBackends(ctx, pgAdminDSN)
		if be.adminDSN != "" {
			res.bouncerClientsAfter = bouncerClients(ctx, be.adminDSN)
		}
		drained := be.adminDSN != "" || res.serverBackendsAfter == 0
		if (res.goroutineDelta <= scaleGoroutineSlack && drained && res.bouncerClientsAfter == 0) ||
			time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if be.adminDSN == "" {
		require.Zero(t, res.serverBackendsAfter, "server backends left after pool close")
	} else {
		res.bouncerServersAfter = bouncerServers(ctx, be.adminDSN)
	}
	return res
}

// runScaleLoad drives workers goroutines until physical() reports target
// statements executed.
func runScaleLoad(db *gorm.DB, workers int, target int64, physical func() int64, res *scaleResult) *latencyHistogram {
	var statements, ops, cross, matchAll, stale, errs atomic.Int64
	var firstErr atomic.Value
	hists := make([]latencyHistogram, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), 42))
			for physical() < target {
				tenant := fmt.Sprintf("t%d", rng.IntN(scaleTenants))
				parts := []string{"p0"}
				if rng.IntN(2) == 1 {
					parts = []string{"p0", "p1"}
				}
				ctx := tenancy.WithClaims(context.Background(), &tenancy.Claims{TenantID: tenant, PartitionIDs: parts})
				begin := time.Now()
				n, v := scaleOp(ctx, db, rng.IntN(7), tenant, parts)
				hists[w].add(time.Since(begin))
				statements.Add(n)
				ops.Add(1)
				switch {
				case v == nil:
				case errors.Is(v, errCrossTenant):
					cross.Add(1)
					firstErr.CompareAndSwap(nil, v.Error())
				case errors.Is(v, errMatchAll):
					matchAll.Add(1)
					firstErr.CompareAndSwap(nil, v.Error())
				case errors.Is(v, errStaleBinding):
					stale.Add(1)
					firstErr.CompareAndSwap(nil, v.Error())
				default:
					errs.Add(1)
					firstErr.CompareAndSwap(nil, v.Error())
				}
			}
		}()
	}
	wg.Wait()

	res.logical, res.ops = statements.Load(), ops.Load()
	res.crossTenant, res.matchAll, res.stale, res.errors = cross.Load(), matchAll.Load(), stale.Load(), errs.Load()
	if v, ok := firstErr.Load().(string); ok {
		res.firstError = v
	}
	out := &latencyHistogram{}
	for i := range hists {
		out.merge(&hists[i])
	}
	return out
}

var (
	errCrossTenant  = errors.New("cross-tenant row")
	errMatchAll     = errors.New("match-all binding observed")
	errStaleBinding = errors.New("global operation saw a stale tenancy binding")
)

// scaleAdminService is allowlisted for AllowGlobal: its operations bind
// nothing and must see every row. A leftover session-level binding on any
// backend would make them see fewer.
const scaleAdminService = "scale-admin"

func checkScaleRows(tenant string, parts []string, tenants, partitions []string) error {
	if len(tenants) != scaleRowsPerPart*len(parts) {
		if len(tenants) > scaleRowsPerPart*len(parts) {
			return fmt.Errorf("%w: %s saw %d rows", errCrossTenant, tenant, len(tenants))
		}
		return fmt.Errorf("%s saw %d rows, want %d", tenant, len(tenants), scaleRowsPerPart*len(parts))
	}
	for i := range tenants {
		if tenants[i] != tenant || !containsStr(parts, partitions[i]) {
			return fmt.Errorf("%w: %s/%v saw %s/%s", errCrossTenant, tenant, parts, tenants[i], partitions[i])
		}
	}
	return nil
}

func containsStr(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func checkBinding(tenant, seen string) error {
	if seen == "" {
		return fmt.Errorf("%w: %s ran with an empty binding", errMatchAll, tenant)
	}
	if seen != tenant {
		return fmt.Errorf("%w: %s ran bound to %s", errCrossTenant, tenant, seen)
	}
	return nil
}

// scaleOp runs one operation and returns the statements it executed and
// any violation or error.
//
//nolint:gocognit // one case per operation shape keeps the load mix readable
func scaleOp(ctx context.Context, db *gorm.DB, kind int, tenant string, parts []string) (int64, error) {
	type rowView struct {
		TenantID    string
		PartitionID string
		Bound       string
	}
	switch kind {
	case 0: // raw SQL, also reports the binding the statement ran under
		var rows []rowView
		if err := db.WithContext(ctx).Raw(`SELECT tenant_id, partition_id,
			coalesce(current_setting('app.tenant_id', true), '') AS bound FROM scale_rows`).Scan(&rows).Error; err != nil {
			return 1, err
		}
		ts, ps := make([]string, len(rows)), make([]string, len(rows))
		for i, r := range rows {
			if err := checkBinding(tenant, r.Bound); err != nil {
				return 1, err
			}
			ts[i], ps[i] = r.TenantID, r.PartitionID
		}
		return 1, checkScaleRows(tenant, parts, ts, ps)
	case 1: // gorm Find
		var rows []scaleRow
		if err := db.WithContext(ctx).Find(&rows).Error; err != nil {
			return 1, err
		}
		ts, ps := make([]string, len(rows)), make([]string, len(rows))
		for i, r := range rows {
			ts[i], ps[i] = r.TenantID, r.PartitionID
		}
		return 1, checkScaleRows(tenant, parts, ts, ps)
	case 2: // gorm Count
		var n int64
		if err := db.WithContext(ctx).Model(&scaleRow{}).Count(&n).Error; err != nil {
			return 1, err
		}
		if n > int64(scaleRowsPerPart*len(parts)) {
			return 1, fmt.Errorf("%w: %s counted %d", errCrossTenant, tenant, n)
		}
		if n != int64(scaleRowsPerPart*len(parts)) {
			return 1, fmt.Errorf("%s counted %d", tenant, n)
		}
		return 1, nil
	case 3: // gorm Create (default write transaction: BEGIN, INSERT, COMMIT)
		ev := scaleEvent{TenantID: tenant, PartitionID: parts[0], Kind: "create"}
		return 3, db.WithContext(ctx).Create(&ev).Error
	case 4: // UPDATE may only touch the caller's rows
		r := db.WithContext(ctx).Model(&scaleRow{}).Where("1 = 1").Update("hits", gorm.Expr("hits + 1"))
		if r.Error != nil {
			return 3, r.Error
		}
		if r.RowsAffected > int64(scaleRowsPerPart*len(parts)) {
			return 3, fmt.Errorf("%w: %s updated %d", errCrossTenant, tenant, r.RowsAffected)
		}
		if r.RowsAffected != int64(scaleRowsPerPart*len(parts)) {
			return 3, fmt.Errorf("%s updated %d", tenant, r.RowsAffected)
		}
		return 3, nil
	case 6: // AllowGlobal: unbound, must see every row and no binding
		gctx := tenancy.WithSystemPrincipal(context.Background(),
			tenancy.SystemPrincipal{ServiceName: scaleAdminService, AllowGlobal: true, Reason: "scale"})
		var view struct {
			N     int64
			Bound string
		}
		if err := db.WithContext(gctx).Raw(`SELECT count(*) AS n,
			coalesce(current_setting('app.tenant_id', true), '') AS bound FROM scale_rows`).Scan(&view).Error; err != nil {
			return 1, err
		}
		if want := int64(scaleTenants * scalePartitions * scaleRowsPerPart); view.N != want || view.Bound != "" {
			return 1, fmt.Errorf("%w: saw %d of %d rows, binding %q", errStaleBinding, view.N, want, view.Bound)
		}
		return 1, nil
	default: // explicit transaction: read, write, read binding
		var violation error
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var rows []scaleRow
			if err := tx.Find(&rows).Error; err != nil {
				return err
			}
			ts, ps := make([]string, len(rows)), make([]string, len(rows))
			for i, r := range rows {
				ts[i], ps[i] = r.TenantID, r.PartitionID
			}
			if violation = checkScaleRows(tenant, parts, ts, ps); violation != nil {
				return nil //nolint:nilerr // violation is reported after the transaction
			}
			if err := tx.Create(&scaleEvent{TenantID: tenant, PartitionID: parts[0], Kind: "tx"}).Error; err != nil {
				return err
			}
			var bound string
			if err := tx.Raw("SELECT coalesce(current_setting('app.tenant_id', true), '')").
				Scan(&bound).
				Error; err != nil {
				return err
			}
			violation = checkBinding(tenant, bound)
			return nil
		})
		if err != nil {
			return 5, err
		}
		return 5, violation
	}
}

// serverBackends returns the largest number of app-role backends opened by
// any single client address (Frame direct, or one PgBouncer), so each
// backend's server connections are bounded independently.
func serverBackends(ctx context.Context, adminDSN string) int {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return -1
	}
	defer conn.Close(context.Background())
	var n int
	if err = conn.QueryRow(ctx, `SELECT coalesce(max(c), 0) FROM (
		SELECT count(*) AS c FROM pg_stat_activity WHERE usename = 'app' GROUP BY client_addr) per_client`).Scan(&n); err != nil {
		return -1
	}
	return n
}

func poolDatabase(fields []pgconn.FieldDescription, vals []any) string {
	for i, fd := range fields {
		if fd.Name == "database" {
			return fmt.Sprint(vals[i])
		}
	}
	return ""
}

// bouncerServers counts PgBouncer's server connections (SHOW SERVERS).
func bouncerServers(ctx context.Context, adminDSN string) int {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return -1
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, "SHOW SERVERS")
	if err != nil {
		return -1
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n
}

// bouncerClients sums cl_active + cl_waiting over PgBouncer's SHOW POOLS.
func bouncerClients(ctx context.Context, adminDSN string) int {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return -1
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, "SHOW POOLS")
	if err != nil {
		return -1
	}
	defer rows.Close()
	total := 0
	fields := rows.FieldDescriptions()
	for rows.Next() {
		vals, _ := rows.Values()
		if poolDatabase(fields, vals) == "pgbouncer" {
			continue // the admin console connection used for this check
		}
		for i, fd := range fields {
			if fd.Name == "cl_active" || fd.Name == "cl_waiting" {
				if n, convErr := strconv.Atoi(fmt.Sprint(vals[i])); convErr == nil {
					total += n
				}
			}
		}
	}
	return total
}
