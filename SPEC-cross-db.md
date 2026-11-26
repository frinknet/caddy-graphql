# **Spec: cross-database contract**

The unified GraphQL surface. `caddy-graphql` serves one role-based GraphQL API
over **SQLite, PostgreSQL and MySQL** by borrowing a database plugin's pool. It
never opens a connection. To make that work across engines, every backend plugin
(`caddy-sqlite`, `caddy-pgsql`, `caddy-mysql`) implements **one shared
contract**, and `caddy-graphql` carries a **per-dialect adapter** for the few
places where the SQL differs.

This is the Hasura/Supabase idea without Hasura: instant GraphQL over your
tables, with roles, policies and subscriptions, running inside Caddy. One binary,
one Caddyfile, any of the three engines.

This document is a specification, not an implementation.

## The shape of the system

```
        Caddyfile
           |
   +-------+----------------------+
   |       |                      |
 sqlite   pgsql                 mysql      <- backend plugins (one pool each)
   |       |                      |
   +-------+----------------------+
           |
      caddy-graphql  (borrows a pool by name)
           |
   +-------+------------------+
   |   dialect adapter         |   <- the ONLY per-engine code
   | (sqlite | postgres | mysql)|
   +---------------------------+
           |
      one GraphQL endpoint: query / mutation / subscription
```

Two things vary per engine and nothing else:

1. **The dialect adapter** inside `caddy-graphql` (SQL text generation).
2. **The backend plugin's internals** (connection, driver, backup tool).

Everything above the adapter (schema building, roles, policies, the GraphQL API,
subscriptions) is identical across engines.

## Part 1 — the shared backend contract

Every backend plugin exposes this exact surface. Package paths mirror
`caddy-sqlite`: `pkg/plugin` and `pkg/database`. Type names are identical so one
adapter compiles against all three.

### `pkg/plugin`

```go
type Engine struct { /* unexported */ }

func (Engine) CaddyModule() caddy.ModuleInfo // ID: "sqlite" | "pgsql" | "mysql"
func (m *Engine) Start() error
func (m *Engine) Stop() error
func (m *Engine) Provision(ctx caddy.Context) error
func (m *Engine) Cleanup() error

// Cluster returns the named runtime. Empty name = the site's only cluster,
// falling back to the global block's databases.
func (m *Engine) Cluster(name string) (*ClusterRuntime, error)

// CanonicalSchema resolves a schema name to its declared spelling,
// case-insensitively, matching the engine's identifier folding.
func (r *ClusterRuntime) CanonicalSchema(name string) (string, bool)

// Cluster returns the underlying pool/cache/generations.
func (r *ClusterRuntime) Cluster() *database.Cluster
```

`ClusterRuntime` is **exported** in all three (sqlite's is `clusterRuntime`
today; exporting it is part of this contract so the graphql adapter names one
type).

### `pkg/database`

```go
const ScratchSchema = "temp" // where unqualified names resolve

type Cluster struct { /* unexported */ }

func (c *Cluster) Close() error
func (c *Cluster) Gen() uint64                 // global generation counter
func (c *Cluster) GenFor(schema string) uint64 // per-schema generation counter
func (c *Cluster) Anchor() *sql.DB             // pool, for introspection
func (c *Cluster) Writable(schema string) bool // readonly enforcement
func (c *Cluster) QueryCached(ctx, sqlText, args) ([]map[string]any, error)
func (c *Cluster) QueryDirect(ctx, sqlText, args) ([]map[string]any, error)
func (c *Cluster) QueryStream(ctx, sqlText, args) (*sql.Rows, context.CancelFunc, error)
func (c *Cluster) WriteStmt(ctx, schema, sqlText, args, returnsRows) (*BatchResult, error)

type BatchResult struct {
    Rows     []map[string]any
    HasRows  bool
    Affected int64
}
```

`caddy-graphql` calls only `QueryDirect`, `WriteStmt`, `GenFor`, `Anchor`. The
rest is parity and the backend's own handler.

### Supporting types (identical shape per backend)

```go
type AttachConfig struct {
    Name       string // schema name
    Path       string // sqlite: file; pgsql/mysql: unused (DSN from block)
    MigrateDir string
    ReadOnly   bool
    // tuning fields mirror across backends
}

func Classify(sqlText string) (Plan, error)
func NamedPlaceholders(sqlText string) []string
func Schemas(sqlText string) []string
func Apply(ctx, db, fsys, dir) error // migrations
```

### Invariants every backend guarantees

1. **One statement per route.** The handler runs exactly one classified
   statement, bound with parameters, never string-interpolated.
2. **Writes batch per schema.** Concurrent writes to one schema group into one
   transaction; `GenFor(schema)` advances once on commit.
3. **Reads cache per database.** One LRU keyed by the schemas a statement names;
   a write evicts only entries that read that schema.
4. **Read-only is a hard guarantee.** A `ReadOnly` schema rejects writes before
   the pool.
5. **A database is the unit of isolation.** Same name = shared pool/cache/scratch
   across sites; different names never see each other.
6. **Migrations run once at boot**, tracked in a migrations table.
7. **`GenFor` is per-schema, monotonic**, bumped on every commit. Subscriptions
   poll it.

## Part 2 — the dialect adapter (the only per-engine code in caddy-graphql)

The GraphQL engine is backend-agnostic except for four things. Each backend
selects an adapter implementing this interface:

```go
type Dialect interface {
    // Placeholder(n int) string — sqlite "?", pgsql "$n", mysql "?"
    Placeholder(n int) string

    // QuoteIdent(s string) string — identifier quoting for the engine
    QuoteIdent(s string) string

    // Introspect lists tables/views, columns, and foreign keys for the named
    // schemas via the borrowed *sql.DB, returning the engine's Table map.
    Introspect(ctx, db *sql.DB, schemas []string) (map[string]*Table, error)

    // BuildSelect compiles one nested selection into a single statement that
    // returns the whole result as one JSON value (no N+1).
    BuildSelect(sel *SelectionSet, opts CompileOptions) (sql string, args []any, err error)
}
```

The four dialect deltas:

| Concern | SQLite | PostgreSQL | MySQL |
|---|---|---|---|
| Placeholder | `?` | `$1,$2,...` | `?` |
| Quote ident | `"x"` | `"x"` (folds lower) | `` `x` `` |
| Introspect | `pragma_table_info`, `pragma_foreign_key_list` | `information_schema` / `pg_catalog` | `information_schema` / `SHOW` |
| JSON build | `json_group_array(json_object(...))` | `jsonb_agg(jsonb_build_object(...))` | `json_arrayagg(json_object(...))` |

Everything else — selection flattening, role resolution, policy filters,
relationship joins, subscription SSE loop — is shared and dialect-free.

## Part 3 — what "unified surface" means at the API

The GraphQL API is identical no matter which backend a `database` names:

```graphql
query    { app_notes(limit: 10) { id body app_authors { name } } }
mutation { insert_app_notes_one(object: { body: "hi" }) { id body }
           update_app_notes(where: { id: { _eq: 1 } }, _set: { body: "x" })
           delete_app_notes(where: { id: { _eq: 1 } }) }
subscription { app_notes { id body } }
```

- `schema_table` is the field; the type is `SchemaTable` (CamelCased).
- A view is read-only regardless of `writes`.
- `where` is flat, one comparison per column: `_eq _neq _gt _gte _lt _lte _like _in`.
- Roles and per-table policies are the same YAML across backends.

A single Caddyfile can serve three databases on three engines behind one endpoint
set, and the client sees one consistent API.

## Acceptance criteria (cross-db)

1. `caddy-graphql` runs unchanged against all three; only the dialect adapter is
   selected by the borrowed plugin's ID.
2. The same Caddyfile, swapping `sqlite { ... }` for `pgsql { ... }` or
   `mysql { ... }`, yields the same GraphQL behavior.
3. Policies, roles, nested queries, and SSE subscriptions behave identically.
4. `caddy validate` rejects a policy naming an unknown schema/table/column on any
   backend.
5. Read-only, batching, cache eviction, and `GenFor` semantics hold on all three.

## Open questions

- Does `caddy-graphql` pick the adapter from the borrowed app's module ID
  (`sqlite`/`pgsql`/`mysql`), or does each backend register its own `Dialect`?
- One shared `ClusterRuntime`/`Cluster` type per backend (copy) vs. a tiny shared
  `pkg/database` contract module imported by all three?
- MySQL has no `temp` in-memory scratch like sqlite; map unqualified names to a
  dedicated scratch schema.