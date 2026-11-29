package postgres_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"github.com/pitabwire/frame/v3/tests"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"gorm.io/gorm"
)

type AdapterTestSuite struct {
	tests.BaseTestSuite
}

func TestAdapterSuite(t *testing.T) {
	suite.Run(t, &AdapterTestSuite{})
}

func (s *AdapterTestSuite) TestQuoteIdentifierEscapesEmbeddedQuotes() {
	a := postgres.New()
	s.Require().Equal(`"table"`, a.QuoteIdentifier("table"))
	s.Require().Equal(`"tab""le"`, a.QuoteIdentifier(`tab"le`))
}

func (s *AdapterTestSuite) TestIsRelationAlreadyExistsErrDetection() {
	a := postgres.New()
	s.Require().True(a.IsRelationAlreadyExistsErr(&pgconn.PgError{Code: "42P07"}))
	s.Require().True(a.IsRelationAlreadyExistsErr(errors.New(`relation "x" already exists`)))
	s.Require().False(a.IsRelationAlreadyExistsErr(&pgconn.PgError{Code: "23505"}))
	s.Require().False(a.IsRelationAlreadyExistsErr(nil))
}

func (s *AdapterTestSuite) TestOpenConnectionRunsAcquireHook() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		a := postgres.New()
		var acquired int32
		require.NoError(t, a.RegisterAcquireHook(func(_ context.Context, _ dialect.DialectConn) error {
			atomic.AddInt32(&acquired, 1)
			return nil
		}))

		_, sqlDB, closeFn, err := a.OpenConnection(ctx, dsn, dialect.ConnectionOptions{MaxOpen: 2})
		require.NoError(t, err)
		defer func() { _ = closeFn() }()

		row := sqlDB.QueryRowContext(ctx, "SELECT 1")
		var got int
		require.NoError(t, row.Scan(&got))
		require.Equal(t, 1, got)

		// At least one acquire happened to serve SELECT 1.
		require.GreaterOrEqual(t, atomic.LoadInt32(&acquired), int32(1))
	})
}

func (s *AdapterTestSuite) TestAcquireHookFailureDropsConn() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		a := postgres.New()
		require.NoError(t, a.RegisterAcquireHook(func(_ context.Context, _ dialect.DialectConn) error {
			return errors.New("boom")
		}))

		_, sqlDB, closeFn, err := a.OpenConnection(ctx, dsn, dialect.ConnectionOptions{MaxOpen: 1})
		require.NoError(t, err)
		defer func() { _ = closeFn() }()

		// With MaxOpen=1 and the hook returning an error, the acquire is
		// rejected and the query surfaces a database error.
		err = sqlDB.QueryRowContext(ctx, "SELECT 1").Scan(new(int))
		require.Error(t, err)
	})
}

func (s *AdapterTestSuite) TestOpenConnectionForcesMaxIdleConnsZero() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		a := postgres.New()
		_, sqlDB, closeFn, err := a.OpenConnection(ctx, dsn, dialect.ConnectionOptions{MaxOpen: 4})
		require.NoError(t, err)
		defer func() { _ = closeFn() }()

		// Run a query so the pool has at least seen one acquire/release cycle.
		var got int
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT 1").Scan(&got))

		// MaxIdleConns=0 means no idle conns are cached at the *sql.DB layer.
		// All releases flow through pgxpool — this is the invariant the
		// tenancy hook chain relies on.
		require.Equal(t, 0, sqlDB.Stats().Idle,
			"adapter must force MaxIdleConns=0 so every release flows through pgxpool")
	})
}

func (s *AdapterTestSuite) TestAdvisoryLockAcquireAndRelease() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx := t.Context()
		dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

		a := postgres.New()
		dialector, _, closeFn, err := a.OpenConnection(ctx, dsn, dialect.ConnectionOptions{MaxOpen: 4})
		require.NoError(t, err)
		defer func() { _ = closeFn() }()

		db, err := gorm.Open(dialector, &gorm.Config{})
		require.NoError(t, err)

		release, err := a.AdvisoryLock(ctx, db, 999_888_777)
		require.NoError(t, err)
		require.NotNil(t, release)
		release()

		// Re-acquire after release succeeds.
		release2, err := a.AdvisoryLock(ctx, db, 999_888_777)
		require.NoError(t, err)
		release2()
	})
}

// In hybrid tenancy mode a statement without claims or elevation is
// rejected by the transaction binder. The release func must unlock under the
// acquire ctx's elevation even after that ctx is cancelled, so the session
// lock is gone once release returns and another session can take it (#723).
func (s *AdapterTestSuite) TestAdvisoryLockReleaseKeepsElevationInHybridMode() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		dsn := dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String()
		const lockID int64 = 999_888_778

		a := postgres.New()
		require.NoError(t, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeHybrid)).WireAdapter(a))
		dialector, _, closeFn, err := a.OpenConnection(t.Context(), dsn, dialect.ConnectionOptions{MaxOpen: 4})
		require.NoError(t, err)
		defer func() { _ = closeFn() }()
		db, err := gorm.Open(dialector, &gorm.Config{})
		require.NoError(t, err)

		lockCtx, cancel := context.WithCancel(tenancy.WithFrameworkMigration(t.Context()))
		release, err := a.AdvisoryLock(lockCtx, db, lockID)
		require.NoError(t, err)
		require.Equal(t, 1, advisoryLockHolders(t, dsn, lockID))

		cancel()
		release()
		require.Zero(t, advisoryLockHolders(t, dsn, lockID),
			"release must unlock the session lock while the pool stays open")

		// A different session takes the lock without waiting.
		other, err := pgx.Connect(t.Context(), dsn)
		require.NoError(t, err)
		defer other.Close(context.Background())
		var acquired bool
		require.NoError(t, other.QueryRow(t.Context(), "SELECT pg_try_advisory_lock($1)", lockID).Scan(&acquired))
		require.True(t, acquired)
	})
}

func advisoryLockHolders(t *testing.T, dsn string, key int64) int {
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

// If the session holding the lock dies, release must not hand the broken
// connection back for reuse: the pool replaces it, and the lock is gone with
// the session.
func (s *AdapterTestSuite) TestAdvisoryLockReleaseAfterSessionLoss() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		dsn := dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String()
		const lockID int64 = 999_888_779

		a := postgres.New()
		require.NoError(t, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeHybrid)).WireAdapter(a))
		dialector, sqlDB, closeFn, err := a.OpenConnection(t.Context(), dsn, dialect.ConnectionOptions{MaxOpen: 1})
		require.NoError(t, err)
		defer func() { _ = closeFn() }()
		db, err := gorm.Open(dialector, &gorm.Config{})
		require.NoError(t, err)

		lockCtx := tenancy.WithFrameworkMigration(t.Context())
		release, err := a.AdvisoryLock(lockCtx, db, lockID)
		require.NoError(t, err)
		require.Equal(t, 1, advisoryLockHolders(t, dsn, lockID))

		admin, err := pgx.Connect(t.Context(), dsn)
		require.NoError(t, err)
		defer admin.Close(context.Background())
		var terminated bool
		require.NoError(t, admin.QueryRow(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_locks
			WHERE locktype = 'advisory' AND granted AND objsubid = 1
			  AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid`, lockID).
			Scan(&terminated))
		require.True(t, terminated)

		release()

		require.Eventually(t, func() bool { return advisoryLockHolders(t, dsn, lockID) == 0 },
			2*time.Second, 20*time.Millisecond)
		var one int
		require.NoError(t, sqlDB.QueryRowContext(lockCtx, "SELECT 1").Scan(&one),
			"the pool must replace the lost connection")
	})
}
