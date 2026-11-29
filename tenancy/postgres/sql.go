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
const appTenancyBoundFn = `
CREATE OR REPLACE FUNCTION app_tenancy_bound() RETURNS boolean AS $$
  SELECT current_setting('app.tenancy_tx', true) IS NOT DISTINCT FROM ` + tenancyStampExpr + `
$$ LANGUAGE sql STABLE;
`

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
const appTenancyMatchesFn = `
CREATE OR REPLACE FUNCTION app_tenancy_matches(
    row_tenant_id text,
    row_partition_id text
) RETURNS boolean AS $$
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
$$ LANGUAGE plpgsql STABLE;
`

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

// alterEnableRLS, alterForceRLS, dropPolicy, createPolicy are the per-
// table statements applied by Install. Quoting is performed by the
// caller (via the dialect adapter's QuoteIdentifier) — these strings
// receive pre-quoted table and column names.
const (
	alterEnableRLS = "ALTER TABLE %s ENABLE ROW LEVEL SECURITY"
	alterForceRLS  = "ALTER TABLE %s FORCE ROW LEVEL SECURITY"
	dropPolicy     = "DROP POLICY IF EXISTS app_tenancy_isolation ON %s"
	createPolicy   = "CREATE POLICY app_tenancy_isolation ON %s FOR ALL USING (%s) WITH CHECK (%s)"
)
