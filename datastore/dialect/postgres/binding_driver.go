package postgres

import (
	"container/list"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/pitabwire/frame/v3/datastore/dialect"
)

// ErrBindingChangedInTransaction is returned when a statement inside a
// transaction resolves a different TransactionBinding (e.g. other tenancy
// claims) than the transaction was bound with. A transaction runs under one
// binding. Mixing tenants inside a transaction is rejected instead of
// silently running under the first binding.
var ErrBindingChangedInTransaction = errors.New(
	"dialect/postgres: statement resolves a different tenancy binding than its transaction")

// UnboundConn is implemented by the driver connections Frame hands to
// database/sql. Reach it through sql.Conn.Raw:
//
//	err := sqlConn.Raw(func(dc any) error {
//		pgxConn := dc.(postgres.UnboundConn).UnboundPgxConn()
//		_, err := pgxConn.CopyFrom(ctx, ...)
//		return err
//	})
//
// Statements issued on the returned *pgx.Conn are NOT tenancy-bound: no
// set_config is applied, so the fail-closed RLS policy shows them no rows.
// Use it only for operations that need the native protocol (COPY,
// LISTEN/NOTIFY) and scope them yourself, e.g. inside a database/sql
// transaction opened with the caller's claims (BeginTx binds it).
//
// Session-level state set on it (SET, set_config(..., false), LISTEN)
// persists on the pooled server connection and, behind PgBouncer, reaches
// other clients sharing that server. Prefer SET LOCAL inside a transaction
// and undo session-level changes before returning the connection.
//
// Statements here inherit whatever session state the connection carries
// (search_path, role, session-level app.* values). Leftover app.* tenancy
// values never grant rows: the policy also requires app.tenancy_tx to
// equal the current transaction's stamp, which only a binding sets.
type UnboundConn interface {
	UnboundPgxConn() *pgx.Conn
	UnboundStdlibConn() *stdlib.Conn
}

// databaseSQLResultFormats mirrors pgx stdlib: binary results only for the
// types stdlib converts from binary; text for everything else, so
// driver.Values are identical to plain stdlib.
//
//nolint:gochecknoglobals // immutable lookup table
var databaseSQLResultFormats = pgx.QueryResultFormatsByOID{
	pgtype.BoolOID:        1,
	pgtype.ByteaOID:       1,
	pgtype.CIDOID:         1,
	pgtype.DateOID:        1,
	pgtype.Float4OID:      1,
	pgtype.Float8OID:      1,
	pgtype.Int2OID:        1,
	pgtype.Int4OID:        1,
	pgtype.Int8OID:        1,
	pgtype.OIDOID:         1,
	pgtype.TimestampOID:   1,
	pgtype.TimestamptzOID: 1,
	pgtype.XIDOID:         1,
}

// bindingConnector wraps the pgx stdlib connector so every connection it
// hands to database/sql applies the TransactionBinding per statement.
type bindingConnector struct {
	inner  driver.Connector
	binder dialect.TransactionBinder
}

func (c *bindingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	sc, ok := conn.(*stdlib.Conn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("dialect/postgres: unexpected driver conn %T", conn)
	}
	caches := cachesFor(sc.Conn())
	return &bindingConn{
		Conn:         sc,
		binder:       c.binder,
		statements:   caches.statements,
		descriptions: caches.descriptions,
		params:       caches.params,
		execMode:     caches.execMode,
	}, nil
}

func (c *bindingConnector) Driver() driver.Driver { return c.inner.Driver() }

const defaultBoundCacheCapacity = 512

// connCaches are the statement caches of one underlying *pgx.Conn. They
// must outlive the bindingConn wrapper: database/sql closes the wrapper on
// every release (MaxIdleConns(0)) while the pgx connection, and the named
// statements prepared on its server session, live on in pgxpool.
type connCaches struct {
	statements   *sdCache
	descriptions *sdCache
	// params classifies argument types for the untyped exec modes.
	params *paramTypes
	// execMode is the connection's DefaultQueryExecMode. pgx.Conn.Config
	// returns a deep copy, too costly to call per statement.
	execMode pgx.QueryExecMode
}

//nolint:gochecknoglobals // registry keyed by the lifetime of pgx connections
var connCacheRegistry sync.Map // weak.Pointer[pgx.Conn] -> *connCaches

// cachesFor returns the caches of conn, creating them on first use. The
// entry is dropped when the pgx connection is garbage collected.
func cachesFor(conn *pgx.Conn) *connCaches {
	key := weak.Make(conn)
	if v, ok := connCacheRegistry.Load(key); ok {
		if cc, isCaches := v.(*connCaches); isCaches {
			return cc
		}
	}
	cfg := conn.Config()
	capacity := cfg.StatementCacheCapacity
	if capacity <= 0 {
		capacity = defaultBoundCacheCapacity
	}
	descCapacity := cfg.DescriptionCacheCapacity
	if descCapacity <= 0 {
		descCapacity = defaultBoundCacheCapacity
	}
	fresh := &connCaches{
		statements:   newSDCache(capacity),
		descriptions: newSDCache(descCapacity),
		params:       newParamTypes(conn.TypeMap()),
		execMode:     cfg.DefaultQueryExecMode,
	}
	v, loaded := connCacheRegistry.LoadOrStore(key, fresh)
	if !loaded {
		runtime.AddCleanup(conn, func(k weak.Pointer[pgx.Conn]) { connCacheRegistry.Delete(k) }, key)
	}
	cc, _ := v.(*connCaches)
	return cc
}

// stmtSeq numbers explicitly prepared statements process-wide, so a name
// is never reused on a server session even if a Deallocate failed.
//
//nolint:gochecknoglobals // process-wide counter
var stmtSeq atomic.Uint64

// bindingConn applies the binding statelessly. Every statement that runs
// with a non-zero binding is sent as {binding; statement} in ONE network
// round trip:
//
//   - a pgconn pipeline {set_config(..., true); statement} closed by a
//     single Sync, so both run in one implicit transaction outside an
//     explicit one, or inside the explicit one. Claim values are always
//     sent as bind parameters, never placed into SQL text. Simple-protocol
//     connections send bound statements exec-style (unnamed, untyped text
//     parameters, text results);
//   - an argument-less Exec holding several statements is split on
//     top-level semicolons and each statement is sent as its own
//     {binding; statement} pipeline inside one transaction (the caller's,
//     or BEGIN...COMMIT around them). Embedded transaction control is
//     refused (ErrTransactionControlInBoundExec).
//
// The binding is re-sent with every statement, including inside
// transactions, so ROLLBACK TO SAVEPOINT (which discards a set_config made
// inside the savepoint) can never leave a statement unbound. Transaction
// control, and every statement of a failed transaction, is sent without
// it (see sendUnbound). BeginTx sends {BEGIN; binding} as one pipeline
// (one round trip).
//
// Results are requested in exactly the formats pgx stdlib requests and
// converted with stdlib's own conversion code, so driver.Values are
// identical to plain stdlib. No tenancy state is ever left on the
// connection.
//
// Embedding *stdlib.Conn supplies Ping, ResetSession, CheckNamedValue and
// Close. Every method that executes SQL is overridden below.
type bindingConn struct {
	*stdlib.Conn

	binder dialect.TransactionBinder

	// Transaction tracking (only used to reject a different binding
	// inside a transaction). Touched only by the goroutine database/sql
	// handed the connection to.
	inTx      bool
	txBound   bool
	txBinding dialect.TransactionBinding

	// explicit holds statements prepared through PrepareContext (nil
	// until the first).
	explicit map[string]*pgconn.StatementDescription
	// statements caches named server-side statements (cache_statement).
	statements *sdCache
	// descriptions caches unnamed statement descriptions (cache_describe).
	descriptions *sdCache
	// params: see connCaches.
	params *paramTypes
	// execMode: see connCaches.
	execMode pgx.QueryExecMode

	// Reused query builders (a conn is used by one goroutine at a time).
	eqb, beqb pgx.ExtendedQueryBuilder
}

// UnboundPgxConn implements UnboundConn.
func (c *bindingConn) UnboundPgxConn() *pgx.Conn { return c.Conn.Conn() }

// UnboundStdlibConn implements UnboundConn.
func (c *bindingConn) UnboundStdlibConn() *stdlib.Conn { return c.Conn }

func (c *bindingConn) pgx() *pgx.Conn { return c.Conn.Conn() }

// syncTxState resets tracking when the server reports no open transaction
// (after COMMIT/ROLLBACK, including ones sent as raw SQL).
func (c *bindingConn) syncTxState() {
	if c.pgx().PgConn().TxStatus() == 'I' {
		c.inTx, c.txBound, c.txBinding = false, false, dialect.TransactionBinding{}
		return
	}
	c.inTx = true
}

// bindingFor resolves the binding for ctx and checks it against the open
// transaction's binding, if any.
func (c *bindingConn) bindingFor(ctx context.Context) (dialect.TransactionBinding, error) {
	b, err := c.resolve(ctx)
	if err != nil {
		return dialect.TransactionBinding{}, err
	}
	c.syncTxState()
	if c.inTx {
		if c.txBound {
			if !b.Equal(c.txBinding) {
				return dialect.TransactionBinding{}, ErrBindingChangedInTransaction
			}
		} else {
			c.txBound, c.txBinding = true, b
		}
	}
	return b, nil
}

// resolve runs the binder; a connection without one binds nothing.
func (c *bindingConn) resolve(ctx context.Context) (dialect.TransactionBinding, error) {
	if c.binder == nil {
		return dialect.TransactionBinding{}, nil
	}
	return c.binder(ctx)
}

// unboundKind says whether and how a statement is sent without the binding.
type unboundKind uint8

const (
	// sendBound: the statement is sent with the binding.
	sendBound unboundKind = iota
	// sendUnboundChecked: sent unbound, but the binding must still resolve
	// and match the transaction's.
	sendUnboundChecked
	// sendUnboundUnchecked: sent unbound without consulting the binder.
	sendUnboundUnchecked
)

// sendUnbound reports statements sent without the binding. Only a single
// statement is ever sent unbound (see singleStatement):
//
//   - any statement of a failed transaction. Postgres then accepts only
//     ROLLBACK, ROLLBACK TO SAVEPOINT and COMMIT (which rolls back), and
//     rejects anything else, the binding included, with 25P02. A binding
//     sent first would make the rollback itself fail. No statement can
//     read or write rows in that state, so none needs binding;
//   - argument-less transaction control (BEGIN, SAVEPOINT, RELEASE,
//     COMMIT, ROLLBACK [TO], PREPARE TRANSACTION, ...), which reads and
//     writes no rows.
//
// Text holding several statements keeps the bound path, which runs or
// refuses them one by one (execMultiStatement); otherwise the statements
// after a leading COMMIT or ROLLBACK TO would run unbound and unchecked.
//
// The binding is re-sent with every later statement, so ROLLBACK TO
// SAVEPOINT discarding a set_config made after the savepoint never leaves
// a statement unbound. Rollback forms never consult the binder, so a
// transaction can always be rolled back; other transaction control must
// still resolve a binding matching the transaction's.
func (c *bindingConn) sendUnbound(query string, nargs int) unboundKind {
	var kind unboundKind
	switch {
	case c.binder == nil:
		return sendBound // nothing is bound
	case c.pgx().PgConn().TxStatus() == 'E':
		kind = sendUnboundUnchecked
	case nargs > 0:
		return sendBound
	default:
		first, second := leadingKeywords(query)
		switch {
		case first == sqlRollback || first == "ABORT":
			kind = sendUnboundUnchecked
		case transactionControlKeywords(first, second):
			kind = sendUnboundChecked
		default:
			return sendBound
		}
	}
	if !c.singleStatement(query) {
		return sendBound
	}
	return kind
}

// singleStatement reports whether query holds at most one statement.
// Splitting is only sound with standard_conforming_strings=on; otherwise
// any ';' counts as several statements.
func (c *bindingConn) singleStatement(query string) bool {
	if strings.IndexByte(query, ';') < 0 {
		return true
	}
	if c.pgx().PgConn().ParameterStatus("standard_conforming_strings") != "on" {
		return false
	}
	return len(splitStatements(query)) <= 1
}

// typedArgs prepares the arguments of a statement that runs without a
// binding (no tenancy provider, or a zero binding) in an untyped exec mode.
// It returns them when the statement must be sent with parameter types
// (see resolveUntypedParams); it is then sent through runPipeline, which
// describes it in the connection's own description cache and sends it with
// SendQueryParams and the described OIDs. That re-parses the statement in
// the same round trip as Bind/Execute, so it stays correct behind
// transaction-mode poolers (pgx's describe_exec, a separate Prepare then an
// unnamed Bind, is not: the Bind can reach another client's statement).
// Otherwise it returns nil and leaves argsV with the resolved values, for
// pgx stdlib as before. Statements with explicit pgx options, explicit
// prepared statements and text holding several statements are untouched.
func (c *bindingConn) typedArgs(query string, argsV []driver.NamedValue) []any {
	if len(argsV) == 0 || !untypedMode(c.execMode) || isPgxOption(argsV[0].Value) {
		return nil
	}
	if _, explicitStmt := c.explicit[query]; explicitStmt || !c.singleStatement(query) {
		return nil
	}
	var stack [maxStackParams]any
	var args []any
	if len(argsV) <= maxStackParams {
		args = stack[:len(argsV)]
	} else {
		args = make([]any, len(argsV))
	}
	for i := range argsV {
		args[i] = argsV[i].Value
	}
	if resolveUntypedParams(c.params, args) {
		return append([]any(nil), args...)
	}
	for i := range argsV {
		argsV[i].Value = args[i]
	}
	return nil
}

// typedOptions sends a typed statement through the connection's own
// description cache (see typedArgs).
func typedOptions() stmtOptions { return stmtOptions{mode: pgx.QueryExecModeCacheDescribe} }

// checkUnbound runs the binding check an unbound statement still needs.
func (c *bindingConn) checkUnbound(ctx context.Context, kind unboundKind) error {
	if kind != sendUnboundChecked {
		return nil
	}
	_, err := c.bindingFor(ctx)
	return err
}

func namedArgs(argsV []driver.NamedValue) []any {
	args := make([]any, len(argsV))
	for i, v := range argsV {
		args[i] = v.Value
	}
	return args
}

func retryable(err error) error {
	if err != nil && pgconn.SafeToRetry(err) {
		return driver.ErrBadConn
	}
	return err
}

// stmtOptions are the leading pgx option arguments of a statement. pgx's
// Conn.Query and Conn.Exec treat them as options, not parameters, and gorm
// relies on that (e.g. its postgres migrator prepends
// pgx.QueryExecModeSimpleProtocol).
type stmtOptions struct {
	mode pgx.QueryExecMode
	// modeSet reports a mode passed by the caller, which is honoured as is.
	modeSet            bool
	resultFormats      pgx.QueryResultFormats
	resultFormatsByOID pgx.QueryResultFormatsByOID
}

// parseOptions consumes leading option arguments exactly as pgx does:
// QueryExecMode and QueryRewriter for Exec; additionally
// QueryResultFormats and QueryResultFormatsByOID for Query. A
// QueryRewriter (pgx.NamedArgs, pgx.StrictNamedArgs, ...) is applied.
func (c *bindingConn) parseOptions(
	ctx context.Context, query string, args []any, forQuery bool,
) (string, []any, stmtOptions, error) {
	opts := stmtOptions{mode: c.mode()}
	var rewriter pgx.QueryRewriter
loop:
	for len(args) > 0 {
		switch arg := args[0].(type) {
		case pgx.QueryExecMode:
			opts.mode, opts.modeSet = arg, true
		case pgx.QueryRewriter:
			rewriter = arg
		case pgx.QueryResultFormats:
			if !forQuery {
				break loop
			}
			opts.resultFormats = arg
		case pgx.QueryResultFormatsByOID:
			if !forQuery {
				break loop
			}
			opts.resultFormatsByOID = arg
		default:
			break loop
		}
		args = args[1:]
	}
	if rewriter != nil {
		var err error
		if query, args, err = rewriter.RewriteQuery(ctx, c.pgx(), query, args); err != nil {
			return "", nil, opts, fmt.Errorf("rewrite query failed: %w", err)
		}
	}
	return query, args, opts, nil
}

// bindingError marks a failure of the binding statement itself, as
// opposed to the caller's statement.
func bindingError(err error) error {
	return fmt.Errorf("apply transaction binding: %w", err)
}

// ExecContext implements driver.ExecerContext.
func (c *bindingConn) ExecContext(ctx context.Context, query string, argsV []driver.NamedValue) (driver.Result, error) {
	if kind := c.sendUnbound(query, len(argsV)); kind != sendBound {
		if err := c.checkUnbound(ctx, kind); err != nil {
			return nil, err
		}
		res, err := c.Conn.ExecContext(ctx, query, argsV)
		c.syncTxState()
		return res, err
	}
	b, err := c.bindingFor(ctx)
	if err != nil {
		return nil, err
	}
	if b.IsZero() {
		args := c.typedArgs(query, argsV)
		if args == nil {
			return c.Conn.ExecContext(ctx, query, argsV)
		}
		tag, execErr := c.execBound(ctx, b, query, args, typedOptions())
		if execErr != nil {
			return nil, retryable(execErr)
		}
		return driver.RowsAffected(tag.RowsAffected()), nil
	}

	query, args, opts, err := c.parseOptions(ctx, query, namedArgs(argsV), false)
	if err != nil {
		return nil, err
	}
	if err = refuseSessionData(b, c.statementSQL(query)); err != nil {
		return nil, err
	}
	if _, explicitStmt := c.explicit[query]; len(args) == 0 && !explicitStmt {
		// pgx runs argument-less Exec as a simple query, which may hold
		// several statements; the extended protocol takes one at a time.
		if res, handled, multiErr := c.execIfMultiStatement(ctx, b, query); handled {
			return res, multiErr
		}
	}

	var tag pgconn.CommandTag
	if isProcedureCall(query) {
		// A procedure or DO body may COMMIT. Inside an explicit transaction
		// that fails (2D000), so the rest of the body never runs unbound.
		err = c.inTransaction(ctx, b, func() error {
			var callErr error
			tag, callErr = c.execBound(ctx, b, query, args, opts)
			return callErr
		})
	} else {
		tag, err = c.execBound(ctx, b, query, args, opts)
	}
	if err != nil && b.Global && !c.inTx && cannotRunInTransaction(err) {
		// VACUUM, CREATE INDEX CONCURRENTLY, ... cannot share an implicit
		// transaction with the binding. A match-all context may send them
		// alone: with no binding the fail-closed policy shows no rows, and
		// such statements do not read rows anyway.
		return c.Conn.ExecContext(ctx, query, argsV)
	}
	if err != nil {
		return nil, retryable(err)
	}
	return driver.RowsAffected(tag.RowsAffected()), nil
}

// execIfMultiStatement runs query through execMultiStatement when it holds
// several statements, reporting handled=true. Splitting is only sound with
// standard_conforming_strings=on; otherwise any ';' is refused.
func (c *bindingConn) execIfMultiStatement(
	ctx context.Context, b dialect.TransactionBinding, query string,
) (driver.Result, bool, error) {
	if c.pgx().PgConn().ParameterStatus("standard_conforming_strings") != "on" {
		if strings.Contains(query, ";") {
			return nil, true, ErrStandardConformingStringsRequired
		}
		return nil, false, nil
	}
	stmts := splitStatements(query)
	if len(stmts) <= 1 {
		return nil, false, nil
	}
	tag, err := c.execMultiStatement(ctx, b, stmts)
	if err != nil {
		return nil, true, retryable(err)
	}
	return driver.RowsAffected(tag.RowsAffected()), true, nil
}

// execBound runs one statement as a {binding; statement} pipeline.
func (c *bindingConn) execBound(
	ctx context.Context, b dialect.TransactionBinding, query string, args []any, opts stmtOptions,
) (pgconn.CommandTag, error) {
	p, rr, err := c.runPipeline(ctx, b, query, args, false, opts)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	tag, execErr := rr.Close()
	if finishErr := finishPipeline(p); execErr == nil {
		execErr = finishErr
	}
	if execErr != nil {
		c.invalidate(query, execErr)
		return pgconn.CommandTag{}, execErr
	}
	return tag, nil
}

// ErrTransactionControlInBoundExec is returned for a multi-statement Exec
// under a tenancy binding that contains transaction control (BEGIN, COMMIT,
// ROLLBACK, SAVEPOINT, ...): statements after it would run outside the
// bound transaction.
var ErrTransactionControlInBoundExec = errors.New(
	"dialect/postgres: multi-statement Exec under a tenancy binding must not contain transaction control")

// cannotRunInTransaction reports SQLSTATE 25001 (active_sql_transaction):
// the statement refuses to run inside a transaction block or pipeline.
func cannotRunInTransaction(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "25001"
}

// execMultiStatement runs an argument-less multi-statement query under the
// binding, one statement at a time, each as a {binding; statement}
// pipeline, inside one transaction: the caller's open transaction, or one
// opened here and committed (rolled back on error), matching the atomicity
// of a multi-statement simple query. Transaction control inside the text is
// refused. Like pgx, the last statement's command tag is returned.
func (c *bindingConn) execMultiStatement(
	ctx context.Context, b dialect.TransactionBinding, stmts []string,
) (pgconn.CommandTag, error) {
	hasTxControl := false
	for _, stmt := range stmts {
		if isTransactionControl(stmt) {
			hasTxControl = true
		}
		if err := refuseSessionData(b, stmt); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	if hasTxControl {
		if !b.Global {
			return pgconn.CommandTag{}, ErrTransactionControlInBoundExec
		}
		// Match-all contexts (migrations) may control their own
		// transactions: there is no tenant to escape from.
		return c.execScript(ctx, b, stmts)
	}

	var tag pgconn.CommandTag
	err := c.inTransaction(ctx, b, func() error {
		var stmtErr error
		for _, stmt := range stmts {
			if tag, stmtErr = c.execBound(ctx, b, stmt, nil, stmtOptions{mode: c.mode()}); stmtErr != nil {
				return stmtErr
			}
		}
		return nil
	})
	return tag, err
}

// execScript runs a match-all multi-statement script that contains its
// own transaction control, statement by statement: transaction control is
// sent as is, every other statement with the global binding (inside the
// script's open transaction, or in its own implicit one). Statements that
// cannot run in a transaction block are retried alone, as for single
// statements.
func (c *bindingConn) execScript(
	ctx context.Context, b dialect.TransactionBinding, stmts []string,
) (pgconn.CommandTag, error) {
	pgxConn := c.pgx()
	var tag pgconn.CommandTag
	var err error
	for _, stmt := range stmts {
		if isTransactionControl(stmt) {
			tag, err = pgxConn.Exec(ctx, stmt)
		} else {
			tag, err = c.execBound(ctx, b, stmt, nil, stmtOptions{mode: c.mode()})
			if err != nil && pgxConn.PgConn().TxStatus() == 'I' && cannotRunInTransaction(err) {
				tag, err = pgxConn.Exec(ctx, stmt)
			}
		}
		if err != nil {
			break
		}
	}
	if err != nil && pgxConn.PgConn().TxStatus() != 'I' {
		endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTransactionTimeout)
		_, _ = pgxConn.Exec(endCtx, sqlRollback)
		cancel()
	}
	c.syncTxState()
	return tag, err
}

// inTransaction runs fn inside the caller's open transaction, or inside one
// opened here with the binding and committed afterwards (rolled back if fn
// fails).
func (c *bindingConn) inTransaction(ctx context.Context, b dialect.TransactionBinding, fn func() error) error {
	pgxConn := c.pgx()
	if pgxConn.PgConn().TxStatus() != 'I' {
		return fn()
	}
	if err := c.beginPipelined(ctx, "BEGIN", b); err != nil {
		return err
	}
	err := fn()
	end := sqlCommit
	if err != nil {
		end = sqlRollback
	}
	endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTransactionTimeout)
	if _, endErr := pgxConn.Exec(endCtx, end); err == nil {
		err = endErr
	}
	cancel()
	c.syncTxState()
	return err
}

// endOwnTx commits (or, after an error, rolls back) a transaction opened by
// the driver itself, and returns the first error.
func (c *bindingConn) endOwnTx(ctx context.Context, err error) error {
	end := sqlCommit
	if err != nil {
		end = sqlRollback
	}
	endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTransactionTimeout)
	defer cancel()
	if _, endErr := c.pgx().Exec(endCtx, end); err == nil {
		err = endErr
	}
	c.syncTxState()
	return err
}

// ErrStandardConformingStringsRequired is returned for a multi-statement
// Exec under a binding when the session has standard_conforming_strings
// off: statement splitting (like pgx's simple protocol) relies on it.
var ErrStandardConformingStringsRequired = errors.New(
	"dialect/postgres: multi-statement Exec under a tenancy binding requires standard_conforming_strings=on")

const (
	sqlCommit   = "COMMIT"
	sqlRollback = "ROLLBACK"
)

// endTransactionTimeout bounds the COMMIT/ROLLBACK sent after a
// multi-statement Exec, even when the caller's context is already done.
const endTransactionTimeout = 5 * time.Second

// QueryContext implements driver.QueryerContext.
func (c *bindingConn) QueryContext(ctx context.Context, query string, argsV []driver.NamedValue) (driver.Rows, error) {
	if kind := c.sendUnbound(query, len(argsV)); kind != sendBound {
		if err := c.checkUnbound(ctx, kind); err != nil {
			return nil, err
		}
		return c.Conn.QueryContext(ctx, query, argsV)
	}
	b, err := c.bindingFor(ctx)
	if err != nil {
		return nil, err
	}
	if b.IsZero() {
		args := c.typedArgs(query, argsV)
		if args == nil {
			return c.Conn.QueryContext(ctx, query, argsV)
		}
		return c.queryPipeline(ctx, b, query, args, typedOptions(), false)
	}

	query, args, opts, err := c.parseOptions(ctx, query, namedArgs(argsV), true)
	if err != nil {
		return nil, err
	}
	if err = refuseSessionData(b, c.statementSQL(query)); err != nil {
		return nil, err
	}
	// A CALL returning rows may COMMIT inside the procedure; run it in an
	// explicit transaction (committed when the rows are closed) so that fails.
	ownTx := isProcedureCall(query) && c.pgx().PgConn().TxStatus() == 'I'
	if ownTx {
		if err = c.beginPipelined(ctx, "BEGIN", b); err != nil {
			return nil, err
		}
	}
	return c.queryPipeline(ctx, b, query, args, opts, ownTx)
}

// queryPipeline runs query through runPipeline and returns its rows. With
// ownTx, the transaction opened for it is ended when the rows are closed.
func (c *bindingConn) queryPipeline(
	ctx context.Context, b dialect.TransactionBinding, query string, args []any, opts stmtOptions, ownTx bool,
) (driver.Rows, error) {
	p, rr, err := c.runPipeline(ctx, b, query, args, true, opts)
	if err != nil {
		if ownTx {
			err = c.endOwnTx(ctx, err)
		}
		return nil, retryable(err)
	}
	src := &resultRows{rr: rr}
	r := &boundRows{typeMap: c.pgx().TypeMap(), rows: src, onClose: func() error {
		finishErr := finishPipeline(p)
		c.invalidate(query, finishErr)
		if ownTx {
			finishErr = c.endOwnTx(ctx, finishErr)
		}
		return finishErr
	}}
	// Preload the first row so database/sql knows the columns (as stdlib).
	more := src.Next()
	if err = src.Err(); err != nil {
		_ = r.Close()
		c.invalidate(query, err)
		return nil, err
	}
	r.skipNext, r.skipNextMore = true, more
	return r, nil
}

func (c *bindingConn) mode() pgx.QueryExecMode { return c.execMode }

// runPipeline sends {binding; statement} in one extended-protocol pipeline
// with a single Sync and returns the statement's result reader. The caller
// must read it and then call finishPipeline.
func (c *bindingConn) runPipeline(
	ctx context.Context, b dialect.TransactionBinding, query string, args []any, rows bool, opts stmtOptions,
) (*pgconn.Pipeline, *pgconn.ResultReader, error) {
	var sd *pgconn.StatementDescription
	var named bool
	var err error
	_, explicitStmt := c.explicit[query]
	if rows || len(args) > 0 || explicitStmt {
		mode := opts.mode
		if !explicitStmt && !opts.modeSet && untypedMode(mode) && resolveUntypedParams(c.params, args) {
			// A []byte or composite parameter can only be encoded by its
			// type: describe once per connection, unnamed.
			mode = pgx.QueryExecModeCacheDescribe
		}
		if sd, named, err = c.describe(ctx, query, mode); err != nil {
			return nil, nil, err
		}
	}
	// An argument-less Exec is sent unnamed without a describe (like pgx,
	// which sends it as a simple query): it needs no parameter types or
	// result formats, and it may turn out to hold several statements.

	typeMap := c.pgx().TypeMap()
	eqb := &c.eqb
	if err = eqb.Build(typeMap, sd, args); err != nil {
		return nil, nil, err
	}
	resultFormats := eqb.ResultFormats
	if rows && sd != nil {
		resultFormats = chooseResultFormats(sd, opts)
	}

	var sendBinding func(*pgconn.Pipeline)
	if !b.IsZero() {
		if sendBinding, err = c.prepareBinding(ctx, b); err != nil {
			return nil, nil, err
		}
	}
	p := c.pgx().PgConn().StartPipeline(ctx)
	if sendBinding != nil {
		sendBinding(p)
	}
	switch {
	case named:
		p.SendQueryStatement(sd, eqb.ParamValues, eqb.ParamFormats, resultFormats)
	case sd != nil:
		p.SendQueryParams(query, eqb.ParamValues, sd.ParamOIDs, eqb.ParamFormats, resultFormats)
	default:
		p.SendQueryParams(query, eqb.ParamValues, nil, eqb.ParamFormats, resultFormats)
	}
	if err = p.Sync(); err != nil {
		_ = p.Close()
		return nil, nil, err
	}

	rr, err := statementResult(p, sendBinding != nil)
	if err != nil {
		return nil, nil, err
	}
	return p, rr, nil
}

// statementResult reads the binding's result (when bound) and returns the
// statement's result reader. On error the pipeline is finished.
func statementResult(p *pgconn.Pipeline, bound bool) (*pgconn.ResultReader, error) {
	if bound {
		if err := readResult(p); err != nil {
			_ = finishPipeline(p)
			return nil, bindingError(err)
		}
	}
	res, err := p.GetResults()
	if err != nil {
		_ = finishPipeline(p)
		return nil, err
	}
	rr, ok := res.(*pgconn.ResultReader)
	if !ok {
		_ = finishPipeline(p)
		return nil, fmt.Errorf("dialect/postgres: unexpected pipeline result %T", res)
	}
	return rr, nil
}

// prepareBinding prepares the binding statement for a pipeline. In the caching modes it is
// described once per connection (a named server statement in
// cache_statement mode). In the others it is sent unnamed with untyped text
// parameters, so it never costs an extra describe round trip.
//
// It runs any describe round trip immediately, so it must be called before
// the pipeline is started; the returned function queues the statement.
func (c *bindingConn) prepareBinding(
	ctx context.Context, b dialect.TransactionBinding,
) (func(p *pgconn.Pipeline), error) {
	var bsd *pgconn.StatementDescription
	var named bool
	var err error
	if m := c.mode(); m == pgx.QueryExecModeCacheStatement || m == pgx.QueryExecModeCacheDescribe {
		if bsd, named, err = c.describe(ctx, b.SQL, c.mode()); err != nil {
			return nil, bindingError(err)
		}
	}
	beqb := &c.beqb
	if err = beqb.Build(c.pgx().TypeMap(), bsd, b.Args); err != nil {
		return nil, bindingError(err)
	}
	return func(p *pgconn.Pipeline) {
		switch {
		case named:
			p.SendQueryStatement(bsd, beqb.ParamValues, beqb.ParamFormats, beqb.ResultFormats)
		case bsd != nil:
			p.SendQueryParams(b.SQL, beqb.ParamValues, bsd.ParamOIDs, beqb.ParamFormats, beqb.ResultFormats)
		default:
			p.SendQueryParams(b.SQL, beqb.ParamValues, nil, beqb.ParamFormats, beqb.ResultFormats)
		}
	}, nil
}

// chooseResultFormats mirrors pgx Conn.Query: explicit QueryResultFormats
// win, then QueryResultFormatsByOID, which defaults to stdlib's formats.
func chooseResultFormats(sd *pgconn.StatementDescription, opts stmtOptions) []int16 {
	if opts.resultFormats != nil {
		return opts.resultFormats
	}
	byOID := opts.resultFormatsByOID
	if byOID == nil {
		byOID = databaseSQLResultFormats
	}
	formats := make([]int16, len(sd.Fields))
	for i := range sd.Fields {
		formats[i] = byOID[sd.Fields[i].DataTypeOID]
	}
	return formats
}

// readResult reads and closes the next ResultReader of p.
func readResult(p *pgconn.Pipeline) error {
	res, err := p.GetResults()
	if err != nil {
		return err
	}
	rr, ok := res.(*pgconn.ResultReader)
	if !ok {
		return fmt.Errorf("dialect/postgres: unexpected pipeline result %T", res)
	}
	_, err = rr.Close()
	return err
}

// finishPipeline drains p up to its Sync and closes it.
func finishPipeline(p *pgconn.Pipeline) error {
	var firstErr error
	for {
		res, err := p.GetResults()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if res == nil {
			break
		}
		if rr, ok := res.(*pgconn.ResultReader); ok {
			if _, cerr := rr.Close(); cerr != nil && firstErr == nil {
				firstErr = cerr
			}
			continue
		}
		if _, ok := res.(*pgconn.PipelineSync); ok {
			break
		}
	}
	if err := p.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// describe returns the statement description to use for query, mirroring
// pgx's per-mode behaviour. named reports a server-side named statement.
func (c *bindingConn) describe(
	ctx context.Context, query string, mode pgx.QueryExecMode,
) (*pgconn.StatementDescription, bool, error) {
	if sd, ok := c.explicit[query]; ok {
		return sd, true, nil
	}
	switch mode {
	case pgx.QueryExecModeCacheStatement:
		if sd := c.statements.get(query); sd != nil {
			return sd, true, nil
		}
		sd, err := c.pgx().Prepare(ctx, boundStatementName(query), query)
		if err != nil {
			return nil, false, err
		}
		if evicted := c.statements.put(query, sd); evicted != nil {
			_ = c.pgx().Deallocate(ctx, evicted.Name)
		}
		return sd, true, nil
	case pgx.QueryExecModeCacheDescribe:
		if sd := c.descriptions.get(query); sd != nil {
			return sd, false, nil
		}
		sd, err := c.pgx().PgConn().Prepare(ctx, "", query, nil)
		if err != nil {
			return nil, false, err
		}
		c.descriptions.put(query, sd)
		return sd, false, nil
	case pgx.QueryExecModeDescribeExec:
		sd, err := c.pgx().PgConn().Prepare(ctx, "", query, nil)
		return sd, false, err
	case pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol:
		// Simple-protocol connections send bound statements like exec mode:
		// unnamed, untyped text parameters and text results, which is what
		// the simple protocol produces, and never as SQL literals.
		return nil, false, nil
	default:
		return nil, false, nil
	}
}

// invalidate drops cached descriptions after an error, as pgx does, so a
// schema change ("cached plan must not change result type") recovers.
func (c *bindingConn) invalidate(query string, err error) {
	if err == nil {
		return
	}
	if sd := c.statements.remove(query); sd != nil {
		_ = c.pgx().Deallocate(context.Background(), sd.Name)
	}
	c.descriptions.remove(query)
}

func boundStatementName(query string) string {
	sum := sha256.Sum256([]byte(query))
	return "frame_bound_" + hex.EncodeToString(sum[:12])
}

// BeginTx implements driver.ConnBeginTx.
func (c *bindingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}
	beginSQL, err := beginStatement(opts)
	if err != nil {
		return nil, err
	}
	if err = c.begin(ctx, beginSQL, b); err != nil {
		return nil, err
	}
	c.inTx, c.txBound, c.txBinding = true, true, b
	return &bindingTx{conn: c, ctx: ctx}, nil
}

// begin sends BEGIN, with the binding appended as one simple query when
// there is one.
func (c *bindingConn) begin(ctx context.Context, beginSQL string, b dialect.TransactionBinding) error {
	pgxConn := c.pgx()
	if b.IsZero() {
		_, err := pgxConn.Exec(ctx, beginSQL)
		return retryable(err)
	}
	return c.beginPipelined(ctx, beginSQL, b)
}

// beginPipelined sends {BEGIN; binding} as one extended-protocol pipeline,
// so the binding can be a prepared statement.
func (c *bindingConn) beginPipelined(ctx context.Context, beginSQL string, b dialect.TransactionBinding) error {
	pgxConn := c.pgx()
	sendBinding, err := c.prepareBinding(ctx, b)
	if err != nil {
		return err
	}
	p := pgxConn.PgConn().StartPipeline(ctx)
	p.SendQueryParams(beginSQL, nil, nil, nil, nil)
	sendBinding(p)
	err = p.Sync()
	if err == nil {
		err = readResult(p)
		if err == nil {
			if bindErr := readResult(p); bindErr != nil {
				err = bindingError(bindErr)
			}
		}
	}
	if finishErr := finishPipeline(p); err == nil {
		err = finishErr
	}
	if err != nil {
		if pgxConn.PgConn().TxStatus() != 'I' {
			_, _ = pgxConn.Exec(context.WithoutCancel(ctx), sqlRollback)
		}
		return retryable(fmt.Errorf("begin bound transaction: %w", err))
	}
	return nil
}

// Begin implements driver.Conn.
func (c *bindingConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// beginStatement renders BEGIN with database/sql transaction options.
func beginStatement(opts driver.TxOptions) (string, error) {
	var sb strings.Builder
	sb.WriteString("BEGIN")
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault:
	case sql.LevelReadUncommitted:
		sb.WriteString(" ISOLATION LEVEL READ UNCOMMITTED")
	case sql.LevelReadCommitted:
		sb.WriteString(" ISOLATION LEVEL READ COMMITTED")
	case sql.LevelRepeatableRead, sql.LevelSnapshot:
		sb.WriteString(" ISOLATION LEVEL REPEATABLE READ")
	case sql.LevelSerializable:
		sb.WriteString(" ISOLATION LEVEL SERIALIZABLE")
	case sql.LevelWriteCommitted, sql.LevelLinearizable:
		return "", fmt.Errorf("dialect/postgres: unsupported isolation: %v", opts.Isolation)
	default:
		return "", fmt.Errorf("dialect/postgres: unsupported isolation: %v", opts.Isolation)
	}
	if opts.ReadOnly {
		sb.WriteString(" READ ONLY")
	}
	return sb.String(), nil
}

type bindingTx struct {
	conn *bindingConn
	ctx  context.Context //nolint:containedctx // database/sql's Tx API has no ctx on Commit/Rollback
}

func (t *bindingTx) end(stmt string) error {
	tag, err := t.conn.pgx().Exec(context.WithoutCancel(t.ctx), stmt)
	t.conn.syncTxState()
	if err != nil {
		return err
	}
	if stmt == sqlCommit && tag.String() == sqlRollback {
		return pgx.ErrTxCommitRollback
	}
	return nil
}

func (t *bindingTx) Commit() error   { return t.end(sqlCommit) }
func (t *bindingTx) Rollback() error { return t.end(sqlRollback) }

// PrepareContext implements driver.ConnPrepareContext. The statement is
// prepared on the connection; executions go through the binding-aware
// Exec/Query paths. pgx resolves the statement name as SQL.
func (c *bindingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	name := fmt.Sprintf("frame_stmt_%d", stmtSeq.Add(1))
	sd, err := c.pgx().Prepare(ctx, name, query)
	if err != nil {
		return nil, retryable(err)
	}
	if c.explicit == nil {
		c.explicit = map[string]*pgconn.StatementDescription{}
	}
	c.explicit[name] = sd
	return &bindingStmt{conn: c, name: name, numInput: len(sd.ParamOIDs)}, nil
}

// Prepare implements driver.Conn.
func (c *bindingConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

type bindingStmt struct {
	conn     *bindingConn
	name     string
	numInput int
}

func (s *bindingStmt) Close() error {
	delete(s.conn.explicit, s.name)
	return s.conn.pgx().Deallocate(context.Background(), s.name)
}

func (s *bindingStmt) NumInput() int { return s.numInput }

func (s *bindingStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *bindingStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *bindingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.conn.ExecContext(ctx, s.name, args)
}

func (s *bindingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.conn.QueryContext(ctx, s.name, args)
}

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

// resultRows adapts a *pgconn.ResultReader to rowSource.
type resultRows struct {
	rr     *pgconn.ResultReader
	err    error
	closed bool
}

func (r *resultRows) FieldDescriptions() []pgconn.FieldDescription { return r.rr.FieldDescriptions() }

func (r *resultRows) Next() bool {
	if r.closed {
		return false
	}
	if r.rr.NextRow() {
		return true
	}
	r.Close()
	return false
}

func (r *resultRows) RawValues() [][]byte { return r.rr.Values() }

func (r *resultRows) Err() error { return r.err }

func (r *resultRows) Close() {
	if r.closed {
		return
	}
	r.closed = true
	_, r.err = r.rr.Close()
}

// sdCache is a small LRU of statement descriptions keyed by SQL.
type sdCache struct {
	capacity int
	order    *list.List
	items    map[string]*list.Element
}

type sdEntry struct {
	sql string
	sd  *pgconn.StatementDescription
}

func newSDCache(capacity int) *sdCache {
	return &sdCache{capacity: capacity, order: list.New(), items: map[string]*list.Element{}}
}

func (c *sdCache) get(sql string) *pgconn.StatementDescription {
	if el, ok := c.items[sql]; ok {
		c.order.MoveToFront(el)
		return entryOf(el).sd
	}
	return nil
}

func entryOf(el *list.Element) *sdEntry {
	e, _ := el.Value.(*sdEntry)
	return e
}

// put stores sd and returns an evicted description, if any.
func (c *sdCache) put(sql string, sd *pgconn.StatementDescription) *pgconn.StatementDescription {
	if el, ok := c.items[sql]; ok {
		entryOf(el).sd = sd
		c.order.MoveToFront(el)
		return nil
	}
	c.items[sql] = c.order.PushFront(&sdEntry{sql: sql, sd: sd})
	if c.order.Len() <= c.capacity {
		return nil
	}
	oldest := c.order.Back()
	c.order.Remove(oldest)
	entry := entryOf(oldest)
	delete(c.items, entry.sql)
	return entry.sd
}

func (c *sdCache) remove(sql string) *pgconn.StatementDescription {
	el, ok := c.items[sql]
	if !ok {
		return nil
	}
	c.order.Remove(el)
	delete(c.items, sql)
	return entryOf(el).sd
}

var (
	_ driver.Connector          = (*bindingConnector)(nil)
	_ driver.ExecerContext      = (*bindingConn)(nil)
	_ driver.QueryerContext     = (*bindingConn)(nil)
	_ driver.ConnBeginTx        = (*bindingConn)(nil)
	_ driver.ConnPrepareContext = (*bindingConn)(nil)
	_ driver.SessionResetter    = (*bindingConn)(nil)
	_ driver.NamedValueChecker  = (*bindingConn)(nil)
	_ driver.Pinger             = (*bindingConn)(nil)
	_ driver.StmtExecContext    = (*bindingStmt)(nil)
	_ driver.StmtQueryContext   = (*bindingStmt)(nil)
	_ UnboundConn               = (*bindingConn)(nil)
)

// refuseSessionData returns ErrSessionPersistentDataInBoundExec for a
// statement that would leave row data on the server session (see
// persistsSessionData) under a scoped binding. Match-all contexts
// (migrations, AllowGlobal) are trusted and may create session objects.
// Multi-statement text is checked per statement by execMultiStatement.
func refuseSessionData(b dialect.TransactionBinding, stmt string) error {
	if b.Global || !persistsSessionData(stmt) {
		return nil
	}
	return ErrSessionPersistentDataInBoundExec
}

// statementSQL returns the SQL of query, resolving the name of an explicit
// prepared statement to the text it was prepared from.
func (c *bindingConn) statementSQL(query string) string {
	if sd, ok := c.explicit[query]; ok {
		return sd.SQL
	}
	return query
}

// ErrSessionPersistentDataInBoundExec is returned for statements under a
// scoped (claims) binding that would leave row data on the server session
// past the transaction: WITH HOLD cursors and temporary tables that keep
// their rows (anything but ON COMMIT DROP / DELETE ROWS). Behind a pooler
// another client, under other claims, could read them on the same backend.
var ErrSessionPersistentDataInBoundExec = errors.New(
	"dialect/postgres: WITH HOLD cursors and row-keeping temporary tables are not allowed under a tenancy binding")
