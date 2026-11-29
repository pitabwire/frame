package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pitabwire/util"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/datastore/dialect"
)

const idleTimeToMaxLifeTimeDivisor = 2
const migrationLockRetryInterval = 200 * time.Millisecond
const releaseHookTimeout = 5 * time.Second
const advisoryUnlockTimeout = 5 * time.Second

// Adapter is the Postgres concrete implementation of
// dialect.DialectAdapter. Construct with New; hook registration must
// happen BEFORE OpenConnection.
//
// Hook dispatch design: at OpenConnection time the current hook chain
// is captured into per-pool closures (see makeAcquireDispatcher /
// makeReleaseDispatcher). Each pool runs against its own immutable
// snapshot — no lock taken on the hot path, no allocation per
// acquire/release, and a second OpenConnection on the same adapter
// cannot mutate state observed by an in-flight first pool's hooks.
type Adapter struct {
	mu           sync.RWMutex
	acquireHooks []dialect.AcquireHook
	releaseHooks []dialect.ReleaseHook
	binder       dialect.TransactionBinder
}

// RegisterTransactionBinder implements dialect.TransactionBinderRegistrar.
func (a *Adapter) RegisterTransactionBinder(fn dialect.TransactionBinder) error {
	if fn == nil {
		return errors.New("dialect/postgres: nil transaction binder")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.binder != nil {
		return errors.New("dialect/postgres: a transaction binder is already registered")
	}
	a.binder = fn
	return nil
}

// New returns a fresh Adapter with no registered hooks.
func New() *Adapter {
	return &Adapter{}
}

// Name implements dialect.DialectAdapter.
func (*Adapter) Name() string { return "postgres" }

// NormalizeDSN implements dialect.DialectAdapter.
func (*Adapter) NormalizeDSN(raw string) (string, error) {
	return NormalizeDSN(raw)
}

// QuoteIdentifier implements dialect.DialectAdapter.
func (*Adapter) QuoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// IsRelationAlreadyExistsErr implements dialect.DialectAdapter.
// Detects SQLSTATE 42P07 ("relation already exists"), used to gracefully
// handle concurrent migration startup races.
func (*Adapter) IsRelationAlreadyExistsErr(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42P07"
	}
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already exists")
}

// RegisterAcquireHook implements dialect.DialectAdapter.
func (a *Adapter) RegisterAcquireHook(fn dialect.AcquireHook) error {
	if fn == nil {
		return errors.New("dialect/postgres: nil acquire hook")
	}
	a.mu.Lock()
	a.acquireHooks = append(a.acquireHooks, fn)
	a.mu.Unlock()
	return nil
}

// RegisterReleaseHook implements dialect.DialectAdapter.
func (a *Adapter) RegisterReleaseHook(fn dialect.ReleaseHook) error {
	if fn == nil {
		return errors.New("dialect/postgres: nil release hook")
	}
	a.mu.Lock()
	a.releaseHooks = append(a.releaseHooks, fn)
	a.mu.Unlock()
	return nil
}

// pgxDialectConn wraps a *pgx.Conn (the underlying connection passed by
// pgxpool's PrepareConn / AfterRelease callbacks) so it satisfies
// dialect.DialectConn without leaking pgx types past the boundary.
type pgxDialectConn struct {
	c *pgx.Conn
}

func (w *pgxDialectConn) Exec(ctx context.Context, query string, args ...any) error {
	_, err := w.c.Exec(ctx, query, args...)
	return err
}

// makeAcquireDispatcher captures a stable snapshot of the registered
// acquire hooks and returns a pgxpool.PrepareConn callback that closes
// over it. Each pool opened from this adapter receives its own snapshot,
// so concurrent OpenConnection calls on the same adapter cannot mutate
// state observed by an in-flight pool's hook dispatch.
//
// pgxpool semantics of the (bool, error) return value:
//   - (true,  nil): conn accepted, used by caller.
//   - (true,  err): conn accepted, err returned to caller anyway.
//   - (false, nil): conn destroyed, transparent retry on a new conn.
//   - (false, err): conn destroyed, err returned to caller (no retry).
//
// Tenancy session-binding failures must surface to the caller — we
// therefore return (false, hookErr) on any hook error so the query
// fails fast rather than running on an unscoped conn.
func (a *Adapter) makeAcquireDispatcher() func(context.Context, *pgx.Conn) (bool, error) {
	run := a.acquireHookRunner()
	if run == nil {
		return func(context.Context, *pgx.Conn) (bool, error) { return true, nil }
	}
	return func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		if err := run(ctx, conn); err != nil {
			util.Log(ctx).WithError(err).Warn("dialect/postgres: acquire hook failed; dropping conn")
			return false, err
		}
		return true, nil
	}
}

// acquireHookRunner snapshots the registered acquire hooks and returns a
// function that runs them in order, or nil when there are none.
func (a *Adapter) acquireHookRunner() func(context.Context, *pgx.Conn) error {
	a.mu.RLock()
	hooks := append([]dialect.AcquireHook(nil), a.acquireHooks...)
	a.mu.RUnlock()
	if len(hooks) == 0 {
		return nil
	}
	return func(ctx context.Context, conn *pgx.Conn) error {
		wrapped := &pgxDialectConn{c: conn}
		for _, h := range hooks {
			if err := h(ctx, wrapped); err != nil {
				return err
			}
		}
		return nil
	}
}

// makeReleaseDispatcher captures a stable snapshot of the registered
// release hooks and returns a pgxpool.AfterRelease callback. pgxpool's
// AfterRelease has no ctx; use context.Background so reset SQL is not
// cancelled by an already-cancelled request ctx. Hooks must remain
// cheap. Returning false destroys the connection instead of returning
// it to the pool.
func (a *Adapter) makeReleaseDispatcher() func(*pgx.Conn) bool {
	a.mu.RLock()
	hooks := append([]dialect.ReleaseHook(nil), a.releaseHooks...)
	a.mu.RUnlock()
	if len(hooks) == 0 {
		return func(*pgx.Conn) bool { return true }
	}
	return func(conn *pgx.Conn) bool {
		wrapped := &pgxDialectConn{c: conn}
		// Use a bounded background ctx — pgxpool's AfterRelease has no
		// ctx, and a hung release hook would block the pool slot
		// indefinitely. 5s is generous for the only currently expected
		// workload (RESET session vars) but long enough that legitimate
		// slow queries finish.
		hookCtx, cancel := context.WithTimeout(context.Background(), releaseHookTimeout)
		defer cancel()
		for _, h := range hooks {
			if err := h(hookCtx, wrapped); err != nil {
				util.Log(hookCtx).WithError(err).Warn("dialect/postgres: release hook failed; destroying conn")
				return false
			}
		}
		return true
	}
}

// applyPoolSizing copies pool tuning from ConnectionOptions onto the
// pgxpool.Config. Pulled out of OpenConnection to keep that function
// below the cognitive-complexity threshold.
func applyPoolSizing(cfg *pgxpool.Config, opts dialect.ConnectionOptions) {
	if opts.MaxOpen > 0 {
		maxConns := opts.MaxOpen
		if maxConns > math.MaxInt32 {
			maxConns = math.MaxInt32
		}
		cfg.MaxConns = int32(maxConns)
	}
	if opts.MaxLifetime > 0 {
		cfg.MaxConnLifetime = opts.MaxLifetime
		cfg.MaxConnIdleTime = opts.MaxLifetime / idleTimeToMaxLifeTimeDivisor
	}
}

// applyQueryExecMode makes PreferSimpleProtocol / PreparedStatements take
// effect at the pgx layer.
//
// gorm's postgres driver only honours Config.PreferSimpleProtocol when it
// parses the DSN itself; this adapter hands it an already-open *sql.DB, so
// the preference was silently dropped and pgx kept its default
// statement-cache mode. Behind a transaction-mode pooler (PgBouncer,
// Supavisor, Neon) that mode fails with "prepared statement ... does not
// exist / already exists" (SQLSTATE 26000 / 42P05) as soon as connections
// are reassigned. An explicit default_query_exec_mode in the DSN always wins.
func applyQueryExecMode(cfg *pgxpool.Config, dsn string, opts dialect.ConnectionOptions) {
	cfg.ConnConfig.DefaultQueryExecMode = QueryExecMode(dsn, opts)
}

// QueryExecMode reports the pgx query execution mode the adapter will use for
// the given DSN and connection options.
func QueryExecMode(dsn string, opts dialect.ConnectionOptions) pgx.QueryExecMode {
	if strings.Contains(dsn, "default_query_exec_mode") {
		cfg, err := pgx.ParseConfig(dsn)
		if err == nil {
			return cfg.DefaultQueryExecMode
		}
	}
	switch {
	case opts.PreferSimpleProtocol:
		return pgx.QueryExecModeSimpleProtocol
	case !opts.PreparedStatements:
		// Extended protocol without server-side prepared statements: safe
		// behind transaction pooling, keeps binary parameter encoding.
		return pgx.QueryExecModeExec
	default:
		return pgx.QueryExecModeCacheStatement
	}
}

// configureSQLDB applies *sql.DB pool sizing. MaxIdleConns is forced to 0
// so released conns go back to pgxpool. Note: database/sql may still hand a
// released conn directly to a waiter, so acquire hooks are not per-use.
func configureSQLDB(db *sql.DB, opts dialect.ConnectionOptions) {
	db.SetMaxIdleConns(0)
	if opts.MaxOpen > 0 {
		db.SetMaxOpenConns(opts.MaxOpen)
	}
	if opts.MaxLifetime > 0 {
		db.SetConnMaxLifetime(opts.MaxLifetime)
	}
}

// OpenConnection implements dialect.DialectAdapter.
//
// Pool sizing notes:
//   - Tenancy is applied per statement by the TransactionBinder (see
//     binding_driver.go); it does not depend on how database/sql reuses
//     connections. Generic acquire/release hooks still run on pgxpool
//     acquire/release only, so they must not carry per-request state.
//   - MaxIdleConns is forced to 0 so released conns return to pgxpool
//     (and its AfterRelease hooks) instead of idling in sql.DB.
//   - MaxOpenConns mirrors pgxpool.MaxConns so sql.DB never tries to
//     open more conns than the pool allows.
func (a *Adapter) OpenConnection(
	ctx context.Context,
	dsn string,
	opts dialect.ConnectionOptions,
) (gorm.Dialector, *sql.DB, func() error, error) {
	cleanDSN, err := a.NormalizeDSN(dsn)
	if err != nil {
		return nil, nil, nil, err
	}

	cfg, err := pgxpool.ParseConfig(cleanDSN)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create connection pool: %w", err)
	}

	applyPoolSizing(cfg, opts)
	applyQueryExecMode(cfg, cleanDSN, opts)
	cfg.ConnConfig.Tracer = otelpgx.NewTracer()

	// Wire PrepareConn / AfterRelease to dispatchers that close over a
	// per-pool snapshot of the hook chain. The snapshot is taken once
	// here (under RLock); the hot path runs without any lock or per-call
	// allocation. PrepareConn supersedes the deprecated BeforeAcquire
	// and propagates hook errors back to the acquirer.
	cfg.PrepareConn = a.makeAcquireDispatcher()
	cfg.AfterRelease = a.makeReleaseDispatcher()

	pgxPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("connect to database: %w", err)
	}
	if statErr := otelpgx.RecordStats(pgxPool); statErr != nil {
		pgxPool.Close()
		return nil, nil, nil, fmt.Errorf("unable to record database stats: %w", statErr)
	}

	a.mu.RLock()
	binder := a.binder
	a.mu.RUnlock()
	// Connections are wrapped even without a binder: the wrapper also types
	// []byte parameters in the untyped exec modes (see typedNamedArgs).
	connector := &bindingConnector{inner: stdlib.GetPoolConnector(pgxPool), binder: binder}
	sqlDB := sql.OpenDB(connector)
	configureSQLDB(sqlDB, opts)

	dialector := gormpostgres.New(gormpostgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: opts.PreferSimpleProtocol,
	})

	// closeFn fully tears down both layers. stdlib.GetPoolConnector
	// documents that closing the returned *sql.DB does NOT close the
	// underlying *pgxpool.Pool — the pool's goroutines and idle conns
	// stay alive (and any session-level state, e.g. advisory locks,
	// remains held). Close sqlDB first so no new acquires can be
	// issued via the connector, then close the pgxpool which is
	// synchronous and blocks until conns are released.
	closeFn := func() error {
		sqlDBErr := sqlDB.Close()
		pgxPool.Close()
		return sqlDBErr
	}

	return dialector, sqlDB, closeFn, nil
}

// AdvisoryLock implements dialect.DialectAdapter with a transaction-scoped
// Postgres advisory lock held for as long as the caller holds the lock.
//
// It opens a transaction on a pinned *sql.Conn and takes
// pg_try_advisory_xact_lock in it, retrying every migrationLockRetryInterval
// with a fresh transaction until the lock is granted or ctx ends. The
// transaction stays open until release ends it. An open transaction pins one
// server session even behind a transaction-mode pooler (PgBouncer, Supavisor),
// so lock and release always run on the same session, and Postgres drops the
// lock whenever that transaction ends: on release, on client disconnect or on
// backend exit. A session-level lock cannot offer that behind a transaction
// pooler: unlock may run on another server session and leave the lock held,
// and another client routed to the holding session would re-enter it.
//
// The migration itself runs on other pool connections, so the holding
// transaction is idle while it runs: idle_in_transaction_session_timeout
// (Postgres) and idle_transaction_timeout (PgBouncer) must be 0 or longer
// than the slowest migration, or the lock is lost while it runs.
//
// The lock transaction is bound by the tenancy TransactionBinder with ctx's
// values (the framework migration elevation), and lives on a context that
// keeps those values but not ctx's cancellation: its lifetime belongs to the
// release func, which runs as cleanup after the guarded work.
func (a *Adapter) AdvisoryLock(ctx context.Context, db *gorm.DB, id int64) (func(), error) {
	if db == nil {
		return nil, errors.New("dialect/postgres: nil db")
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("dialect/postgres: resolve sql.DB: %w", err)
	}

	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("dialect/postgres: pin connection: %w", err)
	}

	ticker := time.NewTicker(migrationLockRetryInterval)
	defer ticker.Stop()

	for {
		tx, acquired, lockErr := tryAdvisoryXactLock(ctx, conn, id)
		if lockErr != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("dialect/postgres: advisory lock %d: %w", id, lockErr)
		}
		if acquired {
			return func() { releaseAdvisoryLock(ctx, conn, tx, id) }, nil
		}
		select {
		case <-ctx.Done():
			_ = conn.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// tryAdvisoryXactLock begins a transaction on conn and tries to take the
// lock in it. On success the open transaction holds the lock; otherwise the
// transaction has been rolled back.
func tryAdvisoryXactLock(ctx context.Context, conn *sql.Conn, id int64) (*sql.Tx, bool, error) {
	// Not bound to ctx's cancellation: database/sql would roll the
	// transaction back, dropping the lock while the guarded work still runs.
	// READ COMMITTED explicitly, so a server default of REPEATABLE READ or
	// SERIALIZABLE does not hold one snapshot for the whole transaction.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, false, err
	}
	var acquired bool
	if err = tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", id).Scan(&acquired); err != nil {
		_ = tx.Rollback()
		return nil, false, err
	}
	if !acquired {
		if err = tx.Rollback(); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	// The extended protocol leaves the query's portal open until the next
	// statement, and an open portal keeps its snapshot, so the idle holder
	// would pin backend_xmin for the whole migration: CREATE INDEX
	// CONCURRENTLY anywhere in the database would wait for it, and VACUUM
	// could not advance. Closing the portals drops the snapshot; the lock
	// stays with the transaction.
	if _, err = tx.ExecContext(ctx, "CLOSE ALL"); err != nil {
		_ = tx.Rollback()
		return nil, false, err
	}
	return tx, true, nil
}

// releaseAdvisoryLock ends the lock transaction, which releases the lock, and
// returns the pinned conn to the pool. If the transaction cannot be ended
// cleanly it destroys the physical connection, so the server ends the
// transaction (and the lock) instead of the pool reusing it.
func releaseAdvisoryLock(lockCtx context.Context, conn *sql.Conn, tx *sql.Tx, id int64) {
	err := tx.Rollback()
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		_ = conn.Close()
		return
	}

	logCtx, cancel := context.WithTimeout(context.WithoutCancel(lockCtx), advisoryUnlockTimeout)
	defer cancel()
	util.Log(logCtx).WithField("advisory_lock_id", id).WithError(err).
		Error("dialect/postgres: ending advisory lock transaction failed; closing session to drop the lock")
	discardSession(logCtx, conn)
}

// discardSession closes the physical Postgres connection behind conn so
// session-level state (advisory locks) ends with it. pgxpool destroys a
// closed connection on release instead of reusing it, and ErrBadConn makes
// database/sql drop its handle.
func discardSession(ctx context.Context, conn *sql.Conn) {
	rawErr := conn.Raw(func(driverConn any) error {
		var pgxConn *pgx.Conn
		switch c := driverConn.(type) {
		case UnboundConn:
			pgxConn = c.UnboundPgxConn()
		case *stdlib.Conn:
			pgxConn = c.Conn()
		default:
			util.Log(ctx).WithField("driver_conn", fmt.Sprintf("%T", driverConn)).
				Error("dialect/postgres: unknown driver conn; advisory lock session may stay open until the pool closes")
		}
		if pgxConn != nil {
			if closeErr := pgxConn.Close(ctx); closeErr != nil {
				util.Log(ctx).WithError(closeErr).Warn("dialect/postgres: closing advisory lock session")
			}
		}
		return driver.ErrBadConn
	})
	if rawErr != nil && !errors.Is(rawErr, driver.ErrBadConn) {
		util.Log(ctx).WithError(rawErr).Warn("dialect/postgres: discarding advisory lock session")
	}
	_ = conn.Close()
}

var (
	_ dialect.DialectAdapter             = (*Adapter)(nil)
	_ dialect.TransactionBinderRegistrar = (*Adapter)(nil)
)
