# Datastore (GORM + Connection Pools)

Frame's datastore layer provides pooled database connections and migration management on top of GORM.

## Overview

- `datastore.Manager` manages named pools.
- `datastore/pool` provides GORM-backed connections and tuning.
- `datastore/migration` supports migration patches.
- `tenancy/` package provides pluggable RLS enforcement via providers.

## Quick Start

```go
_, svc := frame.NewService(
    frame.WithDatastore(),
)

// default pool
if db := svc.DatastoreManager().DB(ctx, false); db != nil {
    _ = db.Exec("select 1").Error
}
```

## Configure via Environment

Set `DATABASE_URL` (and optional `REPLICA_DATABASE_URL`) in config. Frame auto-wires pools.

```bash
export DATABASE_URL=postgres://user:pass@host:5432/dbname?sslmode=disable
```

## Multiple Pools

```go
_, svc := frame.NewService(
    frame.WithDatastoreConnectionWithName("primary", dsn, false),
    frame.WithDatastoreConnectionWithName("replica", dsnReplica, true),
)

primary := svc.DatastoreManager().DBWithPool(ctx, "primary", false)
```

## Migrations

When `DO_MIGRATION=true`, Frame creates a migration pool and runs migrations.

```go
err := svc.DatastoreManager().Migrate(ctx, pool, "./migrations", &MyModel{})
```

## Tuning

Use config or pool options. `frame.WithDatastore` builds its pools from the
service configuration (`DATABASE_MAX_OPEN_CONNECTIONS`,
`DATABASE_MAX_CONNECTION_LIFE_TIME_IN_SECONDS`, `SKIP_DEFAULT_TRANSACTION`,
`DATABASE_LOG_QUERIES` / `DATABASE_SLOW_QUERY_THRESHOLD`; see
[configuration](configuration.md#datastore)). Pool options passed to
`WithDatastore` override the configuration; connections are additive.
`DATABASE_MAX_IDLE_CONNECTIONS` is ignored. Up to v3.0.4
`SKIP_DEFAULT_TRANSACTION` was never applied, and configured connection
limits, lifetimes and tracing overrode explicit pool options.

- Max open connections
- Max idle connections
- Max connection lifetime
- Prepared statements
- Query protocol (`PREFER_SIMPLE_PROTOCOL`)

### Query protocol

`PREFER_SIMPLE_PROTOCOL` (default `true`) selects the pgx exec mode of the
pools `frame.WithDatastore` builds from the service configuration
(`config.ConfigurationDatabase.PreferSimpleProtocol`):

| `PREFER_SIMPLE_PROTOCOL` | Application pool | Migration pool |
|---|---|---|
| `true` (default) | `simple_protocol` | `simple_protocol` |
| `false` | `cache_statement` (pgx statement cache, Frame v2's typed prepared mode) | `exec` |

An explicit `pool.WithPreferSimpleProtocol(...)` passed to `WithDatastore`
overrides the configuration, and a `default_query_exec_mode` in the DSN
overrides both. Up to v3.0.4 the setting was read but never applied, so
every config-built pool used the simple protocol.

`cache_statement` uses protocol-level prepared statements. Behind PgBouncer
transaction mode they need PgBouncer 1.21+ with `max_prepared_statements >
0` (see [Connection poolers](#connection-poolers-pgbouncer)); otherwise keep
the default. A `config.ConfigurationDefault` built as a struct literal
rather than with `config.FromEnv` has `DatabasePreferSimpleProtocol` false
and therefore selects `cache_statement`.

## Tenancy

Tenancy enforcement lives in the top-level `tenancy/` package. The
default Postgres provider installs Row-Level Security policies on every
model that satisfies `tenancy.Tenanted` (which `data.BaseModel` does
out of the box), and binds per-request tenancy state
**transaction-locally on every operation** (see *Binding model* below).
Application code never references `tenant_id` or `partition_id` directly.

### When enforcement applies

| Context | FailOpen (default) | Hybrid / FailClosed (Secure Profile) |
|---------|--------------------|--------------------------------------|
| No / empty claims | Match-all, no error | **Error** `ErrClaimsRequired` |
| Bare `WithSkipEnforcement` | Match-all | **Error** `ErrSkipNotPermitted` |
| Claims with `TenantID` | RLS filters | RLS filters |
| Partition-only (no TenantID) | Unsafe bind | **Error** `ErrTenantIDRequired` |
| `WithSystemPrincipal` + TenantID | Bind principal scope | Bind principal scope |
| Framework `Migrate` | Match-all (elevated) | Match-all via **unforgeable** marker |
| App `Reason:"migration"` alone | N/A | **Denied** without allowlist/marker |

**Secure Profile** (recommended production):

```go
frame.WithSecureProfile(), // Hybrid + TrustTenancyOnly + no internal Skip + …
// or piece-wise:
frame.WithTenancySecurityMode(tenancy.ModeHybrid),
frame.WithLegacyInternalSkip(false),
```

Env: `FRAME_TENANCY_SECURITY_MODE=hybrid|fail_closed|fail_open`.

Stock default remains **fail-open** for compatibility. See
[Transparent Multi-Tenant Isolation](superpowers/specs/2026-07-25-transparent-multi-tenant-isolation.md).

Partition IDs must not contain `,` (CSV encoding in the tenancy GUC).
Call `claims.Validate()` (or let the provider do it on acquire) to catch
this early. `Claims.Normalize()` / `WithClaims` / `ClaimsFromAuth` trim
whitespace and dedupe partition IDs.

Policies use both `USING` and `WITH CHECK` (reads and writes).

### Access ID (write attribution only)

`access_id` is the **membership grant** used for the current session (which
Access record the user entered through). Frame uses it for **write
attribution**, not for read isolation or Keto:

| Concern | Field / plane |
|---------|----------------|
| Cross-tenant / branch isolation | `tenant_id` + `partition_id` (RLS) + Plane 1 ReBAC |
| Capabilities in that partition | Plane 2 (`FunctionChecker`) |
| Per-resource ACLs | Plane 3 |
| Who created the row | `created_by` (`profile_id`) |
| Which membership stamped the row | `access_id` |

**Behaviour:**

- On create, `BaseModel.GenID` / `BeforeCreate` copies `access_id` from JWT
  claims when the column is empty.
- `BaseRepository` treats `access_id` as **immutable** (with `tenant_id` /
  `partition_id`) so updates cannot retarget attribution.
- Empty `access_id` is allowed (service accounts, system jobs).
- **Do not** add Keto tuples or RLS clauses keyed only by `access_id` unless
  product requirements change; partition membership remains the data plane.

Interactive user tokens should carry `access_id` from login/consent when a
grant exists; do not invent Keto paths of the form `tenant/partition/access`.

### Binding model (stateless, transaction-scoped)

Every datastore statement is sent together with a binding of the caller's
tenancy, in the same transaction:

```sql
-- scoped contexts (claims, scoped SystemPrincipal)
SELECT set_config('app.tenant_id', $1, true), set_config('app.partition_id', $2, true),
       set_config('app.tenancy_global', '', true),
       set_config('app.tenancy_tx', (extract(epoch from transaction_timestamp()))::text, true)
-- match-all contexts (FailOpen without claims or with Skip, authorized AllowGlobal, migrations)
SELECT set_config('app.tenant_id', '', true), set_config('app.partition_id', '', true),
       set_config('app.tenancy_global', '1', true),
       set_config('app.tenancy_tx', (extract(epoch from transaction_timestamp()))::text, true)
```

The `true` makes the settings **transaction-local**: Postgres discards them
at COMMIT/ROLLBACK. No tenancy state is ever left on a connection.

**The RLS policy is fail-closed.** A row is visible only when
`app.tenancy_tx` equals the current transaction's stamp **and** either
`app.tenancy_global = '1'` or the row matches `app.tenant_id` (and
`app.partition_id` when it is set). The stamp ties the markers to the
transaction that set them. Settings left over from anywhere else never
match:
- session-level values (`SET`, `set_config(..., false)`, older Frame
  versions), in any later message. One simple-protocol message is one
  transaction, so a session-level stamp set in a message matches only
  within that same message;
- values that survive into a later transaction, for example after a
  `COMMIT` inside a procedure body.

A statement that escapes the binder, such as one on the unbound
connection, therefore sees **no rows**; it is never match-all. There is no
legacy "unbound means match-all" mode.

The policy is written inline on each table. Every setting, and the stamp
check `app_tenancy_bound()`, is read in a scalar subquery, which Postgres
evaluates **once per query** (an `InitPlan`, re-evaluated on each execution
of a cached plan). Only the tenant and partition column comparisons run
per row, so the policy costs scans no more than a plain `WHERE`.
`TestPolicyEvaluatesBindingOncePerQuery` checks the plan shape. Install
is idempotent and lock-minimal, because every deploy runs it while traffic
is live. It reads `pg_class` (`relrowsecurity`, `relforcerowsecurity`),
`pg_policy` and `pg_proc` first and changes only what differs: on an
installed database a re-run issues no DDL and takes no lock that conflicts
with readers or writers. A policy that differs, including one from an
earlier Frame version, is changed with `ALTER POLICY`, or created under a
staging name before the old one is dropped, in one transaction, so no
session ever sees the table without the policy. That change takes ACCESS
EXCLUSIVE on that table only, as any policy DDL does.

Install compares policies by creating the wanted one on a temporary copy of
the table's columns and reading it back. The migration role therefore needs
the `TEMP` privilege on the database (granted to `PUBLIC` by default). Without
it Install logs a warning and replaces every policy on every run: still
correct, but it takes ACCESS EXCLUSIVE on each table each deploy.

A query on a partition directly is not filtered by its parent's policy, so
Install gives every relation that inherits from an enrolled table (its
partitions at any depth, and plain inheritance children) the same RLS flags
and policy. It re-checks them on every migrate, so a partition created since
the last migrate is covered by the next one; until then it is not isolated.
The whole tree is read in one query and the wanted policy is rendered once
per enrolled table, so a re-run costs about the same however many partitions
there are. A partition that cannot carry row-level security (a foreign
table) is not isolated when queried directly, so Install refuses it with
`ErrUnsecurablePartition` and the migration fails. To accept one, construct
the provider with `tenpg.New(tenpg.WithAllowUnsecurablePartitions(true))`;
Install then logs it at Error and continues.

Postgres ORs PERMISSIVE policies, so any other permissive policy on an
enrolled table or one of its partitions widens what Frame's policy admits
and can void isolation. Install refuses them with
`ErrPermissivePolicyConflict` and the migration fails. RESTRICTIVE policies
only narrow access and are allowed. To keep a reviewed permissive policy,
construct the provider with
`tenpg.New(tenpg.WithAllowOtherPermissivePolicies(true))`; Install then
logs each one at Error and continues.

`app_tenancy_matches(tenant, partition)` is still installed for custom
policies that call it. It applies the same rules, stamp included, but runs
once per row.

The Postgres dialect applies it at the `database/sql` driver level, so
gorm (`Find`, `First`, `Count`, `Create`, `Update`, `Delete`), `Raw`/`Exec`,
`sql.DB`/`sql.Conn` calls and prepared statements cannot bypass it:

| Operation | What is sent | Round trips |
|---|---|---|
| Any statement | pipeline `{binding; statement}` closed by one Sync. Outside a transaction both run in **one implicit transaction**; inside one they run in it | 1, same as the bare statement |
| `BeginTx` (`db.Transaction`, gorm default write transactions) | pipeline `{BEGIN; binding}` | 1, same as `BEGIN` |
| Argument-less `Exec` holding several statements | split on top-level `;` (quotes, dollar quotes and comments respected); each statement is sent as `{binding; statement}` inside one transaction: the caller's, or `BEGIN`…`COMMIT` around them, rolled back on error | 1 per statement (+2 when not already in a transaction) |

Claim values are **always bind parameters**. They are never placed into SQL
text, so hostile values (quotes, backslashes, `$1`, `E''`, `;`) cannot
change a statement (`TestHostileClaimValuesNeverAlterSQL`). Connections in
simple-protocol mode send bound statements exec-style: unnamed statements
with untyped text parameters and text results. Results match the simple
protocol, and this is safe behind PgBouncer transaction mode. One
divergence: the simple protocol substitutes arguments as literals that
Postgres types from context, whereas untyped parameters are typed by the
server's parameter inference. That is the same for ordinary columns and
casts, but an argument whose type cannot be inferred (e.g. `SELECT $1`
with no cast) arrives as `text`.

**`[]byte` parameters are typed.** Without a parameter type pgx encodes a
`[]byte` as `bytea` (`\x...`), which `json`/`jsonb` reject with `22P02`.
In the `exec` and `simple_protocol` modes a statement whose arguments
include a `[]byte` (directly, as a named `[]byte` type, or returned by a
`driver.Valuer`, e.g. a custom JSON type returning `json.Marshal` output)
is described once per connection, in Frame's own description cache, and
its arguments are encoded by parameter OID: JSON text for `json`/`jsonb`,
raw bytes for `bytea`. The statement is then sent with its parameter types
and re-parsed in the same round trip that executes it, so it is safe behind
PgBouncer transaction mode (`TestTypedBytesBehindTransactionPoolerWithoutProvider`).
Frame never uses pgx's `describe_exec` for this: its separate Prepare and
unnamed Bind can reach different server connections behind a
transaction-mode pooler. Other statements are unaffected. This applies with
and without a tenancy provider (`TestBytesJSONParameters`,
`TestBytesJSONRoundTripsInEveryExecMode`).

**Composite parameters are typed.** pgx has no encoding without a
parameter type for structs, maps, slices it has no array type for (named
slice types, `[]any`, slices of structs or maps, nested slices), Go arrays,
and pointers to any of these. Untyped, it fails with `unable to encode ...
into text format for unknown type (OID 0)`. In the `exec` and
`simple_protocol` modes a statement with such an argument (directly, or
returned by a `driver.Valuer`) takes the same typed path as `[]byte`:
described once per connection and encoded by parameter OID. pgx's JSON
codec then marshals it (`encoding/json`) for `json`/`jsonb`, and its array
codecs encode slices for array columns, as in the typed modes and Frame v2.
A nil pointer, map or slice is `NULL` and stays untyped. Statements whose arguments pgx can encode
untyped (strings, numbers, booleans, `time.Time`, pointers to them, named
basic types, `[]string`, `[]int64` and the other basic slices pgx maps to
an array type, and pgx's own types) stay untyped and cost nothing extra:
primitives are recognised by a type switch, other types by a
per-connection cache of pgx's encode-plan lookup
(`TestCompositeParameters`, `TestCompositeValuesRoundTripInEveryExecMode`).
Note that gorm itself expands slice arguments (`Where("x IN ?", s)`,
`Updates(map{"tags": []string{...}})`) into row constructors before they
reach the driver; pass slices through `database/sql`, or wrap them in a
`driver.Valuer`, to bind one as a single array or JSON parameter. A basic
slice such as `[]string` is encoded untyped as an array literal, so binding
one to a `json`/`jsonb` parameter in these modes still needs a `[]any`, a
struct or a `driver.Valuer`.

**`time.Time` parameters keep their wall clock.** Untyped, pgx encodes a
`time.Time` as `timestamptz` text in UTC, so a non-UTC time bound to a
`timestamp` (without time zone) or `date` parameter stored its UTC wall
clock, while the typed modes (`cache_statement`, the typed path above, and
Frame v2) store its own wall clock. In the `exec` and `simple_protocol`
modes a `time.Time` (also `*time.Time`, and one returned by a
`driver.Valuer` such as `sql.NullTime` or `gorm.DeletedAt`) is sent as text
with its wall clock and UTC offset (`2026-11-29 01:30:00+03:00:00`). The
server applies the offset for `timestamptz` (the same instant as before)
and ignores it for `timestamp` and `date`, so every exec mode stores the
same value whatever the statement's other arguments
(`TestTimeParameters`). An uncast `SELECT $1` or a `text` parameter now
receives that text instead of the UTC form. `pgtype.Timestamp` /
`pgtype.Timestamptz` arguments are unchanged.

Behaviour changes to note:
- A `[]byte` bound to a `text` (or otherwise untyped, e.g. `SELECT $1`)
  parameter in these modes is now sent as its raw bytes as text, as in the
  typed modes, instead of `bytea` hex text (`\x...`).
- A `driver.Valuer` argument's `Value` is called exactly once per execution.
- Pools without a tenancy provider are now wrapped by the same driver. Reach
  the native connection through `sql.Conn.Raw` and
  `dialectpg.UnboundConn` (`UnboundPgxConn`, `UnboundStdlibConn`), not a
  `*stdlib.Conn` type assertion.

The binding is **re-sent with every statement**, inside transactions too.
`ROLLBACK TO SAVEPOINT` discards a `set_config` made inside the savepoint,
so re-sending means no statement can ever run unbound. It costs no round
trips.

**Transaction control is sent without the binding.** Argument-less
`BEGIN`/`START`, `SAVEPOINT`, `RELEASE`, `COMMIT`/`END`,
`ROLLBACK [TO SAVEPOINT]`/`ABORT`, `PREPARE TRANSACTION` and
`COMMIT|ROLLBACK PREPARED` read and write no rows. In a failed transaction
every statement is sent without it: Postgres then accepts only the
rollback forms, and a binding sent first would itself fail with `25P02`
before `ROLLBACK TO SAVEPOINT` could run. This is what lets a gorm nested
`Transaction` whose inner statement failed roll back to its savepoint and
the outer transaction carry on, still bound
(`TestNestedTransactionRollbackAfterFailedStatement`). Rollback forms never
consult the binder, so a transaction can always be rolled back; the other
forms still require a binding that matches the transaction's.

Results are requested in exactly the formats pgx stdlib requests and
converted with stdlib's own code. `database/sql` therefore returns
identical values for every type and every `default_query_exec_mode`
(`cache_statement`, `exec`, `describe_exec`, `cache_describe`,
`simple_protocol`). `TestBoundResultsMatchStdlib` checks this.

Rules:
- **Nested transactions** (gorm savepoints) reuse the outer binding.
- **Mixing tenants in a transaction is forbidden:** a statement inside a
  transaction whose context resolves a *different* binding fails with
  `dialectpg.ErrBindingChangedInTransaction`, rather than silently running
  under the outer tenant. This includes a transaction that started without
  claims.
- **Match-all is explicit:** FailOpen without claims, FailOpen `Skip`, and
  authorized `AllowGlobal` principals (including Frame migrations) bind the
  global marker. A request with claims always runs with its own binding.
- **Transaction control inside a multi-statement `Exec`** (`BEGIN`,
  `COMMIT`, `END`, `ROLLBACK`, `SAVEPOINT`, `RELEASE`,
  `PREPARE TRANSACTION`) is refused under a scoped binding with
  `dialectpg.ErrTransactionControlInBoundExec`. The statements after it
  would otherwise run outside the bound transaction. Use `db.Transaction`.
  Under a **match-all** binding (migrations, AllowGlobal) such scripts are
  allowed. Migration patches written as `BEGIN; ...; COMMIT;` run
  statement by statement: transaction control is sent as is, and every
  other statement is bound inside whatever transaction is open. On error
  an open transaction is rolled back. `SET TRANSACTION` is an ordinary
  statement, not transaction control.
- **`CALL` and `DO`** run inside an explicit transaction (`BEGIN`…`COMMIT`,
  or the caller's). A `COMMIT` or `ROLLBACK` inside the procedure body
  therefore fails (`2D000 invalid transaction termination`) instead of
  running the rest of the body unbound. Procedures that manage their own
  transactions are not supported through the datastore. Run them on the
  unbound connection, below, and scope them yourself.
- **Session-persistent row data is refused under claims** with
  `dialectpg.ErrSessionPersistentDataInBoundExec`. This covers
  `DECLARE … CURSOR WITH HOLD`, `CREATE [LOCAL|GLOBAL] TEMP|TEMPORARY TABLE`
  (with or without `AS`) and `SELECT … INTO TEMP`, also behind `EXPLAIN`
  or `PREPARE`. Such data outlives the transaction on the server session.
  Behind PgBouncer the next client on that backend, under other claims,
  could read it, and RLS does not apply to temporary tables or open
  cursors.
  - Allowed under claims: temporary tables created `ON COMMIT DROP` or
    `ON COMMIT DELETE ROWS`, and cursors without `WITH HOLD`.
  - Allowed in match-all contexts (migrations, `AllowGlobal`).
  - Only SQL text sent through the datastore is inspected, not function or
    `DO` bodies. To rule temporary tables out entirely, revoke the
    privilege: `REVOKE TEMPORARY ON DATABASE <db> FROM PUBLIC, <app role>`.
- **Multi-statement `Exec` requires `standard_conforming_strings = on`**,
  the Postgres default. With it off, `'\''` quoting changes where statements
  end, so the splitter refuses with
  `dialectpg.ErrStandardConformingStringsRequired`. Single statements are
  unaffected.
- **Statements that cannot run inside a transaction block** (`VACUUM`,
  `CREATE INDEX CONCURRENTLY`, `ALTER SYSTEM`) need a **match-all context**:
  migrations, FailOpen without claims, or an allowlisted `AllowGlobal`
  principal. They are then sent alone, without the binding. Under claims
  they fail.
  The statement then runs with whatever session state the connection
  has. Stale `app.*` values cannot grant rows, because they carry no stamp
  for the current transaction. Other session settings (`search_path`,
  `role`) do apply.
- **Native protocol access** (COPY, LISTEN/NOTIFY):
  `sql.Conn.Raw(func(dc any) error { c := dc.(dialectpg.UnboundConn).UnboundPgxConn(); ... })`.
  - Statements on that connection are **not bound**, and RLS shows them no
    rows. Scope them yourself, or run them in a `BeginTx` transaction opened
    with the caller's claims.
  - **Warning:** session-level state set there (`SET`, `set_config(..., false)`,
    `LISTEN`) persists on the pooled server connection, and behind
    PgBouncer it reaches *other clients* that share that server. Prefer
    `SET LOCAL` inside a transaction, and undo anything session-level
    before returning the connection. Stale `app.*` tenancy values there
    can never match the policy (no current-transaction stamp).

**Trust model: the markers can be set by SQL.** Any statement can call
`set_config('app.tenancy_global', '1', true)` and a matching
`app.tenancy_tx` itself, inside the same statement or transaction, and so
widen what it sees. This is the same trust as before: tenancy RLS protects
against application bugs and missing scoping, not against SQL written by
an attacker. Frame never places claim values in SQL text, so request data
cannot do this. If untrusted SQL is ever allowed (user-defined queries,
reporting tools on the app role), harden first:
- move the setter into a `SECURITY DEFINER` function owned by a separate
  role, and have the policy check a value only that role can write; or
- run untrusted SQL as a role that cannot call `set_config`
  (`REVOKE EXECUTE ON FUNCTION set_config FROM ...`) and has no
  `SET`-able access to `app.*`.

### Connection poolers (PgBouncer)

Because no state is kept per connection, all pooling modes are correct:

- Direct Postgres: supported
- PgBouncer `pool_mode=session`: supported
- PgBouncer `pool_mode=transaction`: **supported and recommended for
  scale**. Each operation is exactly one transaction, which is the unit
  PgBouncer multiplexes.
- `pool_mode=statement`: not supported. Explicit multi-statement
  transactions cannot work there, with or without tenancy.

**Prepared statements behind transaction pooling:** PgBouncer 1.21+ with
`max_prepared_statements > 0` handles protocol-level prepared statements.
Frame's `PreparedStatements` option (pgx per-connection statement cache)
then works unchanged. Without that setting, use `PreparedStatements=false`
(pgx `exec` mode) or the simple protocol. Frame never enables gorm's
`PrepareStmt`: its pool-wide statement cache deadlocks a saturated pool
when transactions wait on a statement whose preparation is itself waiting
for a connection.

**Cost:** the binding adds no round trips. It is pipelined with the
statement it scopes. It adds one small statement per statement. `make bench-tenancy` counts round trips with a
protocol-level proxy. Compared with the previous session-level design
(`set_config` on every acquire plus a reset on release):

| Benchmark (through the counting proxy) | Before: round trips, latency | After: round trips, latency |
|---|---|---|
| point select | 3, 276µs | 1, 171µs |
| insert | 3, 270µs | 1, 164µs |
| transaction (2 statements) | 6, 596µs | 4, 597µs |
| parallel point select (direct, no proxy) | 23.2µs/op | 16.1µs/op |

Allocations rise because each statement carries a pipelined binding:
- select: 104 → 133 per op;
- insert: 84 → 104 per op;
- transaction: 169 → 266 per op;
- parallel select: 64 → 83 per op.

The transaction benchmark is level with the old design: the binding is
re-sent with every statement so savepoints cannot drop it, and that offsets
the two round trips saved.

**Scale:** `make test-scale` runs 1,000,000 physical statements (counted on
the wire) per backend:
- direct Postgres;
- PgBouncer transaction mode with prepared statements;
- PgBouncer transaction mode with the simple protocol;
- PgBouncer session mode. The load is mixed raw SQL, `Find`, `Count`,
`Create`, `Update`, explicit transactions and unbound `AllowGlobal`
operations (which would expose stale session state), from 300 goroutines across
1,000 tenants and 2 partitions, on a pool of 10. The suite asserts:
- zero cross-tenant rows, zero match-all observations, zero stale
  bindings, zero errors;
- no goroutine, connection or heap leaks;
- latency and throughput within the tolerance of
  `tenancy/postgres/testdata/scale_baseline.json`.

A 30,000-statement short form runs in every `go test`.

`database/sql` connection hand-off on a saturated pool is also safe: a
reused connection carries nothing.

Keep Frame's pool small (`DATABASE_MAX_OPEN_CONNECTIONS`) and let PgBouncer
cap total backends.

### Upgrade notes: rolling out behind a shared PgBouncer

Frame versions before this change bound tenancy **session-level**, and the
policy treated an unset tenant as match-all. Two consequences:

- **The new policy is fail-closed and requires the transaction stamp,
  which old pods never set.** Once a new pod's migration installs the
  policy, **every** read by an old pod sees no rows, with or without
  claims, and its RLS-checked writes fail, until that pod is replaced.
  There is no compatibility mode: an unbound statement cannot be told
  apart from an old pod, so allowing one would allow both. Roll out so the
  migration runs only once no old pod serves traffic: stop or drain old
  pods first (recreate or blue/green), or accept errors from old pods
  during the rollout window.
- **Old pods leave `app.tenant_id` / `app.partition_id` on their backends.**
  These never match the new policy (no stamp), and new pods override them
  on every statement. Clean the server sessions anyway, as below, so
  nothing depends on leftovers.

During and after the rollout, clear server sessions:
- After the last old pod is gone, run `RECONNECT` on the PgBouncer admin
  console (or restart PgBouncer). Server connections are re-opened clean.
- Or, during the rollout, set `server_reset_query = RESET ALL` with
  `server_reset_query_always = 1`. `RESET ALL` clears custom settings
  without dropping prepared statements. Avoid `DISCARD ALL` with
  `max_prepared_statements`. Remove the setting afterwards: it costs a
  statement per transaction.
- For direct connections, restarting the old pods closes their sessions.
  Nothing else is needed.

Frame's own pool ping and readiness queries run under
`tenancy.WithProbeScope` (the sentinel tenant `__frame_infra_probe__`,
which owns no rows). Secure modes therefore start up without request
claims, and the probes are never granted data access.

### Wiring

```go
_, svc := frame.NewService(
    frame.WithDatastore(), // installs default Postgres adapter + RLS provider
)

// Preferred: service-aware defaults (honours Secure Profile binder):
ix, err := svc.ConnectDefaultInterceptors(ctx, authenticator)
if err != nil {
    return err
}
server := connect.NewServer(ix...) // connectrpc.com/connect/v2
// …
// Or manually after auth:
server := connect.NewServer(
    authInterceptor,
    tenancy.NewClaimsInterceptorWithBinder(svc.ClaimsBinder()),
)
```

### Building / extending tenancy claims

```go
// Claims are derived from security.AuthenticationClaims by default.
got := tenancy.ClaimsFromContext(ctx)

// For service-on-behalf-of flows, extend with additional partitions:
ctx = tenancy.WithExtraPartitions(ctx, "branch-2", "branch-3")

// For job workers, Frame queue consumers reconstruct
// security.AuthenticationClaims from publisher AsMetadata() (including
// multi-partition partition_ids). That enables RLS via ClaimsFromAuth
// when tenant/partition are present. You can also bind storage claims
// explicitly:
ctx = tenancy.WithClaims(ctx, &tenancy.Claims{
    TenantID:     "T1",
    PartitionIDs: []string{"P1", "P2"},
    AccessID:     "A1",
})

// Migrations: Frame pool.Migrate elevates automatically (framework marker).
// Do not use bare WithSkipEnforcement in Hybrid — use SystemPrincipal:
ctx = tenancy.WithSystemPrincipal(ctx, tenancy.SystemPrincipal{
    ServiceName: "my-svc", // must be on WithSystemPrincipalAllowGlobal
    Reason:      "admin_export", // logs only
    AllowGlobal: true,
})
```

### Performance: prefer the interceptor over auth-claim fallback

`tenancy.ClaimsFromContext` has a three-tier fallback:
1. Explicit `*tenancy.Claims` bound via `tenancy.WithClaims` (fastest — no allocation).
2. Derived from `security.AuthenticationClaims` if present (allocates a fresh `*Claims` every call).
3. `nil` if neither is bound.

The Postgres tenancy provider calls `ClaimsFromContext` on every
datastore operation. For
high-throughput services, register `tenancy.NewClaimsInterceptor()`
after your authentication interceptor so the derived claims are bound
once per request:

```go
server := connect.NewServer(
    authInterceptor,
    tenancy.NewClaimsInterceptor(),  // pre-binds Claims so the hot path is path 1
)
```

Without the interceptor, requests with auth claims still work
correctly. They just pay an extra allocation per operation.

### Job workers: write-path tenancy

`data.BaseModel.BeforeCreate` reads from `security.AuthenticationClaims`
(via `security.ClaimsFromContext`) to populate `TenantID`,
`PartitionID`, and `AccessID` automatically. Job workers that build
`tenancy.Claims` from queue metadata without also pushing
`security.AuthenticationClaims` into the context must populate those
fields manually before calling `repo.Create`:

```go
entity := &MyModel{
    BaseModel: data.BaseModel{TenantID: msg.TenantID, PartitionID: msg.PartitionID},
    // ... other fields
}
err := repo.Create(ctx, entity)
```

Alternatively, push an `AuthenticationClaims` into the context so the
`BaseModel` hook fires automatically:

```go
auth := &security.AuthenticationClaims{
    TenantID: msg.TenantID, PartitionID: msg.PartitionID,
}
ctx := auth.ClaimsToContext(ctx)
// repo.Create(ctx, entity) now picks up TenantID/PartitionID from auth.
```

### One-shot calls are the encouraged path

Repositories continue to call `pool.DB(ctx, _)` — tenancy is applied
transparently. For multi-statement atomicity, use raw GORM:

```go
db := dbPool.DB(ctx, false)
err := db.Transaction(func(tx *gorm.DB) error {
    if err := tx.Create(&e1).Error; err != nil { return err }
    if err := tx.Create(&e2).Error; err != nil { return err }
    return nil
})
```

The `*gorm.DB` is local to the closure — transactions are never
threaded through `context.Context`.

### Opting a model out

Embed `tenancy.UnscopedMarker` on tables that should not have RLS
installed (lookup tables, migration metadata):

```go
type LookupTable struct {
    ID string `gorm:"primaryKey"`
    tenancy.UnscopedMarker
}
```

### Custom provider

Swap the default provider via `frame.WithTenancyProvider`. Implementing
a new tenancy scheme is a matter of writing a `tenancy.Provider` plus,
if a new database is involved, a `dialect.DialectAdapter`.

### IMPORTANT: Postgres superuser bypasses RLS

Postgres SUPERUSER and roles with the `BYPASSRLS` attribute bypass
Row-Level Security policies entirely, **even with `FORCE ROW LEVEL
SECURITY`**. This is a Postgres design choice and applies regardless
of frame's wiring.

In production, services MUST connect to Postgres as a non-superuser
role without `BYPASSRLS`. If you connect as a superuser (which is the
default in many local-dev images), RLS will be silently disabled and
every query will return rows from every tenant.

Recommended production setup:
1. Create a dedicated application role (e.g., `app_user`) that is NOT
   a superuser and does NOT have `BYPASSRLS`.
2. Grant that role the privileges it needs on the application schema.
3. Connect from frame using that role's credentials.
4. Use a separate, privileged role only for migrations and operator
   tasks that must bypass RLS.

Frame's testcontainer-based integration tests work around this by
creating a non-superuser role inside the test setup; see
`tenancy/postgres/provider_test.go` for the pattern.

## Search filters and ordering

`BaseRepository.Search` and `data.SearchFunc` never pass caller strings to SQL. Every
filter key, structured filter, `OrderBy` and `TimePeriod.Field` is parsed and rebuilt as a
canonical predicate; values are always bound parameters. Anything that does not match is
rejected with an error wrapping `data.ErrInvalidSearchFilter`.

**String keys** (`WithSearchFiltersAndByValue`, `WithSearchFiltersOrByValue`) are exactly one
predicate:

| Form | Example |
|------|---------|
| bare column (means `= ?`) | `"status"` |
| comparison | `"status = ?"`, `<>`, `!=`, `<`, `<=`, `>`, `>=` |
| pattern | `"name ILIKE ?"`, `LIKE`, `NOT LIKE`, `NOT ILIKE` |
| set | `"id IN ?"`, `"id IN (?)"`, `"id NOT IN ?"` |
| null (value must be `""`/`nil`) | `"deleted_at IS NULL"`, `IS NOT NULL` |
| jsonb path | `"properties ->> 'ref' ILIKE ?"`, `"properties -> 'a' ->> 'b' = ?"`, `"properties @> ?"` |
| full text | `"searchable @@ websearch_to_tsquery('english', ?)"`, `plainto_tsquery`, `phraseto_tsquery`, `to_tsquery` |

The column (the root of a jsonb path) must be allowed by the repository (`IsFieldAllowed`:
the model's columns, `searchable`, and `ExtendFieldsAllowed`). `table.column` is accepted
when it, or its column part, is allowed. Keywords are case-insensitive. Rejected: extra
`AND`/`OR` terms, comments, `;`, quotes other than around a jsonb key or text-search config,
literals, casts, sub-queries and any other function.

**Structured filters** are preferred for new code:

```go
data.WithSearchFilters(
    data.Filter{Column: "status", Operator: data.OpEq, Value: "active"},
    data.Filter{Column: "properties ->> 'ref'", Operator: data.OpILike, Value: "r-%"},
)
data.WithSearchOrFilters(data.Filter{Column: "searchable", Operator: data.OpWebSearch, TextSearchConfig: "english", Value: q})
```

**Compound, code-constant predicates** (e.g. `parent_id IS NULL OR parent_id = ''`) go
through `data.WithSearchClauses(gorm.Expr(...))`. These are not validated: never build them
from request input.

**Ordering:** `OrderBy` / `WithSearchOrderBy` accepts `column [ASC|DESC] [NULLS FIRST|LAST]`
items separated by commas, columns checked as above.

**Do not build keys from request input** without your own allow-list: `fmt.Sprintf("%s = ?",
userKey)` is now safe from SQL injection (the key must be an allowed column), but it still lets
callers filter on any model column; restrict which columns a request may filter on.

## API Reference (Key)

- `manager.NewManager(ctx)`
- `Manager.AddPool(ctx, name, pool)`
- `Manager.DB(ctx, readOnly)`
- `Manager.DBWithPool(ctx, name, readOnly)`
- `Manager.Migrate(ctx, pool, dir, models...)`
- `Manager.SaveMigration(ctx, pool, patches...)`

