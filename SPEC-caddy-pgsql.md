# **Spec: caddy-pgsql (dialect delta)**

`caddy-pgsql` is the PostgreSQL backend for the unified GraphQL surface. It
implements the shared contract in [`SPEC-cross-db.md`](./SPEC-cross-db.md)
**exactly** — same `pkg/plugin` and `pkg/database` surface, same invariants. This
document specifies only what differs from SQLite.

## What it must provide

The full contract from `SPEC-cross-db.md` Part 1, unchanged:

- `plugin.Engine` with module ID `"pgsql"`, `Cluster(name) *ClusterRuntime`,
  `ClusterRuntime.CanonicalSchema`, `ClusterRuntime.Cluster() *database.Cluster`.
- `database.Cluster` with `Anchor/QueryDirect/WriteStmt/GenFor/Writable/...`,
  `BatchResult`, `AttachConfig`, `Classify`, `NamedPlaceholders`, `Schemas`,
  `Apply`.

## Dialect adapter obligations

`caddy-pgsql` selects the `postgres` `Dialect` in `caddy-graphql`:

| Concern | PostgreSQL |
|---|---|
| Placeholder | `$1, $2, ...` |
| Quote ident | `"x"`; unquoted folds to lowercase |
| Introspect | `information_schema.columns`, `key_column_usage` + `table_constraints`, `information_schema.tables` |
| JSON build | `jsonb_agg(jsonb_build_object(...))`, `jsonb_build_object(...)`, `LATERAL`/scalar subqueries |

## Backend internals that differ

- **Connection.** One DSN per database (pool + cache). Schemas are PostgreSQL
  schemas addressed `schema.table`; search_path makes cross-schema joins work in
  one connection. `AttachConfig.Path` unused.
- **Scratch.** Map unqualified names to `temp` (a dedicated schema or temp
  tables); PostgreSQL has no sqlite-style in-memory attach.
- **Placeholders.** Translate `:name` to `$N`; `Classify` counts `$N` correctly.
- **Identifier folding.** `CanonicalSchema` matches PostgreSQL lowercase folding.
- **Writes.** `returnsRows=true` → `INSERT/UPDATE/DELETE ... RETURNING`; else exec
  + `RowsAffected`. Batch per schema into one transaction.
- **Migrations.** `Apply` runs `*.sql` in order, tracked in `schema_migrations`
  (no `PRAGMA user_version`).
- **Backups.** `pg_dump` (not `VACUUM INTO`); document the dependency.
- **Read-only / gens.** Reject writes on `ReadOnly` schemas pre-pool; `GenFor` is
  per-schema, monotonic, bumped on commit.

## Caddyfile

```caddyfile
{
    pgsql {
        dsn postgres://user:pass@host:5432/db?sslmode=require
        database main {
            schema app
            schema public
            migrate /srv/www/migrations
        }
    }
}
```

`pgsql` is both global block and per-route handler, same positional rule as
sqlite. `database <name>` = one pool/cache; `schema <name>` attaches a schema.

## Acceptance

Covered by `SPEC-cross-db.md` acceptance criteria: `caddy-graphql` runs unchanged
against `caddy-pgsql` with only the `postgres` dialect selected; the same
Caddyfile swapping `sqlite` for `pgsql` yields identical GraphQL behavior.