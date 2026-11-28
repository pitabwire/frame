// Package postgres provides the Postgres concrete tenancy.Provider.
// It installs Row-Level Security policies at migration time and binds
// per-request tenancy state transaction-locally with every statement.
// Application code never references tenant_id or partition_id directly.
package postgres

// appTenancyMatchesFn is the Postgres-side helper installed once per
// database. It reads the transaction-local settings applied by the
// provider's binder with every statement:
//
//   - app.tenancy_global = '1' (match-all contexts: authorized AllowGlobal,
//     Frame migrations, FailOpen without claims or with Skip): every row.
//   - otherwise the row's tenant must equal app.tenant_id, and, when
//     app.partition_id is set, its partition must appear in that
//     comma-separated list (empty partition list = the whole tenant).
//
// Fail-closed: with neither a tenant nor the global marker set, no row is
// visible. Anything that runs outside the binder (an unbound connection,
// statements after a stray COMMIT) therefore sees nothing instead of
// everything.
const appTenancyMatchesFn = `
CREATE OR REPLACE FUNCTION app_tenancy_matches(
    row_tenant_id text,
    row_partition_id text
) RETURNS boolean AS $$
BEGIN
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

// appTenancyMatchesLegacyFn is the pre-v3.1 policy, kept behind
// WithUnboundMatchAll for rollouts that still have old (session-binding)
// pods: an unset tenant is match-all.
const appTenancyMatchesLegacyFn = `
CREATE OR REPLACE FUNCTION app_tenancy_matches(
    row_tenant_id text,
    row_partition_id text
) RETURNS boolean AS $$
BEGIN
    IF current_setting('app.tenancy_global', true) = '1' THEN
        RETURN true;
    END IF;
    RETURN (
        coalesce(current_setting('app.tenant_id', true), '') = ''
        OR row_tenant_id = current_setting('app.tenant_id', true)
    ) AND (
        coalesce(current_setting('app.partition_id', true), '') = ''
        OR row_partition_id = ANY(string_to_array(current_setting('app.partition_id', true), ','))
    );
END;
$$ LANGUAGE plpgsql STABLE;
`

// alterEnableRLS, alterForceRLS, dropPolicy, createPolicy are the per-
// table statements applied by Install. Quoting is performed by the
// caller (via the dialect adapter's QuoteIdentifier) — these strings
// receive pre-quoted table and column names.
const (
	alterEnableRLS = "ALTER TABLE %s ENABLE ROW LEVEL SECURITY"
	alterForceRLS  = "ALTER TABLE %s FORCE ROW LEVEL SECURITY"
	dropPolicy     = "DROP POLICY IF EXISTS app_tenancy_isolation ON %s"
	createPolicy   = "CREATE POLICY app_tenancy_isolation ON %s FOR ALL " +
		"USING (app_tenancy_matches(%s, %s)) " +
		"WITH CHECK (app_tenancy_matches(%s, %s))"
)
