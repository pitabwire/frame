package postgres_test

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
	tcPostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"
)

const (
	// Images pinned by digest so the pooler behaviour under test is fixed.
	poolerPostgresImage = "postgres:17-alpine@sha256:" +
		"f9cf3e1f0066f0eb0c48707d864f0ac5941e9ff454a072077d97a4d278d07d73"
	// PgBouncer 1.26.1.
	poolerPgBouncerImage = "edoburu/pgbouncer@sha256:" +
		"8638aa563607256d3c7440437534195f1066a92b68015d89ae9d6b935b444a6d"

	poolerAdminUser = "admin"
	poolerAdminPass = "admin-pw"
	poolerAppUser   = "app"
	poolerAppPass   = "app-pw"
	poolerDB        = "tenancy"
	poolerPGAlias   = "pg"

	poolerTenants       = 8
	poolerRowsPerTenant = 3
)

// poolerRow is an RLS-enrolled table owned by the admin role and queried by
// the unprivileged app role, so policies apply.
type poolerRow struct {
	ID          int64  `gorm:"primaryKey"`
	TenantID    string `gorm:"column:tenant_id"`
	PartitionID string `gorm:"column:partition_id"`
	Name        string
}

func (poolerRow) TableName() string { return "pooler_rows" }

// PoolerSuite runs Postgres plus PgBouncer in transaction mode (with
// protocol-level prepared statements enabled) and in session mode.
type PoolerSuite struct {
	suite.Suite

	admin       string // admin role (table owner), direct
	direct      string // app role, direct
	txnPooler   string // app role via PgBouncer pool_mode=transaction
	sessPooler  string // app role via PgBouncer pool_mode=session
	terminators []func()
}

func TestPoolerSuite(t *testing.T) {
	suite.Run(t, new(PoolerSuite))
}

func (s *PoolerSuite) SetupSuite() {
	ctx := s.T().Context()

	nw, err := network.New(ctx)
	s.Require().NoError(err)
	s.terminators = append(s.terminators, func() { _ = nw.Remove(context.Background()) })

	pg, err := tcPostgres.Run(ctx, poolerPostgresImage,
		tcPostgres.WithDatabase(poolerDB),
		tcPostgres.WithUsername(poolerAdminUser),
		tcPostgres.WithPassword(poolerAdminPass),
		network.WithNetwork([]string{poolerPGAlias}, nw),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(90*time.Second)),
	)
	s.Require().NoError(err)
	s.terminators = append(s.terminators, func() { _ = pg.Terminate(context.Background()) })

	adminDSN, err := pg.ConnectionString(ctx, "sslmode=disable")
	s.Require().NoError(err)
	s.admin = adminDSN
	s.seed(ctx, adminDSN)
	s.admin = adminDSN

	u, err := url.Parse(adminDSN)
	s.Require().NoError(err)
	u.User = url.UserPassword(poolerAppUser, poolerAppPass)
	s.direct = u.String()
	s.txnPooler = s.startPgBouncer(ctx, nw, "transaction")
	s.sessPooler = s.startPgBouncer(ctx, nw, "session")
}

// seed creates the app role, the RLS table and poolerRowsPerTenant rows for
// each of poolerTenants tenants.
func (s *PoolerSuite) seed(ctx context.Context, adminDSN string) {
	adminDB := s.open(adminDSN, nil, dialect.ConnectionOptions{MaxOpen: 4}, false)
	s.Require().NoError(adminDB.Exec(`CREATE ROLE ` + poolerAppUser +
		` LOGIN PASSWORD '` + poolerAppPass + `' NOSUPERUSER NOBYPASSRLS`).Error)
	s.Require().NoError(adminDB.AutoMigrate(&poolerRow{}))
	s.Require().NoError(tenpg.New().Install(ctx, adminDB, []tenancy.ModelInfo{
		{Table: "pooler_rows", TenantColumn: "tenant_id", PartitionColumn: "partition_id"},
	}))
	s.Require().NoError(adminDB.Exec(
		"GRANT SELECT, INSERT, UPDATE, DELETE ON pooler_rows TO " + poolerAppUser).Error)
	s.Require().NoError(adminDB.Exec(
		"GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO " + poolerAppUser).Error)
	for t := range poolerTenants {
		for r := range poolerRowsPerTenant {
			s.Require().NoError(adminDB.Create(&poolerRow{
				TenantID: tenantName(t), PartitionID: "p", Name: fmt.Sprintf("row-%d", r),
			}).Error)
		}
	}
}

func tenantName(t int) string { return fmt.Sprintf("tenant-%d", t) }

func (s *PoolerSuite) startPgBouncer(ctx context.Context, nw *testcontainers.DockerNetwork, mode string) string {
	c, err := testcontainers.Run(ctx, poolerPgBouncerImage,
		network.WithNetwork(nil, nw),
		testcontainers.WithEnv(map[string]string{
			"DB_HOST":                 poolerPGAlias,
			"DB_USER":                 poolerAppUser,
			"DB_PASSWORD":             poolerAppPass,
			"DB_NAME":                 poolerDB,
			"AUTH_TYPE":               "scram-sha-256",
			"POOL_MODE":               mode,
			"DEFAULT_POOL_SIZE":       "4",
			"MAX_PREPARED_STATEMENTS": "200",
		}),
		testcontainers.WithExposedPorts("5432/tcp"),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("5432/tcp").WithStartupTimeout(60*time.Second)),
	)
	s.Require().NoError(err)
	s.terminators = append(s.terminators, func() { _ = c.Terminate(context.Background()) })

	host, err := c.Host(ctx)
	s.Require().NoError(err)
	port, err := c.MappedPort(ctx, "5432/tcp")
	s.Require().NoError(err)
	return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable",
		poolerAppUser, poolerAppPass, net.JoinHostPort(host, port.Port()), poolerDB)
}

func (s *PoolerSuite) TearDownSuite() {
	for i := len(s.terminators) - 1; i >= 0; i-- {
		s.terminators[i]()
	}
}

// open opens dsn exactly like Frame does: the dialect adapter, the RLS
// provider (when prov is non-nil) and gorm.
func (s *PoolerSuite) open(
	dsn string, prov *tenpg.Provider, opts dialect.ConnectionOptions, gormPrepare bool,
) *gorm.DB {
	ctx := s.T().Context()
	adapter := dialectpg.New()
	if prov != nil {
		s.Require().NoError(prov.WireAdapter(adapter))
	}
	dialector, _, closeFn, err := adapter.OpenConnection(ctx, dsn, opts)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = closeFn() })
	db, err := gorm.Open(dialector, &gorm.Config{DisableAutomaticPing: true, PrepareStmt: gormPrepare})
	s.Require().NoError(err)
	return db
}

func claimsFor(tenant string) context.Context {
	return tenancy.WithClaims(context.Background(), &tenancy.Claims{TenantID: tenant, PartitionIDs: []string{"p"}})
}

// poolerEnv is one connection setup under test.
type poolerEnv struct {
	name     string
	dsn      func(*PoolerSuite) string
	prepared bool // pgx statement cache (protocol-level prepared statements)
	// gorm PrepareStmt (explicit named statements). Not combined with the
	// saturation tests: gorm prepares on the *sql.DB while holding its
	// statement-cache lock, which deadlocks a saturated pool whose
	// connections are held by transactions waiting on that lock. This is
	// independent of tenancy binding.
	gormPrepare bool
	simple      bool // pgx simple protocol
}

func (e poolerEnv) options(maxOpen int) dialect.ConnectionOptions {
	return dialect.ConnectionOptions{MaxOpen: maxOpen, PreparedStatements: e.prepared, PreferSimpleProtocol: e.simple}
}

func poolerEnvs() []poolerEnv {
	return []poolerEnv{
		{name: "direct", dsn: func(s *PoolerSuite) string { return s.direct }},
		{name: "direct/prepared", dsn: func(s *PoolerSuite) string { return s.direct }, prepared: true},
		{name: "pgbouncer-transaction", dsn: func(s *PoolerSuite) string { return s.txnPooler }},
		{name: "pgbouncer-transaction/prepared", dsn: func(s *PoolerSuite) string { return s.txnPooler },
			prepared: true},
		{name: "pgbouncer-transaction/simple-protocol", dsn: func(s *PoolerSuite) string { return s.txnPooler },
			simple: true},
		{name: "pgbouncer-session/prepared", dsn: func(s *PoolerSuite) string { return s.sessPooler }, prepared: true},
	}
}
