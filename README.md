# **GraphQL over a database**

A Caddy v2 plugin that serves a GraphQL endpoint over a database this process
already declares with a database plugin ([`caddy-sqlite`](..), [`caddy-pgsql`],
[`caddy-mysql`], [`caddy-mssql`]). It opens no connection of its own: reads,
writes and subscriptions run through the database plugin's cluster, so batching,
the query cache, migrations, `readonly` and any in-memory scratch are the ones
you already configured.

## Backends

Each database plugin registers a Caddy module in the `graphql.backends`
namespace (module ID `graphql.backends.<driver>`). caddy-graphql imports
nothing from any database plugin — the dependency flows DB plugin → caddy-graphql
only. Build Caddy with the plugins you want:

```sh
xcaddy build --with github.com/frinknet/caddy-graphql --with github.com/frinknet/caddy-sqlite -tags caddygraphql
```

The adapter file in each DB plugin is gated behind `//go:build caddygraphql`,
so a DB plugin builds and runs standalone without caddy-graphql.

## Cross-database

The same handler serves **SQLite, PostgreSQL, MySQL and MSSQL** unchanged. A
`backends` block names one or more database drivers; the SQL dialect
(placeholders, identifier quoting, JSON aggregation, introspection) is selected
per backend automatically.

```caddyfile
{
    pgsql {
        dsn postgres://user:pass@host:5432/db
    }
}
example.com {
    handle /graphql {
        graphql {
            backends {
                pgsql {
                    database main
                }
            }
            expose   app.notes { reads anonymous user }
        }
    }
}
```

Or the legacy shorthand for a single backend:

```caddyfile
example.com {
    handle /graphql {
        graphql {
            backend  pgsql        # sqlite (default) | pgsql | mysql | mssql
            database main
            expose   app.notes { reads anonymous user }
        }
    }
}
```

### Merging several backends

One endpoint can span engines: repeat entries in the `backends` block and the
tables merge into a single schema. Each root field is routed to the backend it
came from, with that backend's dialect.

```caddyfile
example.com {
	handle /graphql {
		graphql {
			backends {
				sqlite {
					database main
				}
				pgsql {
					database analytics
				}
			}
			role   {http.request.header.X-Hasura-Role}
			expose main.notes      { reads anonymous user }
			expose analytics.events { reads user }
		}
	}
}
```

Relationships are compiled into a single statement, so a relationship must stay
within one backend. A link that crosses backends is stitched in Go: the parent
rows are queried on their backend, the child rows on theirs, and the two are
merged by the relation's column mapping. The field is emitted in the schema and
resolves correctly, but it cannot be used as a `where` filter (no correlated
subquery is possible across pools). Cross-backend data is also read by querying
each root field on its own backend.

Two SQLite clusters merge the same way, each on its own file:

```caddyfile
{
	sqlite {
		database main  { attach app  /var/lib/caddy/app.db  { migrate /srv/www/migrations } }
		database other { attach shop /var/lib/caddy/shop.db { migrate /srv/www/migrations2 } }
	}
}

example.com {
	handle /graphql {
		graphql {
			databases sqlite:main sqlite:other
			expose app.notes  { writes }
			expose shop.authors { writes }
		}
	}
}
```

## Scope

- **One endpoint, one cluster.** `graphql` names a `database` and borrows its
  pool. Nothing is opened twice, so a `readonly` schema stays read-only and a
  write is batched with every other write to that schema.
- **Exposed tables are the whole policy.** A table you do not `expose` is
  invisible, in introspection and at runtime.
- **Types come from the database.** Columns and types come from each engine's
  introspection queries; relationships come from foreign key metadata, both
  directions, plus whatever the policy declares.
- **One statement per query.** A nested selection compiles to a single
  JSON aggregation with correlated subqueries. No N+1.
- **Subscriptions are SSE.** A subscription re-runs when the cluster's
  generation for that schema moves, and streams each result as
  `text/event-stream`.
- **Remote schema stitching.** A `remote <name> <url>` directive merges an
  upstream GraphQL schema's root query fields into the local schema with proper
  types (objects, lists, enums, scalars). Nested selections and arguments are
  forwarded upstream; the result is returned with the correct shape, not as a
  JSON scalar.

## Naming

`graphql` is the handler directive. `backend` is the database driver
(`sqlite`, `pgsql`, `mysql`, `mssql`). `database` is the database name it
serves, `expose` is a table, and `role` is the placeholder that names the
caller.

```caddyfile
{
	sqlite {
		database main {
			attach app /var/lib/caddy/app.db {
				migrate /srv/www/migrations
			}
		}
	}
}

example.com {
	handle /graphql {
		graphql {
			database main
			role     {http.request.header.X-Hasura-Role}
			policy   /srv/www/policy

			expose app.notes {
				reads  anonymous user
				writes user
			}

			expose app.tags
		}
	}
}
```

## Directives

### `graphql`

| Key | Meaning |
|---|---|
| `backend <driver> [<database>]` | the database engine: `sqlite` (default), `pgsql`, `mysql` or `mssql`. Optional database name. |
| `database <name>` | the database to serve (used with `backend`). Required when using legacy shorthand. |
| `role <placeholder>` | resolves to the caller's role. Defaults to `anonymous`. |
| `policy <dir>` | directory of per-table policy files. Optional. |
| `expose <schema.table>` | a table to expose. Repeatable. |
| `action <name> <query\|mutation> "<body>"` | a stored operation. Repeatable. |

### `expose`

| Key | Meaning |
|---|---|
| `reads <role...>` | roles that may query and subscribe. |
| `writes <role...>` | roles that may insert, update and delete. |

A bare `expose app.tags` is **read-only** for every role. Naming `writes` opens
the table for insert, update and delete. In both keys an empty list means every
role, so `writes` with no roles is writes for everyone, and `reads` with no
roles is reads for everyone.

### `action`

| Key | Meaning |
|---|---|
| `roles <role...>` | roles that may call the action. Empty means every role. |

An action is a stored GraphQL operation. Its variables become the action's
arguments and its single root field becomes the action's return type, so the
action returns whatever that root field returns.

```caddyfile
action note query "query note($id: Int!) {
    app_notes(where: {id: {_eq: $id}}) { id body }
}"
```

The body is parsed and validated at provision against the schema of the role
the action names, so a typo fails `caddy validate`. At run time it executes
through **the caller's** schema with the caller's claims, so an action can never
reach a table or column the role cannot already reach. An action whose body
names a root field the caller's role cannot see is left out of that role's
schema entirely.

### `graphql` (template function)

The `graphql` template function runs a GraphQL operation inside a Caddy
`templates` page, so a server-rendered page and the `/graphql` endpoint share
one schema and one set of `.gql` documents.

```caddyfile
handle /page {
    templates {
        extensions {
            graphql
        }
    }
    respond "{{ graphql \"{ app_notes(limit: 10) { id body } }\" }}" 200
}
```

`{{ graphql "<query>" [vars] }}` returns the result's `data` map, so a template
ranges over it directly. `vars` is an optional map of GraphQL variables. The
call runs as the endpoint's configured role against the default (first)
`graphql` block; name a different one with a block:

```caddyfile
extensions {
    graphql {
        backend  sqlite
        database analytics
    }
}
```

A failed operation fails the render (HTTP 500). The function is registered by
this plugin; the `templates` handler must be in the build (it is in the
official image).

## Policy

One file per exposed table, named after it with dots replaced by underscores:
`app.notes` is `notes.yaml` when the table is `app_notes`, or `app_notes.yaml`
for a cross-schema name. A missing file is full access.

```yaml
relationships:
  author:
    table: app.authors
    mapping:
      author_id: id
  comments:
    table: app.comments
    mapping:
      id: note_id
    many: true

fields:
  body_len:
    sql: "SELECT length(:body) FROM app.notes WHERE id = :id"

role:
  anonymous:
    select: [id, body]
  user:
    select: [id, body, author_id]
    insert:
      columns: [body]
    update:
      columns: [body]
      filter:
        author_id: { _eq: x-hasura-user-id }
        status:    { _eq: draft }
    delete:
      filter:
        author_id: { _eq: x-hasura-user-id }

triggers:
  note_created:
    on:
      insert: true
      update: true
    url: http://localhost:9000/hook
    headers:
      X-Token: secret
    filter:
      views: { _gt: 100 }
```

- **`relationships`** declares what the foreign key graph cannot infer. `table`
  is the remote, `mapping` is local column to remote column, and more than one
  pair is a composite link joined with `AND`. `many: true` makes it a list.
- **`fields`** adds a computed column. Its SQL binds every column of the row by
  name, so `:body` and `:author_id` are the row's own values.
- **`role`** is per table. A role with no entry sees nothing. `select` limits
  the columns; `insert`, `update` and `delete` are the writes, each with its own
  `columns` and `filter`.
- **`triggers`** fires a webhook after a successful mutation. `on` selects the
  operations (default all three); `url` is required; `headers` and `filter` are
  optional. The filter is the same per-column grammar a `where` uses, checked
  against the mutated row. Delivery is best-effort and asynchronous: a slow or
  dead hook is logged and never blocks or fails the GraphQL response.
- A bare `x-hasura-*` word in a filter resolves from the request's claims, so a
  filter is per request.

Every table, column and schema a policy names is checked against the live
cluster at provision, so a typo fails `caddy validate`.

## The API

```graphql
query {
  app_notes(limit: 10, distinct_on: [author_id], order_by: { id: desc }) {
    id
    body
    app_authors { name }
    comments { text }
  }
}

mutation {
  insert_app_notes_one(object: { body: "hi" }) { id body }
  update_app_notes(where: { id: { _eq: 1 } }, _set: { body: "x" })
  update_app_notes(where: { id: { _eq: 1 } }, _set: { views: { _inc: 1 } })
  delete_app_notes(where: { id: { _eq: 1 } })
}

subscription {
  app_notes { id body }
}
```

- `app_notes` is `schema_table`; the type is `AppNotes`.
- A view is exposed read-only: it has no mutation fields, whatever `writes`
  says.
- `where` is one comparison per column, flat: `_eq`, `_neq`, `_gt`, `_gte`,
  `_lt`, `_lte`, `_like`, `_in`.
- `distinct_on` collapses the result to the first row per distinct value. It
  uses a window function, so it works on SQLite, PostgreSQL, and MySQL 8+.
- `_set` accepts a plain literal per column, or an operator map:
  `_inc`/`_dec` (numeric), `_append`/`_prepend` (JSON array), `_delete_key`
  (JSON object key). Operators read the column's current value, so a counter
  is bumped without a read-modify-write.
- An action is called like any root field: `{ note(id: 1) { id body } }`.

## Build

This module is a repository of its own, but the `replace` directive points at
`../caddy-relay`, so both the tests and the image build need the parent
directory: `build.sh` builds with the parent as the context and copies both
modules in.

```sh
sh test/unit.sh          # gofmt, vet, unit tests
sh build.sh              # image caddy-graphql:test
sh test/e2e.sh           # end-to-end against that image
```

## Known caveats

1. **A view's dependencies are not tracked.** A subscription on a view watches
   the view's own schema, so it does not move when the underlying table changes.
2. **A computed field costs a statement per row.** It is the one place a
   selection can produce N+1, and only when you ask for the field.
3. **Subscriptions are SSE only.** There is no WebSocket transport.
4. **The role is whatever the placeholder resolves to.** Put an auth handler in
   front; the plugin trusts the header it is told to read.