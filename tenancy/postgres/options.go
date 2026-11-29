package postgres

import "github.com/pitabwire/frame/v3/tenancy"

// Option configures a Provider.
type Option func(*Provider)

// WithSecurityMode sets the provider security mode (default ModeFailOpen).
func WithSecurityMode(m tenancy.SecurityMode) Option {
	return func(p *Provider) {
		p.mode = m
	}
}

// WithAllowGlobalServices sets the allowlist of ServiceName values that may
// use SystemPrincipal.AllowGlobal for match-all elevation.
func WithAllowGlobalServices(names ...string) Option {
	return func(p *Provider) {
		p.setAllowGlobalServices(names...)
	}
}

// WithEnrollmentStrict enables strict enrollment: migrate fails if models
// look tenanted but do not implement tenancy.Tenanted and are not Unscoped.
func WithEnrollmentStrict(strict bool) Option {
	return func(p *Provider) {
		p.enrollmentStrict = strict
	}
}

// SetEnrollmentStrict updates strict enrollment after construction.
func (p *Provider) SetEnrollmentStrict(strict bool) {
	p.enrollmentStrict = strict
}

// WithAllowOtherPermissivePolicies lets Install proceed when an enrolled
// table (or one of its partitions) carries PERMISSIVE policies other than
// Frame's. Postgres ORs permissive policies together, so any such policy
// widens what Frame's policy admits and can void tenant isolation. By
// default Install refuses them with ErrPermissivePolicyConflict; with this
// option it logs each one at Error and continues. Use it only when every
// such policy has been reviewed to admit no cross-tenant rows.
func WithAllowOtherPermissivePolicies(allow bool) Option {
	return func(p *Provider) {
		p.allowOtherPermissive = allow
	}
}

// WithAllowUnsecurablePartitions lets Install proceed when an enrolled
// table has a partition (or inheritance child) that cannot carry row-level
// security, such as a foreign table. A query on such a partition directly
// is not isolated. By default Install refuses it with
// ErrUnsecurablePartition; with this option it logs each one at Error and
// continues.
func WithAllowUnsecurablePartitions(allow bool) Option {
	return func(p *Provider) {
		p.allowUnsecurablePartitions = allow
	}
}
