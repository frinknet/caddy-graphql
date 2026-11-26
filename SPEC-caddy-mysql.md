# **Spec: caddy-mysql (dialect delta)**

`caddy-mysql` is the MySQL/MariaDB backend for the unified GraphQL surface. It
implements the shared contract in [`SPEC-cross-db.md`](./SPEC-cross-db.md)
**exactly** — same `pkg/plugin` and `pkg/database` surface, same invariants. This
document specifies only what differs from SQLite.

## What it must provide

The full contract from `SPEC-cross-db.md` Part 1, unchanged:

- `plugin.Engine` with module ID `"mysql"`, `Cluster(name) *ClusterRuntime`,
  `ClusterRuntime.CanonicalSchema`, `ClusterRuntime.Cluster() *database.Cluster`.
- `database.Cluster` with `Anchor/QueryDirect/WriteStmt/GenFor/Writable/...`,
  `BatchResult`, `AttachConfig`, `Classify`, `NamedPlaceholders`, `Schemas`,
  `Apply`.

## Dialect adapter obligations

`caddy-mysql` selects the `mysql` `Dialect` in `caddy-graphql`:

| Concern | MySQL / MariaDB |
|---|---|
| Placeholder | `?` |
| Quote ident | `` `x` `` (backticks) |
| Introspect | `information_schema.columns`, `key_column_usage` + `table_constraints`, `information_schema.tables` (or `SHOW`) |
| JSON build | `json_arrayagg(json_object(...))`, `json_object(...)`, correlated subqueries |

## Backend internals that differ

- **Connection.** One DSN per database (pool + cache). A MySQL "schema" **is** a
  database; address `db.table`. Cross-database joins work in one connection when
  the user has grants. `AttachConfig.Path` unused.
- **Scratch.** No in-memory attach; map unqualified names to a dedicated scratch
  database (e.g. `temp`).
- **Placeholders.** `?`, same as sqlite, but `NamedPlaceholders`/`Classify` must
  handle MySQL's `?` and not confuse them with operators.
- **Identifier folding.** Table names are case-sensitive on Linux; column names
  are not. `CanonicalSchema` matches MySQL's rules (lowercased database compare,
  case-preserving table compare).
- **Identifier quoting.** Backticks; double-quote is a string literal by default
  (unless `ANSI_QUOTES`), so the adapter must use backticks.
- **Writes.** `returnsRows=true` is not native; emulate with
  `INSERT ... ; SELECT ...` or `RETURNING` on MariaDB, else exec +
  `RowsAffected`. Batch per schema into one transaction.
- **Upsert.** `INSERT ... ON DUPLICATE KEY UPDATE` is the natural upsert; the
  compiler's insert/update path maps onto it where sqlite uses `ON CONFLICT`.
- **Migrations.** `Apply` runs `*.sql` in order, tracked in a
  `schema_migrations` table (no `PRAGMA user_version`).
- **Backups.** `mysqldump` (MariaDB: `mariadb-dump`); document the dependency.
- **Read-only / gens.** Reject writes on `ReadOnly` schemas pre-pool; `GenFor` is
  per-schema, monotonic, bumped on commit.
- **JSON return.** `QueryDirect` must normalize MySQL's driver types (e.g.
  `[]byte` for JSON/text, `int64`/`uint64`) into plain `map[string]any` so the
  GraphQL decoder sees consistent Go types across engines.

## Caddyfile

```caddyfile
{
    mysql {
        dsn user:pass@tcp(host:3306)/db?parseTime=true
        database main {
            schema app
            migrate /srv/www/migrations
        }
    }
}
```

`mysql` is both global block and per-route handler, same positional rule as
sqlite. `database <name>` = one pool/cache; `schema <name>` attaches a database.

## Acceptance

Covered by `SPEC-cross-db.md` acceptance criteria: `caddy-graphql` runs unchanged
against `caddy-mysql` with only the `mysql` dialect selected; the same Caddyfile
swapping `sqlite` for `mysql` yields identical GraphQL behavior; driver-specific
types are normalized so the API matches the other backends.