package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
)

// Another PERMISSIVE policy on an enrolled table is OR'd with Frame's and
// voids isolation, so Install refuses it by default. RESTRICTIVE policies
// only narrow access and are allowed.
func (s *ProviderTestSuite) TestInstallRefusesOtherPermissivePolicies() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		installRLS(ctx, t, env)
		seedTwoTenants(t, env.adminDB)
		dropExtra := func() {
			for _, name := range []string{"narrow", "open_all"} {
				require.NoError(t, env.adminDB.Exec("DROP POLICY IF EXISTS "+name+" ON rls_entities").Error)
			}
		}
		dropExtra()
		defer dropExtra()

		require.NoError(t, env.adminDB.Exec(
			"CREATE POLICY narrow ON rls_entities AS RESTRICTIVE FOR ALL USING (true)").Error)
		require.NoError(t, env.prov.Install(ctx, env.adminDB, rlsModels),
			"a restrictive policy cannot widen access")

		require.NoError(t, env.adminDB.Exec(
			"CREATE POLICY open_all ON rls_entities FOR SELECT USING (true)").Error)
		err := env.prov.Install(ctx, env.adminDB, rlsModels)
		require.ErrorIs(t, err, tenpg.ErrPermissivePolicyConflict)
		require.Contains(t, err.Error(), "open_all")
		for _, remedy := range []string{"drop", "AS RESTRICTIVE", "WithAllowOtherPermissivePolicies"} {
			require.Contains(t, err.Error(), remedy, "the error says how to fix it")
		}

		// Also refused on a table Frame has never installed on.
		require.NoError(t, env.adminDB.Exec("DROP POLICY app_tenancy_isolation ON rls_entities").Error)
		require.ErrorIs(t, env.prov.Install(ctx, env.adminDB, rlsModels), tenpg.ErrPermissivePolicyConflict)

		// The explicit opt-out installs and leaves the other policy alone.
		optOut := tenpg.New(tenpg.WithAllowOtherPermissivePolicies(true))
		require.NoError(t, optOut.Install(ctx, env.adminDB, rlsModels))
		var names []string
		require.NoError(t, env.adminDB.Raw(`SELECT polname FROM pg_policy
			WHERE polrelid = 'rls_entities'::regclass ORDER BY polname`).Scan(&names).Error)
		require.Equal(t, []string{"app_tenancy_isolation", "narrow", "open_all"}, names)
	})
}

const partitionedDDL = `
CREATE TABLE rls_parts (
    id varchar(50) NOT NULL,
    tenant_id varchar(50) NOT NULL,
    partition_id varchar(50) NOT NULL,
    name text,
    PRIMARY KEY (id, tenant_id, partition_id)
) PARTITION BY LIST (tenant_id);
CREATE TABLE rls_parts_t1 PARTITION OF rls_parts FOR VALUES IN ('T1');
CREATE TABLE rls_parts_t2 PARTITION OF rls_parts FOR VALUES IN ('T2') PARTITION BY LIST (partition_id);
CREATE TABLE rls_parts_t2_p2 PARTITION OF rls_parts_t2 FOR VALUES IN ('P2');
INSERT INTO rls_parts VALUES ('1', 'T1', 'P1', 'row-T1'), ('2', 'T2', 'P2', 'row-T2');
GRANT SELECT, INSERT, UPDATE, DELETE ON rls_parts, rls_parts_t1, rls_parts_t2, rls_parts_t2_p2 TO ` + rlsTestRole

//nolint:gochecknoglobals // test fixture
var partModels = []tenancy.ModelInfo{{
	Table:           "rls_parts",
	TenantColumn:    "tenant_id",
	PartitionColumn: "partition_id",
}}

// partitionCatalog maps each relation of the rls_parts tree to its RLS
// flags and the identity and row version of Frame's policy on it.
func partitionCatalog(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct {
		Rel   string `gorm:"column:rel"`
		State string `gorm:"column:state"`
	}
	require.NoError(t, db.Raw(`
		SELECT c.relname AS rel,
		       c.relrowsecurity::text || '/' || c.relforcerowsecurity::text || '/' ||
		       coalesce(p.oid::text || '@' || p.xmin::text, 'no policy') AS state
		FROM pg_class c
		LEFT JOIN pg_policy p ON p.polrelid = c.oid AND p.polname = 'app_tenancy_isolation'
		WHERE c.relname LIKE 'rls_parts%' AND c.relkind IN ('r', 'p')`).Scan(&rows).Error)
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.Rel] = r.State
	}
	return out
}

// A partition queried directly is not covered by its parent's policy, so
// Install enables, forces and installs the policy on every partition, at
// every level, and picks up partitions added since the last run.
func (s *ProviderTestSuite) TestInstallCoversEveryPartition() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		require.NoError(t, env.adminDB.Exec("DROP TABLE IF EXISTS rls_parts CASCADE").Error)
		execAtomically(t, env.adminDB, partitionedDDL)

		require.NoError(t, env.prov.Install(ctx, env.adminDB, partModels))
		installed := partitionCatalog(t, env.adminDB)
		require.Len(t, installed, 4)
		for rel, state := range installed {
			require.Regexp(t, `^true/true/\d+@\d+$`, state, "%s is enforced", rel)
		}

		ctxT1 := tenancy.WithClaims(ctx, &tenancy.Claims{TenantID: "T1", PartitionIDs: []string{"P1"}})
		for _, rel := range []string{"rls_parts", "rls_parts_t1", "rls_parts_t2", "rls_parts_t2_p2"} {
			var names []string
			require.NoError(t, env.scopedDB.WithContext(ctxT1).Raw("SELECT name FROM "+rel).Scan(&names).Error)
			for _, n := range names {
				require.Equal(t, "row-T1", n, "T1 reading %s directly sees only its rows", rel)
			}
		}

		// Re-run with readers on every relation of the tree: no lock wait,
		// nothing rewritten.
		reader, err := pgx.Connect(ctx, dsn)
		require.NoError(t, err)
		tx, err := reader.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, "LOCK TABLE rls_parts IN ACCESS SHARE MODE") // recurses to all partitions
		require.NoError(t, err)
		installCtx, cancel := context.WithTimeout(ctx, reinstallBudget)
		require.NoError(t, env.prov.Install(installCtx, env.adminDB.WithContext(installCtx), partModels),
			"re-install must not wait for readers of any partition")
		cancel()
		require.Equal(t, installed, partitionCatalog(t, env.adminDB))
		require.NoError(t, tx.Rollback(ctx))
		require.NoError(t, reader.Close(ctx))

		// A partition added later is covered by the next migrate.
		execAtomically(t, env.adminDB,
			"CREATE TABLE rls_parts_t3 PARTITION OF rls_parts FOR VALUES IN ('T3');"+
				"INSERT INTO rls_parts VALUES ('3', 'T3', 'P3', 'row-T3');"+
				"GRANT SELECT ON rls_parts_t3 TO "+rlsTestRole)
		require.NoError(t, env.prov.Install(ctx, env.adminDB, partModels))
		require.Regexp(t, `^true/true/\d+@\d+$`, partitionCatalog(t, env.adminDB)["rls_parts_t3"])
		var leaked []string
		require.NoError(t, env.scopedDB.WithContext(ctxT1).Raw("SELECT name FROM rls_parts_t3").Scan(&leaked).Error)
		require.Empty(t, leaked)

		// Another permissive policy on a partition is refused as on the parent.
		require.NoError(t, env.adminDB.Exec("CREATE POLICY open_all ON rls_parts_t1 USING (true)").Error)
		require.ErrorIs(t, env.prov.Install(ctx, env.adminDB, partModels), tenpg.ErrPermissivePolicyConflict)
		require.NoError(t, env.adminDB.Exec("DROP TABLE rls_parts CASCADE").Error)
	})
}

// Concurrent installs over a partition tree serialize and converge.
func (s *ProviderTestSuite) TestConcurrentInstallsOnPartitionsConverge() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		require.NoError(t, env.adminDB.Exec("DROP TABLE IF EXISTS rls_parts CASCADE").Error)
		execAtomically(t, env.adminDB, partitionedDDL)

		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = env.prov.Install(ctx, env.adminDB, partModels)
			}()
		}
		wg.Wait()
		for i, err := range errs {
			require.NoError(t, err, "install %d", i)
		}
		for rel, state := range partitionCatalog(t, env.adminDB) {
			require.Regexp(t, `^true/true/\d+@\d+$`, state, "%s is enforced", rel)
		}
		require.NoError(t, env.adminDB.Exec("DROP TABLE rls_parts CASCADE").Error)
	})
}

// Without TEMP the wanted policy cannot be rendered. Install, run inside a
// caller's transaction as a table owner lacking TEMP, recovers from the
// failed probe in its savepoint, replaces the policy and stays enforced.
func (s *ProviderTestSuite) TestInstallWithoutTempPrivilegeStillEnforces() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		installRLS(ctx, t, env)

		const owner = "rls_notemp_owner"
		var dbName string
		require.NoError(t, env.adminDB.Raw("SELECT current_database()").Scan(&dbName).Error)
		require.NoError(t, env.adminDB.Exec(`DO $$ BEGIN
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '`+owner+`') THEN
				CREATE ROLE `+owner+` NOLOGIN;
			END IF;
		END $$`).Error)
		require.NoError(t, env.adminDB.Exec("ALTER TABLE rls_entities OWNER TO "+owner).Error)
		require.NoError(t, env.adminDB.Exec(`REVOKE TEMP ON DATABASE "`+dbName+`" FROM PUBLIC`).Error)
		defer func() {
			require.NoError(t, env.adminDB.Exec(`GRANT TEMP ON DATABASE "`+dbName+`" TO PUBLIC`).Error)
			require.NoError(t, env.adminDB.Exec("ALTER TABLE rls_entities OWNER TO CURRENT_USER").Error)
		}()
		// Drift the policy so the replacement path runs too.
		require.NoError(t, env.adminDB.Exec("ALTER POLICY app_tenancy_isolation ON rls_entities "+
			"USING (tenant_id = current_setting('app.tenant_id', true))").Error)

		for range 2 {
			require.NoError(t, env.adminDB.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("SET LOCAL ROLE " + owner).Error; err != nil {
					return err
				}
				var canTemp bool
				if err := tx.Raw("SELECT has_database_privilege(current_database(), 'TEMP')").
					Scan(&canTemp).Error; err != nil {
					return err
				}
				require.False(t, canTemp)
				return env.prov.Install(ctx, tx, rlsModels)
			}))
		}
		var using string
		require.NoError(t, env.adminDB.Raw(`SELECT pg_get_expr(polqual, polrelid) FROM pg_policy
			WHERE polrelid = 'rls_entities'::regclass AND polname = 'app_tenancy_isolation'`).Scan(&using).Error)
		require.Contains(t, using, "app_tenancy_bound()", "the drifted policy was replaced")
		assertTenantIsolation(ctx, t, env)
	})
}

// The wanted policy is rendered once per enrolled table and reused for its
// partitions: a probe per partition costs a temp table each.
func (s *ProviderTestSuite) TestInstallRendersPolicyOncePerTable() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		require.NoError(t, env.adminDB.Exec("DROP TABLE IF EXISTS rls_many CASCADE").Error)
		stmts := []string{`CREATE TABLE rls_many (id varchar(50), tenant_id varchar(50) NOT NULL,
			partition_id varchar(50), name text) PARTITION BY LIST (tenant_id)`}
		const partitions = 30
		for i := range partitions {
			stmts = append(
				stmts,
				fmt.Sprintf("CREATE TABLE rls_many_%d PARTITION OF rls_many FOR VALUES IN ('T%d')", i, i),
			)
		}
		execAtomically(t, env.adminDB, strings.Join(stmts, ";"))
		defer func() { require.NoError(t, env.adminDB.Exec("DROP TABLE rls_many CASCADE").Error) }()
		models := []tenancy.ModelInfo{{Table: "rls_many", TenantColumn: "tenant_id", PartitionColumn: "partition_id"}}

		require.NoError(t, env.prov.Install(ctx, env.adminDB, models))
		renders := tenpg.CountPolicyRenders(t)
		require.NoError(t, env.prov.Install(ctx, env.adminDB, models))
		require.Equal(t, int64(1), renders.Load(), "one render for the table and its %d partitions", partitions)

		// Drift on one partition is still detected and repaired.
		require.NoError(t, env.adminDB.Exec("ALTER POLICY app_tenancy_isolation ON rls_many_7 USING (true)").Error)
		require.NoError(t, env.prov.Install(ctx, env.adminDB, models))
		var using string
		require.NoError(t, env.adminDB.Raw(`SELECT pg_get_expr(polqual, polrelid) FROM pg_policy
			WHERE polrelid = 'rls_many_7'::regclass AND polname = 'app_tenancy_isolation'`).Scan(&using).Error)
		require.Contains(t, using, "app_tenancy_bound()")
	})
}

// A partition that cannot carry row-level security (a foreign table) is not
// isolated when queried directly, so Install refuses it unless opted out.
func (s *ProviderTestSuite) TestInstallRefusesUnsecurablePartition() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		env := s.providerSetup(ctx, t, dsn)
		defer env.cleanup()
		require.NoError(t, env.adminDB.Exec("CREATE EXTENSION IF NOT EXISTS postgres_fdw").Error)
		require.NoError(t, env.adminDB.Exec("DROP TABLE IF EXISTS rls_fdw CASCADE").Error)
		require.NoError(t, env.adminDB.Exec("DROP SERVER IF EXISTS rls_fdw_remote CASCADE").Error)
		execAtomically(t, env.adminDB, `CREATE SERVER rls_fdw_remote FOREIGN DATA WRAPPER postgres_fdw;
			CREATE TABLE rls_fdw (id varchar(50), tenant_id varchar(50) NOT NULL,
				partition_id varchar(50)) PARTITION BY LIST (tenant_id);
			CREATE TABLE rls_fdw_local PARTITION OF rls_fdw FOR VALUES IN ('T1');
			CREATE FOREIGN TABLE rls_fdw_remote PARTITION OF rls_fdw FOR VALUES IN ('T2') SERVER rls_fdw_remote`)
		defer func() {
			require.NoError(t, env.adminDB.Exec("DROP TABLE rls_fdw CASCADE").Error)
			require.NoError(t, env.adminDB.Exec("DROP SERVER rls_fdw_remote CASCADE").Error)
		}()
		models := []tenancy.ModelInfo{{Table: "rls_fdw", TenantColumn: "tenant_id", PartitionColumn: "partition_id"}}

		err := env.prov.Install(ctx, env.adminDB, models)
		require.ErrorIs(t, err, tenpg.ErrUnsecurablePartition)
		require.Contains(t, err.Error(), "rls_fdw_remote")
		require.Contains(t, err.Error(), "WithAllowUnsecurablePartitions")

		optOut := tenpg.New(tenpg.WithAllowUnsecurablePartitions(true))
		require.NoError(t, optOut.Install(ctx, env.adminDB, models))
		var enforced bool
		require.NoError(t, env.adminDB.Raw(`SELECT relrowsecurity AND relforcerowsecurity FROM pg_class
			WHERE oid = 'rls_fdw_local'::regclass`).Scan(&enforced).Error)
		require.True(t, enforced, "securable partitions are still covered")
	})
}
