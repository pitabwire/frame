// Package postgres provides the Postgres concrete tenancy.Provider.
// It installs Row-Level Security policies at migration time and binds
// per-request tenancy state transaction-locally with every statement.
// Application code never references tenant_id or partition_id directly.
package postgres

// tenancyStampExpr identifies the current transaction. The binder stores it
// in app.tenancy_tx (transaction-local) next to the tenancy settings, and
// the policy only trusts settings carrying the current transaction's stamp.
// Epoch seconds are used instead of timestamp text so that TimeZone or
// DateStyle changes inside the transaction cannot alter the comparison.
const tenancyStampExpr = "(extract(epoch from transaction_timestamp()))::text"

// appTenancyBoundFn reports whether the tenancy settings were set by the
// binder for the current transaction: app.tenancy_tx must equal the current
// transaction's stamp. Values that outlived their transaction (session-level
// leftovers from older Frame versions, anything set via the unbound
// connection, the rest of a procedure body after a COMMIT) never carry it.
// A plain SQL STABLE function, so the policy evaluates it once per query in
// an InitPlan.
//
//nolint:gochecknoglobals // immutable value
var appTenancyBoundFn = sqlFunction{
	name:       "app_tenancy_bound",
	args:       "",
	returns:    "boolean",
	language:   "sql",
	volatility: "s",
	body: `
  SELECT current_setting('app.tenancy_tx', true) IS NOT DISTINCT FROM ` + tenancyStampExpr + `
`,
}

// appTenancyMatchesFn is kept for compatibility with custom policies that
// call it; Frame's own policy inlines the same rules (policyExpr). It is
// fail-closed like the policy:
//
//   - the settings must carry the current transaction's stamp
//     (app_tenancy_bound);
//   - app.tenancy_global = '1' (match-all contexts: authorized AllowGlobal,
//     Frame migrations, FailOpen without claims or with Skip): every row;
//   - otherwise the row's tenant must equal app.tenant_id and, when
//     app.partition_id is set, its partition must appear in that
//     comma-separated list (empty partition list = the whole tenant).
//
// It runs once per row; prefer policyExpr in new policies.
//
//nolint:gochecknoglobals // immutable value
var appTenancyMatchesFn = sqlFunction{
	name:       "app_tenancy_matches",
	args:       "row_tenant_id text, row_partition_id text",
	returns:    "boolean",
	language:   "plpgsql",
	volatility: "s",
	body: `
BEGIN
    IF NOT app_tenancy_bound() THEN
        RETURN false;
    END IF;
    IF current_setting('app.tenancy_global', true) = '1' THEN
        RETURN true;
    END IF;
    RETURN coalesce(current_setting('app.tenant_id', true), '') <> ''
    AND row_tenant_id = current_setting('app.tenant_id', true)
    AND (
        coalesce(current_setting('app.partition_id', true), '') = ''
        OR row_partition_id = ANY(string_to_array(current_setting('app.partition_id', true), ','))
    );
END;
`,
}

// policyExpr is the policy's USING and WITH CHECK expression, with the same
// rules as app_tenancy_matches. Every setting is read in a scalar subquery,
// which Postgres evaluates once per query (an InitPlan, re-evaluated on
// each execution of a cached plan), so only the column comparisons run per
// row. %[1]s and %[2]s are the quoted tenant and partition columns. An
// unset tenant yields NULL, so it matches no row.
const policyExpr = "(SELECT app_tenancy_bound()) AND (" +
	"(SELECT current_setting('app.tenancy_global', true) = '1') OR (" +
	"%[1]s = (SELECT nullif(current_setting('app.tenant_id', true), '')) AND (" +
	"(SELECT coalesce(current_setting('app.partition_id', true), '') = '') OR " +
	"%[2]s = ANY ((SELECT string_to_array(current_setting('app.partition_id', true), ','))::text[]))))"

// tenancyPolicyName is the name of the policy Install owns on every enrolled
// table; tenancyPolicyStaging is the name a replacement is created under
// before it takes over (see replacePolicy).
const (
	tenancyPolicyName    = "app_tenancy_isolation"
	tenancyPolicyStaging = "app_tenancy_isolation_next"
)

// Per-table DDL applied by Install, only for the parts that differ from the
// wanted state. Each takes an ACCESS EXCLUSIVE lock on the table. Quoting
// is performed by the caller (via the dialect adapter's QuoteIdentifier):
// these strings receive pre-quoted table names and policy expressions.
const (
	lockTable      = "LOCK TABLE ONLY %s IN ACCESS EXCLUSIVE MODE"
	alterEnableRLS = "ALTER TABLE ONLY %s ENABLE ROW LEVEL SECURITY"
	alterForceRLS  = "ALTER TABLE ONLY %s FORCE ROW LEVEL SECURITY"
	createPolicy   = "CREATE POLICY %s ON %s AS PERMISSIVE FOR ALL TO PUBLIC USING (%s) WITH CHECK (%s)"
	alterPolicy    = "ALTER POLICY " + tenancyPolicyName + " ON %s TO PUBLIC USING (%s) WITH CHECK (%s)"
	dropPolicy     = "DROP POLICY " + tenancyPolicyName + " ON %s"
	renamePolicy   = "ALTER POLICY " + tenancyPolicyStaging + " ON %s RENAME TO " + tenancyPolicyName
)

// relationStateSelect reads a relation's RLS flags and Frame's policy on
// it, as pg_get_expr renders the policy expressions, plus any other
// permissive policies. It reads the catalog only and takes no table lock.
const relationStateSelect = `
       c.relrowsecurity AS row_security,
       c.relforcerowsecurity AS force_row_security,
       p.oid IS NOT NULL AS has_policy,
       coalesce(p.polcmd::text, '') AS policy_cmd,
       coalesce(p.polpermissive, false) AS policy_permissive,
       coalesce(p.polroles = '{0}'::oid[], false) AS policy_public,
       pg_get_expr(p.polqual, p.polrelid) AS policy_using,
       pg_get_expr(p.polwithcheck, p.polrelid) AS policy_check,
       EXISTS (SELECT 1 FROM pg_policy s
               WHERE s.polrelid = c.oid AND s.polname = '` + tenancyPolicyStaging + `') AS has_staging,
       (SELECT string_agg(o.polname, ', ' ORDER BY o.polname) FROM pg_policy o
        WHERE o.polrelid = c.oid AND o.polpermissive
          AND o.polname NOT IN ('` + tenancyPolicyName + `', '` + tenancyPolicyStaging + `')) AS other_permissive
FROM pg_class c
LEFT JOIN pg_policy p ON p.polrelid = c.oid AND p.polname = '` + tenancyPolicyName + `'`

// tableStateSQL reads one relation's state. The parameter is its quoted
// name.
const tableStateSQL = "SELECT" + relationStateSelect + `
WHERE c.oid = to_regclass(?)`

// treeStateSQL reads, in one query, the state of a table and of every
// relation that inherits from it at any depth: the partitions of a
// partitioned table (what pg_partition_tree returns) and plain inheritance
// children. A query on one of them directly is not filtered by the
// parent's policy, so each needs its own. securable is false for relations
// that cannot carry RLS, such as foreign-table partitions. Each name is
// rendered as regclass text, quoted and qualified as needed. The table
// comes first. Both parameters are its quoted name.
const treeStateSQL = `
WITH RECURSIVE tree(relid) AS (
    SELECT to_regclass(?)::oid
    UNION
    SELECT i.inhrelid FROM pg_inherits i JOIN tree t ON i.inhparent = t.relid
)
SELECT c.oid::regclass::text AS name,
       c.relkind IN ('r', 'p') AS securable,` + relationStateSelect + `
JOIN tree t ON t.relid = c.oid
ORDER BY c.oid = to_regclass(?)::oid DESC, c.oid`

// The wanted policy expressions are rendered by creating the policy on a
// transaction-scoped temporary copy of the table's columns (LIKE takes only
// ACCESS SHARE on the source) and reading them back with pg_get_expr, so
// they compare exactly with the expressions of the real policy whatever
// the column types and casts. The transaction is always rolled back.
const (
	policyProbeTable = "frame_tenancy_policy_probe"
	createProbeTable = "CREATE TEMP TABLE " + policyProbeTable + " (LIKE %s) ON COMMIT DROP"
	dropProbeTable   = "DROP TABLE pg_temp." + policyProbeTable
	probeExprSQL     = `SELECT pg_get_expr(polqual, polrelid) AS policy_using,
       pg_get_expr(polwithcheck, polrelid) AS policy_check
FROM pg_policy WHERE polrelid = 'pg_temp.` + policyProbeTable + `'::regclass`
)

// functionStateSQL reads the installed definition of a helper function in
// the schema CREATE FUNCTION would put it in. The parameters are its name and
// its identity arguments as pg_get_function_identity_arguments renders them.
const functionStateSQL = `
SELECT p.prosrc AS body,
       l.lanname AS language,
       p.provolatile::text AS volatility,
       pg_get_function_result(p.oid) AS returns,
       p.prosecdef AS security_definer,
       p.proisstrict AS strict,
       p.proleakproof AS leakproof,
       p.proconfig IS NULL AS no_config
FROM pg_proc p
JOIN pg_language l ON l.oid = p.prolang
WHERE p.proname = ?
  AND p.pronamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())
  AND pg_get_function_identity_arguments(p.oid) = ?`

// installFunctionsLock is the transaction-level advisory lock key that
// serializes helper-function replacement between concurrent installs:
// CREATE OR REPLACE FUNCTION racing itself fails with "tuple concurrently
// updated" or a duplicate pg_proc key.
const installFunctionsLock int64 = 0x6672616d65746e66 // "frametnf"
