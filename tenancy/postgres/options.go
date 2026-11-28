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

// WithUnboundMatchAll installs the legacy policy in which a statement with
// no tenancy binding at all is match-all. The default is fail-closed: only
// the explicit global marker (match-all contexts) or a bound tenant makes
// rows visible. Use it only while old Frame versions (session-level
// binding, no global marker) still run against the same database.
func WithUnboundMatchAll(enabled bool) Option {
	return func(p *Provider) {
		p.unboundMatchAll = enabled
	}
}
