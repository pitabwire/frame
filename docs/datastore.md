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

Use config or pool options:

- Max open connections
- Max idle connections
- Max connection lifetime
- Prepared statements

## Tenancy

Tenancy enforcement lives in the top-level `tenancy/` package. The
default Postgres provider installs Row-Level Security policies on every
model that satisfies `tenancy.Tenanted` (which `data.BaseModel` does
out of the box), and binds per-request tenancy state to each database
connection through pgxpool acquire/release hooks. Application code
never references `tenant_id` or `partition_id` directly.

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

Partition IDs must not contain `,` (CSV encoding in the session GUC).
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

### Connection poolers (PgBouncer)

Session GUCs require **session affinity** to the Postgres backend:

- Direct Postgres: supported
- PgBouncer `pool_mode=session`: supported
- PgBouncer `pool_mode=transaction` / `statement`: **not safe** with
  this provider

Keep Frame's pool small (`DATABASE_MAX_OPEN_CONNECTIONS`) and let
PgBouncer cap total backends when used.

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

The Postgres tenancy provider's connection-acquire hook calls
`ClaimsFromContext` on every connection acquired from the pool. For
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
correctly — they just pay an extra allocation per connection acquire.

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

