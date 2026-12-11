package plugin

import (
	"context"
	"database/sql"

	"github.com/caddyserver/caddy/v2"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
)

// Backend is the contract each database plugin implements so caddy-graphql
// can borrow its pool without importing any database driver. Each DB plugin
// registers a Caddy module in the graphql.backends namespace (e.g.
// graphql.backends.sqlite) that implements this interface. Loading happens
// through Caddy's own ctx.LoadModule with a namespace — no custom registry,
// no init() ordering hacks, no build tags.
type Backend interface {
	// Dialect is the SQL dialect the engine compiles for.
	Dialect() graphql.Dialect
	// CanonicalSchema resolves a schema name to its declared spelling.
	CanonicalSchema(name string) (string, bool)
	// Anchor is the borrowed pool, for introspection.
	Anchor() *sql.DB
	// Introspect returns the tables, views, columns and foreign keys of the
	// named schemas, keyed by lowercased "schema.table". Each DB plugin owns
	// its own catalog SQL so caddy-graphql never changes when a new adapter
	// is added.
	Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*graphql.Table, error)
	// Runtime is the read/write surface the engine runs statements through.
	Runtime() graphql.Runtime
}

// Borrower is a caddy.Context-aware constructor for a Backend. Each DB
// plugin's module Provision stores its config and returns a Backend from a
// constructor like this.
type Borrower func(ctx caddy.Context) (Backend, error)
