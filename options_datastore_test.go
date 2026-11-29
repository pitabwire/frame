package frame_test

import (
	"context"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/pitabwire/frame/v3/tests"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"gorm.io/gorm"
)

// fakeProvider is a no-op tenancy.Provider used to confirm that
// WithTenancyProvider's override actually reaches pool.NewPool. It
// counts WireAdapter invocations so the test can assert the wiring.
type fakeProvider struct {
	wireAdapterCalls atomic.Int32
}

func (*fakeProvider) Name() string                       { return "fake" }
func (*fakeProvider) Capabilities() tenancy.Capabilities { return tenancy.Capabilities{} }
func (*fakeProvider) Install(_ context.Context, _ *gorm.DB, _ []tenancy.ModelInfo) error {
	return nil
}
func (p *fakeProvider) WireAdapter(_ dialect.DialectAdapter) error {
	p.wireAdapterCalls.Add(1)
	return nil
}
func (*fakeProvider) WireGorm(_ *gorm.DB) error { return nil }

// DatastoreOptionsTestSuite covers wiring guarantees for the
// frame-level datastore option helpers — particularly that
// WithTenancyProvider's chosen provider reaches the underlying pool.
type DatastoreOptionsTestSuite struct {
	tests.BaseTestSuite
}

func TestDatastoreOptionsSuite(t *testing.T) {
	suite.Run(t, &DatastoreOptionsTestSuite{})
}

// TestWithTenancyProviderOverrideReachesPool guards the regression
// described in the audit: WithTenancyProvider must actually flow
// through to pool.NewPool so that WireAdapter is called on the
// supplied provider (not just the default Postgres-RLS provider).
func (s *DatastoreOptionsTestSuite) TestWithTenancyProviderOverrideReachesPool() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		myProv := &fakeProvider{}
		ctx, svc := frame.NewService(
			frame.WithName("override-test"),
			frametests.WithNoopDriver(),
			frame.WithTenancyProvider(myProv),
			frame.WithDatastore(pool.WithConnection(dsn, false)),
		)
		defer svc.Stop(ctx)

		require.Same(t, myProv, svc.TenancyProvider(),
			"svc.TenancyProvider should return the override")
		require.Equal(t, int32(1), myProv.wireAdapterCalls.Load(),
			"the provider's WireAdapter must be called exactly once")
	})
}

// TestWithTenancyProviderNilDisablesEnforcement verifies that passing
// nil to WithTenancyProvider truly disables tenancy hooks (i.e. no
// default Postgres-RLS provider sneaks in).
func (s *DatastoreOptionsTestSuite) TestWithTenancyProviderNilDisablesEnforcement() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		ctx, svc := frame.NewService(
			frame.WithName("disable-test"),
			frametests.WithNoopDriver(),
			frame.WithTenancyProvider(nil),
			frame.WithDatastore(pool.WithConnection(dsn, false)),
		)
		defer svc.Stop(ctx)

		require.Nil(t, svc.TenancyProvider(),
			"svc.TenancyProvider should be nil when explicitly disabled")
	})
}

// A service in a secure tenancy mode must start (pool open, gorm ping), pass
// its readiness checks, and serve tenant-scoped queries. The pool ping and
// the readiness checks run before any request claims exist.
func (s *DatastoreOptionsTestSuite) TestSecureModeServiceStartsAndServes() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		adminDSN := dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String()
		dsn := appRoleDSN(t, adminDSN)
		for _, mode := range []tenancy.SecurityMode{tenancy.ModeHybrid, tenancy.ModeFailClosed} {
			ctx, svc := frame.NewService(
				frame.WithName("secure-startup-test"),
				frametests.WithNoopDriver(),
				frame.WithTenancySecurityMode(mode),
				frame.WithDatastore(pool.WithConnection(dsn, false)),
			)

			require.Empty(t, svc.GetStartupErrors(), "mode %v must start cleanly", mode)
			for _, c := range svc.HealthCheckers() {
				require.NotPanics(t, func() { require.NoError(t, c.CheckHealth(), "mode %v: %T", mode, c) })
			}

			reqCtx := tenancy.WithClaims(ctx, &tenancy.Claims{TenantID: "t-startup", PartitionIDs: []string{"p"}})
			db := svc.DatastoreManager().GetPool(reqCtx, datastore.DefaultPoolName).DB(reqCtx, false)
			var bound string
			require.NoError(t, db.Raw("SELECT current_setting('app.tenant_id', true)").Scan(&bound).Error)
			require.Equal(t, "t-startup", bound, "mode %v: requests are served under their own tenancy", mode)

			svc.Stop(ctx)
		}
	})
}

// appRoleDSN creates an unprivileged login role (RLS applies to it, unlike
// the container superuser) and returns adminDSN rewritten to use it.
func appRoleDSN(t *testing.T, adminDSN string) string {
	t.Helper()
	const role, password = "frame_app_rls", "app-role-pw"
	conn, err := pgx.Connect(t.Context(), adminDSN)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	_, err = conn.Exec(t.Context(), `DO $$ BEGIN
		IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '`+role+`') THEN
			CREATE ROLE `+role+` LOGIN PASSWORD '`+password+`' NOSUPERUSER NOBYPASSRLS;
		END IF;
	END $$;`)
	require.NoError(t, err)

	u, err := url.Parse(adminDSN)
	require.NoError(t, err)
	u.User = url.UserPassword(role, password)
	return u.String()
}

// migrationAdvisoryLockKey mirrors the advisory lock id the datastore pool
// takes around Migrate.
const migrationAdvisoryLockKey int64 = 82548391244719

// Two migrations in one process in hybrid tenancy mode, each through its own
// service and pool, as two replicas running setup would. The first service
// stays open while the second migrates, so a session advisory lock leaked by
// the first (#723) makes the second spin on pg_try_advisory_lock until its
// context ends.
func (s *DatastoreOptionsTestSuite) TestHybridModeMigrationsReleaseAdvisoryLock() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		dsn := dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String()
		migrationsDir := t.TempDir()
		const budget = 30 * time.Second

		migrate := func(name string) {
			ctx, svc := frame.NewService(
				frame.WithName(name),
				frametests.WithNoopDriver(),
				frame.WithTenancySecurityMode(tenancy.ModeHybrid),
				frame.WithDatastore(pool.WithConnection(dsn, false)),
			)
			t.Cleanup(func() { svc.Stop(ctx) })
			require.Empty(t, svc.GetStartupErrors())

			migrateCtx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			dbPool := svc.DatastoreManager().GetPool(migrateCtx, datastore.DefaultPoolName)
			require.NoError(t, svc.DatastoreManager().Migrate(migrateCtx, dbPool, migrationsDir),
				"%s: migration must acquire the advisory lock and finish", name)

			// The pool is still open, so a leaked session lock is visible.
			require.Zero(t, heldAdvisoryLocks(t, dsn, migrationAdvisoryLockKey),
				"%s: advisory lock must be released when Migrate returns", name)
		}

		migrate("hybrid-migrate-first")
		migrate("hybrid-migrate-second")
	})
}

// heldAdvisoryLocks counts sessions holding the bigint advisory lock key.
func heldAdvisoryLocks(t *testing.T, dsn string, key int64) int {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	var n int
	require.NoError(t, conn.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND objsubid = 1
		  AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid`, key).Scan(&n))
	return n
}

// poolExecMode returns the pgx exec mode of a connection of the named pool.
func poolExecMode(ctx context.Context, t *testing.T, svc *frame.Service, name string) pgx.QueryExecMode {
	t.Helper()
	p := svc.DatastoreManager().GetPool(ctx, name)
	require.NotNil(t, p, "pool %s", name)
	sqlDB, err := p.DB(ctx, false).DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var mode pgx.QueryExecMode
	require.NoError(t, conn.Raw(func(dc any) error {
		mode = dc.(dialectpg.UnboundConn).UnboundPgxConn().Config().DefaultQueryExecMode
		return nil
	}))
	return mode
}

// PREFER_SIMPLE_PROTOCOL (config.ConfigurationDatabase.PreferSimpleProtocol)
// selects the exec mode of pools built from the service configuration. An
// explicit pool.WithPreferSimpleProtocol passed to WithDatastore wins.
func (s *DatastoreOptionsTestSuite) TestPreferSimpleProtocolConfigSelectsExecMode() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		dsn := dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String()
		cases := []struct {
			name      string
			env       string
			opts      []pool.Option
			want      pgx.QueryExecMode
			migrateTo pgx.QueryExecMode
		}{
			{"default", "", nil, pgx.QueryExecModeSimpleProtocol, pgx.QueryExecModeSimpleProtocol},
			{"true", "true", nil, pgx.QueryExecModeSimpleProtocol, pgx.QueryExecModeSimpleProtocol},
			{"false", "false", nil, pgx.QueryExecModeCacheStatement, pgx.QueryExecModeExec},
			{"false, option overrides", "false", []pool.Option{pool.WithPreferSimpleProtocol(true)},
				pgx.QueryExecModeSimpleProtocol, pgx.QueryExecModeSimpleProtocol},
			{"true, option overrides", "true", []pool.Option{pool.WithPreferSimpleProtocol(false)},
				pgx.QueryExecModeCacheStatement, pgx.QueryExecModeExec},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.env != "" {
					t.Setenv("PREFER_SIMPLE_PROTOCOL", tc.env)
				}
				t.Setenv("DATABASE_URL", dsn)
				t.Setenv("DO_MIGRATION", "true")
				cfg, err := config.FromEnv[config.ConfigurationDefault]()
				require.NoError(t, err)

				ctx, svc := frame.NewService(
					frame.WithName("prefer-simple-protocol-test"),
					frame.WithConfig(&cfg),
					frametests.WithNoopDriver(),
					frame.WithTenancyProvider(nil),
					frame.WithDatastore(tc.opts...),
				)
				defer svc.Stop(ctx)
				require.Empty(t, svc.GetStartupErrors())

				require.Equal(t, tc.want, poolExecMode(ctx, t, svc, datastore.DefaultPoolName))
				require.Equal(t, tc.migrateTo, poolExecMode(ctx, t, svc, datastore.DefaultMigrationPoolName),
					"the migration pool never uses the statement cache")
			})
		}
	})
}

// SKIP_DEFAULT_TRANSACTION and DATABASE_MAX_OPEN_CONNECTIONS reach the pools
// WithDatastore builds from the configuration, and explicit pool options
// passed to WithDatastore override them.
func (s *DatastoreOptionsTestSuite) TestDatabaseConfigReachesPools() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		dsn := dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String()
		cases := []struct {
			name     string
			env      map[string]string
			opts     []pool.Option
			wantSkip bool
			wantOpen int
		}{
			{"defaults", nil, nil, true, 5},
			{"configured", map[string]string{
				"SKIP_DEFAULT_TRANSACTION": "false", "DATABASE_MAX_OPEN_CONNECTIONS": "11",
			}, nil, false, 11},
			{"explicit options win", map[string]string{
				"SKIP_DEFAULT_TRANSACTION": "false", "DATABASE_MAX_OPEN_CONNECTIONS": "11",
			}, []pool.Option{pool.WithSkipDefaultTransaction(true), pool.WithMaxOpen(13)}, true, 13},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				t.Setenv("DATABASE_URL", dsn)
				t.Setenv("DO_MIGRATION", "true")
				cfg, err := config.FromEnv[config.ConfigurationDefault]()
				require.NoError(t, err)

				ctx, svc := frame.NewService(
					frame.WithName("database-config-test"),
					frame.WithConfig(&cfg),
					frametests.WithNoopDriver(),
					frame.WithTenancyProvider(nil),
					frame.WithDatastore(tc.opts...),
				)
				defer svc.Stop(ctx)
				require.Empty(t, svc.GetStartupErrors())

				for _, name := range []string{datastore.DefaultPoolName, datastore.DefaultMigrationPoolName} {
					db := svc.DatastoreManager().GetPool(ctx, name).DB(ctx, false)
					require.Equal(t, tc.wantSkip, db.Config.SkipDefaultTransaction, "%s: SkipDefaultTransaction", name)
					sqlDB, dbErr := db.DB()
					require.NoError(t, dbErr)
					require.Equal(t, tc.wantOpen, sqlDB.Stats().MaxOpenConnections, "%s: MaxOpenConnections", name)
				}
			})
		}
	})
}
