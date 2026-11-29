package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
)

// Provider is the Postgres concrete tenancy.Provider. It installs RLS
// policies during Migrate and binds per-request tenancy state
// transaction-locally on every operation (see resolveBinding).
//
// Security modes (see tenancy.SecurityMode):
//   - ModeFailOpen (default): nil/empty/Skip → clear session (match-all).
//   - ModeHybrid / ModeFailClosed: require bindable claims or authorized
//     SystemPrincipal; bare Skip rejected; partition-only rejected.
//
// Binding is transaction-scoped and stateless: every operation's
// transaction starts with set_config(..., true), so it works unchanged behind
// PgBouncer in transaction mode. See docs/datastore.md.
type Provider struct {
	adapter             dialect.DialectAdapter
	mode                tenancy.SecurityMode
	allowGlobalServices map[string]struct{}
	enrollmentStrict    bool
}

// New returns a Postgres tenancy provider with optional configuration.
func New(opts ...Option) *Provider {
	p := &Provider{
		mode:                tenancy.ModeFailOpen,
		allowGlobalServices: make(map[string]struct{}),
	}
	for _, o := range opts {
		if o != nil {
			o(p)
		}
	}
	return p
}

// Name implements tenancy.Provider.
func (*Provider) Name() string { return "postgres-rls" }

// Capabilities implements tenancy.Provider.
func (*Provider) Capabilities() tenancy.Capabilities {
	return tenancy.Capabilities{EnforcesAtStorage: true}
}

// SetSecurityMode implements tenancy.ModeAware.
func (p *Provider) SetSecurityMode(m tenancy.SecurityMode) { p.mode = m }

// SecurityMode implements tenancy.ModeAware.
func (p *Provider) SecurityMode() tenancy.SecurityMode { return p.mode }

// SetAllowGlobalServices implements tenancy.AllowGlobalAware.
func (p *Provider) SetAllowGlobalServices(names ...string) {
	p.setAllowGlobalServices(names...)
}

// AllowGlobalServices implements tenancy.AllowGlobalAware.
func (p *Provider) AllowGlobalServices() []string {
	out := make([]string, 0, len(p.allowGlobalServices))
	for n := range p.allowGlobalServices {
		out = append(out, n)
	}
	return out
}

func (p *Provider) setAllowGlobalServices(names ...string) {
	if p.allowGlobalServices == nil {
		p.allowGlobalServices = make(map[string]struct{})
	}
	// Replace set when called from SetAllowGlobalServices / option.
	p.allowGlobalServices = make(map[string]struct{}, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" {
			p.allowGlobalServices[n] = struct{}{}
		}
	}
}

// EnrollmentStrict reports whether strict enrollment is enabled.
func (p *Provider) EnrollmentStrict() bool { return p.enrollmentStrict }

// Install implements tenancy.Provider.
func (p *Provider) Install(_ context.Context, db *gorm.DB, models []tenancy.ModelInfo) error {
	if db == nil {
		return errors.New("tenancy/postgres: nil db")
	}
	if err := db.Exec(appTenancyBoundFn).Error; err != nil {
		return fmt.Errorf("install app_tenancy_bound: %w", err)
	}
	if err := db.Exec(appTenancyMatchesFn).Error; err != nil {
		return fmt.Errorf("install app_tenancy_matches: %w", err)
	}
	for _, m := range models {
		if applyErr := p.applyTenancyPolicy(db, m); applyErr != nil {
			return fmt.Errorf("enable RLS on %s: %w", m.Table, applyErr)
		}
	}
	return nil
}

func (p *Provider) applyTenancyPolicy(db *gorm.DB, m tenancy.ModelInfo) error {
	quote := func(s string) string {
		if p.adapter != nil {
			return p.adapter.QuoteIdentifier(s)
		}
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	quoted := quote(m.Table)
	tenantCol := quote(m.TenantColumn)
	partitionCol := quote(m.PartitionColumn)

	expr := fmt.Sprintf(policyExpr, tenantCol, partitionCol)
	stmts := []string{
		fmt.Sprintf(alterEnableRLS, quoted),
		fmt.Sprintf(alterForceRLS, quoted),
		fmt.Sprintf(dropPolicy, quoted),
		fmt.Sprintf(createPolicy, quoted, expr, expr),
	}
	// One transaction per table: an existing policy (e.g. one from an older
	// Frame version) is replaced atomically, and concurrent installs
	// serialize on the table lock instead of racing DROP/CREATE.
	return db.Transaction(func(tx *gorm.DB) error {
		for _, sql := range stmts {
			if err := tx.Exec(sql).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// bindTenancySQL binds tenancy transaction-locally (is_local = true):
// Postgres discards it when the transaction that runs the operation ends.
const bindTenancySQL = "SELECT set_config('app.tenant_id', $1, true), " +
	"set_config('app.partition_id', $2, true), set_config('app.tenancy_global', '', true), " +
	"set_config('app.tenancy_tx', " + tenancyStampExpr + ", true)"

// bindGlobalSQL marks a match-all context explicitly; the fail-closed
// policy shows every row only when this marker is set.
const bindGlobalSQL = "SELECT set_config('app.tenant_id', '', true), " +
	"set_config('app.partition_id', '', true), set_config('app.tenancy_global', '1', true), " +
	"set_config('app.tenancy_tx', " + tenancyStampExpr + ", true)"

// globalBinding is the binding of every match-all context.
//
//nolint:gochecknoglobals // immutable value
var globalBinding = dialect.TransactionBinding{SQL: bindGlobalSQL, Global: true}

// WireAdapter implements tenancy.Provider. It registers a stateless
// TransactionBinder: every datastore operation runs in a transaction whose
// first statement binds the caller's tenancy with set_config(..., true).
// No session-level state is set on connections, so the binding is correct
// behind PgBouncer transaction pooling and under database/sql connection
// hand-off.
func (p *Provider) WireAdapter(adapter dialect.DialectAdapter) error {
	if adapter == nil {
		return errors.New("tenancy/postgres: nil adapter")
	}
	registrar, ok := adapter.(dialect.TransactionBinderRegistrar)
	if !ok {
		return fmt.Errorf("tenancy/postgres: adapter %q cannot apply transaction-scoped bindings", adapter.Name())
	}
	p.adapter = adapter
	if err := registrar.RegisterTransactionBinder(p.resolveBinding); err != nil {
		return fmt.Errorf("register transaction binder: %w", err)
	}
	return nil
}

// WireGorm implements tenancy.Provider.
func (*Provider) WireGorm(_ *gorm.DB) error { return nil }

// resolveBinding decides the tenancy binding for the operation carried by ctx
// per SecurityMode. Match-all contexts (FailOpen without claims, explicit
// Skip in FailOpen, authorized AllowGlobal including Frame migrations) get
// the explicit global marker; the policy is otherwise fail-closed.
// See design: Transparent Multi-Tenant Isolation for Frame.
func (p *Provider) resolveBinding(ctx context.Context) (dialect.TransactionBinding, error) {
	if sp, ok := tenancy.SystemPrincipalFromContext(ctx); ok {
		return p.bindingForPrincipal(ctx, sp)
	}
	return p.bindingForClaims(tenancy.ClaimsFromContext(ctx))
}

func (p *Provider) bindingForPrincipal(
	ctx context.Context, sp tenancy.SystemPrincipal,
) (dialect.TransactionBinding, error) {
	// (1) Authorized global elevation → match-all
	if sp.AllowGlobal {
		if p.mode.IsSecure() && !p.allowGlobalAuthorized(ctx, sp) {
			return dialect.TransactionBinding{}, tenancy.ErrAllowGlobalDenied
		}
		return globalBinding, nil
	}
	// (2) Scoped system principal → bind principal scope
	if sp.TenantID == "" {
		return dialect.TransactionBinding{}, tenancy.ErrTenantIDRequired
	}
	bind := (&tenancy.Claims{TenantID: sp.TenantID, PartitionIDs: sp.PartitionIDs}).Normalize()
	if err := bind.Validate(); err != nil {
		return dialect.TransactionBinding{}, err
	}
	return tenancyBinding(bind), nil
}

func (p *Provider) bindingForClaims(claims *tenancy.Claims) (dialect.TransactionBinding, error) {
	// (3) Explicit Skip without SystemPrincipal
	if claims != nil && claims.Skip {
		if p.mode == tenancy.ModeFailOpen {
			return globalBinding, nil
		}
		return dialect.TransactionBinding{}, tenancy.ErrSkipNotPermitted
	}
	// (4) Normal claims bind
	if claims != nil && !claims.IsEmpty() {
		claims = claims.Normalize()
		if p.mode.IsSecure() && claims.TenantID == "" {
			return dialect.TransactionBinding{}, tenancy.ErrTenantIDRequired
		}
		if err := claims.Validate(); err != nil {
			return dialect.TransactionBinding{}, err
		}
		return tenancyBinding(claims), nil
	}
	// (5) Missing / empty claims
	if p.mode == tenancy.ModeFailOpen {
		return globalBinding, nil
	}
	return dialect.TransactionBinding{}, tenancy.ErrClaimsRequired
}

func tenancyBinding(claims *tenancy.Claims) dialect.TransactionBinding {
	return dialect.TransactionBinding{
		SQL:  bindTenancySQL,
		Args: []any{claims.TenantID, strings.Join(claims.PartitionIDs, ",")},
	}
}

func (p *Provider) allowGlobalAuthorized(ctx context.Context, sp tenancy.SystemPrincipal) bool {
	if tenancy.IsFrameworkMigration(ctx) {
		return true
	}
	if p.allowGlobalServices == nil {
		return false
	}
	_, ok := p.allowGlobalServices[sp.ServiceName]
	return ok
}

var (
	_ tenancy.Provider         = (*Provider)(nil)
	_ tenancy.ModeAware        = (*Provider)(nil)
	_ tenancy.AllowGlobalAware = (*Provider)(nil)
)
