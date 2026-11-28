package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type hookCapture struct {
	binder dialect.TransactionBinder
}

func (h *hookCapture) RegisterTransactionBinder(fn dialect.TransactionBinder) error {
	h.binder = fn
	return nil
}

func (h *hookCapture) Name() string { return "stub" }
func (h *hookCapture) NormalizeDSN(raw string) (string, error) {
	return raw, nil
}
func (h *hookCapture) OpenConnection(
	context.Context, string, dialect.ConnectionOptions,
) (gorm.Dialector, *sql.DB, func() error, error) {
	err := errors.New("stub: OpenConnection not used")
	// Return a non-nil close so callers can always invoke it; never nil+err.
	closeFn := func() error { return err }
	return nil, nil, closeFn, err
}
func (h *hookCapture) QuoteIdentifier(s string) string               { return s }
func (h *hookCapture) RegisterAcquireHook(dialect.AcquireHook) error { return nil }
func (h *hookCapture) RegisterReleaseHook(dialect.ReleaseHook) error { return nil }
func (h *hookCapture) AdvisoryLock(context.Context, *gorm.DB, int64) (func(), error) {
	return func() {}, nil
}
func (h *hookCapture) IsRelationAlreadyExistsErr(error) bool { return false }

func TestBeforeAcquireSecureModes(t *testing.T) {
	t.Parallel()

	p := tenpg.New(
		tenpg.WithSecurityMode(tenancy.ModeHybrid),
		tenpg.WithAllowGlobalServices("admin-svc"),
	)
	require.Equal(t, tenancy.ModeHybrid, p.SecurityMode())

	ad := &hookCapture{}
	require.NoError(t, p.WireAdapter(ad))
	require.NotNil(t, ad.binder)
	bind := ad.binder

	// Missing claims → ErrClaimsRequired
	_, err := bind(context.Background())
	require.ErrorIs(t, err, tenancy.ErrClaimsRequired)

	// Bindable claims → transaction-local bind
	b, err := bind(tenancy.WithClaims(context.Background(), &tenancy.Claims{
		TenantID: "t1", PartitionIDs: []string{"p1"},
	}))
	require.NoError(t, err)
	require.Contains(t, b.SQL, "true)", "binding must be transaction-local (is_local = true)")
	require.False(t, b.Global)
	require.Equal(t, []any{"t1", "p1"}, b.Args)

	// Bare Skip → ErrSkipNotPermitted
	_, err = bind(tenancy.WithSkipEnforcement(context.Background()))
	require.ErrorIs(t, err, tenancy.ErrSkipNotPermitted)

	// Partition-only → ErrTenantIDRequired
	_, err = bind(tenancy.WithClaims(context.Background(), &tenancy.Claims{PartitionIDs: []string{"p1"}}))
	require.ErrorIs(t, err, tenancy.ErrTenantIDRequired)

	// Tenant-wide (empty partitions) allowed
	b, err = bind(tenancy.WithClaims(context.Background(), &tenancy.Claims{TenantID: "t1"}))
	require.NoError(t, err)
	require.False(t, b.IsZero())

	// Scoped SystemPrincipal without user claims
	b, err = bind(tenancy.WithSystemPrincipal(context.Background(), tenancy.SystemPrincipal{
		ServiceName: "job", TenantID: "t9", PartitionIDs: []string{"p9"},
	}))
	require.NoError(t, err)
	require.Equal(t, []any{"t9", "p9"}, b.Args)

	// AllowGlobal without allowlist → denied
	_, err = bind(tenancy.WithSystemPrincipal(context.Background(), tenancy.SystemPrincipal{
		ServiceName: "evil", AllowGlobal: true, Reason: "migration",
	}))
	require.ErrorIs(t, err, tenancy.ErrAllowGlobalDenied)

	// AllowGlobal with allowlisted service → explicit global marker
	b, err = bind(tenancy.WithSystemPrincipal(context.Background(), tenancy.SystemPrincipal{
		ServiceName: "admin-svc", AllowGlobal: true, Reason: "export",
	}))
	require.NoError(t, err)
	require.True(t, b.Global)
	require.Contains(t, b.SQL, "app.tenancy_global', '1', true")

	// Framework migration marker authorizes AllowGlobal
	b, err = bind(tenancy.WithFrameworkMigration(context.Background()))
	require.NoError(t, err)
	require.True(t, b.Global)

	// FailOpen still allows missing claims (match-all via the global marker)
	pOpen := tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailOpen))
	ad2 := &hookCapture{}
	require.NoError(t, pOpen.WireAdapter(ad2))
	b, err = ad2.binder(context.Background())
	require.NoError(t, err)
	require.True(t, b.Global)
}
