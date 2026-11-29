package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/tenancy"
)

// reinstallBudget bounds an Install that must not wait on any table lock.
const reinstallBudget = 5 * time.Second

//nolint:gochecknoglobals // test fixture
var rlsModels = []tenancy.ModelInfo{{
	Table:           "rls_entities",
	TenantColumn:    "tenant_id",
	PartitionColumn: "partition_id",
}}

// tenancyCatalog is the catalog state Install owns for rls_entities. The
// xmin of a catalog row changes whenever the row is rewritten, so equal
// snapshots mean Install issued no DDL against it.
type tenancyCatalog struct {
	RowSecurity      bool   `gorm:"column:row_security"`
	ForceRowSecurity bool   `gorm:"column:force_row_security"`
	PolicyOID        int64  `gorm:"column:policy_oid"`
	PolicyXmin       string `gorm:"column:policy_xmin"`
	PolicyCmd        string `gorm:"column:policy_cmd"`
	PolicyPermissive bool   `gorm:"column:policy_permissive"`
	PolicyUsing      string `gorm:"column:policy_using"`
	PolicyCheck      string `gorm:"column:policy_check"`
	BoundXmin        string `gorm:"column:bound_xmin"`
	MatchesXmin      string `gorm:"column:matches_xmin"`
}

func readTenancyCatalog(t *testing.T, db *gorm.DB) tenancyCatalog {
	t.Helper()
	var c tenancyCatalog
	require.NoError(t, db.Raw(`
		SELECT c.relrowsecurity AS row_security,
		       c.relforcerowsecurity AS force_row_security,
		       coalesce(p.oid, 0)::bigint AS policy_oid,
		       coalesce(p.xmin::text, '') AS policy_xmin,
		       coalesce(p.polcmd::text, '') AS policy_cmd,
		       coalesce(p.polpermissive, false) AS policy_permissive,
		       coalesce(pg_get_expr(p.polqual, p.polrelid), '') AS policy_using,
		       coalesce(pg_get_expr(p.polwithcheck, p.polrelid), '') AS policy_check,
		       (SELECT xmin::text FROM pg_proc WHERE proname = 'app_tenancy_bound') AS bound_xmin,
		       (SELECT xmin::text FROM pg_proc WHERE proname = 'app_tenancy_matches') AS matches_xmin
		FROM pg_class c
		LEFT JOIN pg_policy p ON p.polrelid = c.oid AND p.polname = 'app_tenancy_isolation'
		WHERE c.oid = 'rls_entities'::regclass`).Scan(&c).Error)
	return c
}

// holdAccessShare opens a transaction on its own connection that holds
// ACCESS SHARE on rls_entities, as any in-flight reader does, until the
// returned release func runs.
func holdAccessShare(ctx context.Context, t *testing.T, dsn string) func() {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "LOCK TABLE rls_entities IN ACCESS SHARE MODE")
	require.NoError(t, err)
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = tx.Rollback(context.Background())
			_ = conn.Close(context.Background())
		})
	}
	t.Cleanup(release)
	return release
}

// A re-install on an already-installed table must not queue for a table
// lock: an ACCESS EXCLUSIVE request waits behind every open reader and
// stalls every statement queued after it.
func (s *ProviderTestSuite) TestReinstallDoesNotBlockReaders() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		installRLS(ctx, t, env)
		before := readTenancyCatalog(t, env.adminDB)

		holdAccessShare(ctx, t, dsn)

		installCtx, cancel := context.WithTimeout(ctx, reinstallBudget)
		defer cancel()
		require.NoError(t, env.prov.Install(installCtx, env.adminDB.WithContext(installCtx), rlsModels),
			"re-install must not wait for a lock held by a reader")
		require.Equal(t, before, readTenancyCatalog(t, env.adminDB),
			"an unchanged definition must leave the catalog untouched")
	})
}

// An unchanged definition is left exactly as it is: no policy re-created
// (oid), no policy rewritten (xmin), no function replaced.
func (s *ProviderTestSuite) TestReinstallLeavesUnchangedDefinitionUntouched() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		installRLS(ctx, t, env)

		before := readTenancyCatalog(t, env.adminDB)
		require.True(t, before.RowSecurity)
		require.True(t, before.ForceRowSecurity)
		require.NotZero(t, before.PolicyOID)
		require.Equal(t, "*", before.PolicyCmd)
		require.True(t, before.PolicyPermissive)

		for range 3 {
			require.NoError(t, env.prov.Install(ctx, env.adminDB, rlsModels))
		}
		require.Equal(t, before, readTenancyCatalog(t, env.adminDB))
	})
}

// Install repairs every piece of drift: RLS or FORCE switched off, the
// policy missing, a differing expression, a differing command, roles, or a
// replaced helper function.
func (s *ProviderTestSuite) TestReinstallRepairsDrift() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		installRLS(ctx, t, env)
		want := readTenancyCatalog(t, env.adminDB)

		drifts := map[string]string{
			"rls disabled":   "ALTER TABLE rls_entities DISABLE ROW LEVEL SECURITY",
			"force disabled": "ALTER TABLE rls_entities NO FORCE ROW LEVEL SECURITY",
			"policy dropped": "DROP POLICY app_tenancy_isolation ON rls_entities",
			"legacy expression": "ALTER POLICY app_tenancy_isolation ON rls_entities " +
				"USING (tenant_id = current_setting('app.tenant_id', true)) " +
				"WITH CHECK (tenant_id = current_setting('app.tenant_id', true))",
			"check only drifted": "ALTER POLICY app_tenancy_isolation ON rls_entities WITH CHECK (true)",
			"select only": "DROP POLICY app_tenancy_isolation ON rls_entities;" +
				"CREATE POLICY app_tenancy_isolation ON rls_entities FOR SELECT USING (true)",
			"restrictive": "DROP POLICY app_tenancy_isolation ON rls_entities;" +
				"CREATE POLICY app_tenancy_isolation ON rls_entities AS RESTRICTIVE FOR ALL USING (true)",
			"stale staging policy": "CREATE POLICY app_tenancy_isolation_next ON rls_entities USING (true)",
			"role scoped":          "ALTER POLICY app_tenancy_isolation ON rls_entities TO " + rlsTestRole,
			"bound replaced": "CREATE OR REPLACE FUNCTION app_tenancy_bound() RETURNS boolean AS " +
				"$$ SELECT true $$ LANGUAGE sql STABLE",
			"matches replaced": "CREATE OR REPLACE FUNCTION app_tenancy_matches(row_tenant_id text, " +
				"row_partition_id text) RETURNS boolean AS $$ SELECT true $$ LANGUAGE sql STABLE",
			"bound leakproof": "ALTER FUNCTION app_tenancy_bound() LEAKPROOF",
		}
		for name, drift := range drifts {
			t.Run(name, func(t *testing.T) {
				execAtomically(t, env.adminDB, drift)
				require.NoError(t, env.prov.Install(ctx, env.adminDB, rlsModels))

				got := readTenancyCatalog(t, env.adminDB)
				require.True(t, got.RowSecurity)
				require.True(t, got.ForceRowSecurity)
				require.Equal(t, want.PolicyCmd, got.PolicyCmd)
				require.Equal(t, want.PolicyPermissive, got.PolicyPermissive)
				require.Equal(t, want.PolicyUsing, got.PolicyUsing)
				require.Equal(t, want.PolicyCheck, got.PolicyCheck)
				var publicRoles bool
				require.NoError(t, env.adminDB.Raw(`SELECT polroles = '{0}'::oid[] FROM pg_policy
					WHERE polrelid = 'rls_entities'::regclass AND polname = 'app_tenancy_isolation'`).
					Scan(&publicRoles).Error)
				require.True(t, publicRoles, "policy applies to PUBLIC")
				var policies int64
				require.NoError(t, env.adminDB.Raw(`SELECT count(*) FROM pg_policy
					WHERE polrelid = 'rls_entities'::regclass`).Scan(&policies).Error)
				require.Equal(t, int64(1), policies, "only Frame's policy remains")
				var bodies []string
				require.NoError(t, env.adminDB.Raw(`SELECT prosrc FROM pg_proc
					WHERE proname IN ('app_tenancy_bound', 'app_tenancy_matches')`).Scan(&bodies).Error)
				require.Len(t, bodies, 2)
				for _, b := range bodies {
					require.Contains(t, b, "current_setting('app.tenancy", "helper restored")
				}
				var leakproof int64
				require.NoError(t, env.adminDB.Raw(`SELECT count(*) FROM pg_proc
					WHERE proname IN ('app_tenancy_bound', 'app_tenancy_matches') AND proleakproof`).
					Scan(&leakproof).Error)
				require.Zero(t, leakproof, "helpers are not LEAKPROOF")

				// The repaired state is stable: a further install is a no-op.
				require.NoError(t, env.prov.Install(ctx, env.adminDB, rlsModels))
				require.Equal(t, got, readTenancyCatalog(t, env.adminDB))
			})
		}
		assertTenantIsolation(ctx, t, env)
	})
}

// Replacing a changed policy definition must never leave the table without
// the policy: probes bound to a tenant run throughout and must always see
// exactly that tenant's row.
func (s *ProviderTestSuite) TestChangedPolicyReplacedWithoutWindow() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		installRLS(ctx, t, env)
		seedTwoTenants(t, env.adminDB)
		want := readTenancyCatalog(t, env.adminDB)

		// Both drifts still admit a correctly bound session, so any denied
		// probe is caused by the replacement itself.
		drifts := []string{
			"ALTER POLICY app_tenancy_isolation ON rls_entities " +
				"USING (tenant_id = current_setting('app.tenant_id', true)) " +
				"WITH CHECK (tenant_id = current_setting('app.tenant_id', true))",
			"DROP POLICY app_tenancy_isolation ON rls_entities;" +
				"CREATE POLICY app_tenancy_isolation ON rls_entities FOR SELECT " +
				"USING (tenant_id = current_setting('app.tenant_id', true))",
		}

		const probers = 4
		stop := make(chan struct{})
		var probes, denied atomic.Int64
		var firstDenial atomic.Value
		var wg sync.WaitGroup
		ctxT1 := tenancy.WithClaims(ctx, &tenancy.Claims{TenantID: "T1", PartitionIDs: []string{"P1"}})
		for range probers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					var got []rlsEntity
					err := env.scopedDB.WithContext(ctxT1).Find(&got).Error
					probes.Add(1)
					if err != nil || len(got) != 1 || got[0].Name != "row-T1" {
						denied.Add(1)
						firstDenial.CompareAndSwap(nil, fmt.Sprintf("err=%v rows=%d", err, len(got)))
					}
				}
			}()
		}

		const rounds = 15
		for i := range rounds {
			execAtomically(t, env.adminDB, drifts[i%len(drifts)])
			require.NoError(t, env.prov.Install(ctx, env.adminDB, rlsModels))
			got := readTenancyCatalog(t, env.adminDB)
			require.Equal(t, want.PolicyCmd, got.PolicyCmd, "round %d", i)
			require.Equal(t, want.PolicyUsing, got.PolicyUsing, "round %d", i)
			require.Equal(t, want.PolicyCheck, got.PolicyCheck, "round %d", i)
		}
		close(stop)
		wg.Wait()

		require.Positive(t, probes.Load())
		require.Zero(t, denied.Load(), "bound session denied during replacement: %v", firstDenial.Load())
		assertTenantIsolation(ctx, t, env)
	})
}

// Concurrent installs (replicas running setup together) all succeed and
// converge on one policy.
func (s *ProviderTestSuite) TestConcurrentInstallsConverge() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		installRLS(ctx, t, env)
		want := readTenancyCatalog(t, env.adminDB)

		for _, drift := range []string{
			"DROP POLICY app_tenancy_isolation ON rls_entities",
			"ALTER POLICY app_tenancy_isolation ON rls_entities USING (true) WITH CHECK (true)",
		} {
			require.NoError(t, env.adminDB.Exec(drift).Error)
			var wg sync.WaitGroup
			errs := make([]error, 4)
			for i := range errs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = env.prov.Install(ctx, env.adminDB, rlsModels)
				}()
			}
			wg.Wait()
			for i, err := range errs {
				require.NoError(t, err, "install %d after %q", i, drift)
			}
			got := readTenancyCatalog(t, env.adminDB)
			require.Equal(t, want.PolicyUsing, got.PolicyUsing)
			require.Equal(t, want.PolicyCheck, got.PolicyCheck)
		}
	})
}

// assertTenantIsolation checks a T1-bound session sees only T1's rows and
// cannot write T2's.
func assertTenantIsolation(ctx context.Context, t *testing.T, env *providerEnv) {
	t.Helper()
	require.NoError(t, env.adminDB.Exec("TRUNCATE rls_entities").Error)
	seedTwoTenants(t, env.adminDB)
	ctxT1 := tenancy.WithClaims(ctx, &tenancy.Claims{TenantID: "T1", PartitionIDs: []string{"P1"}})
	var got []rlsEntity
	require.NoError(t, env.scopedDB.WithContext(ctxT1).Find(&got).Error)
	require.Len(t, got, 1)
	require.Equal(t, "row-T1", got[0].Name)
	require.Error(t, env.scopedDB.WithContext(ctxT1).Create(&rlsEntity{
		BaseModel: data.BaseModel{TenantID: "T2", PartitionID: "P2"},
		Name:      "cross-tenant",
	}).Error)
}

// execAtomically runs the ';'-separated statements in one transaction, so a
// drift that drops and re-creates the policy never exposes a gap itself.
func execAtomically(t *testing.T, db *gorm.DB, stmts string) {
	t.Helper()
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		for _, stmt := range strings.Split(stmts, ";") {
			if err := tx.Exec(stmt).Error; err != nil {
				return err
			}
		}
		return nil
	}))
}
