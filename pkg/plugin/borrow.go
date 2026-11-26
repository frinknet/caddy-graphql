package plugin

import (
	"database/sql"
	"fmt"
	"sync"

	"github.com/caddyserver/caddy/v2"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
)

// Site is the database the GraphQL engine runs against, abstracted behind an
// interface so one handler serves SQLite, PostgreSQL and MySQL unchanged. A
// backend plugin registers a borrower for its Caddy app name; the handler picks
// one by the `backend` directive and never imports the engine packages
// directly.
type Site interface {
	// Dialect is the SQL dialect the engine compiles for.
	Dialect() graphql.Dialect
	// CanonicalSchema resolves a schema name to its declared spelling.
	CanonicalSchema(name string) (string, bool)
	// Anchor is the borrowed pool, for introspection.
	Anchor() *sql.DB
	// Runtime is the read/write surface the engine runs statements through.
	Runtime() graphql.Runtime
}

// borrower opens a Site from a Caddy app of the backend's type and the named
// database (cluster).
type borrower func(ctx caddy.Context, database string) (Site, error)

var (
	borrowMu  sync.RWMutex
	borrowers = map[string]borrower{}
)

// RegisterBackend makes a backend available to the graphql handler under its
// Caddy app name ("sqlite", "pgsql", "mysql"). A backend plugin, or a small
// adapter beside it, calls this in init. Registering the same name twice panics,
// the way Caddy's own module registry does.
func RegisterBackend(appName string, fn borrower) {
	borrowMu.Lock()
	defer borrowMu.Unlock()
	if _, dup := borrowers[appName]; dup {
		panic("graphql: backend already registered: " + appName)
	}
	borrowers[appName] = fn
}

func borrow(ctx caddy.Context, backend, database string) (Site, error) {
	borrowMu.RLock()
	fn := borrowers[backend]
	borrowMu.RUnlock()
	if fn == nil {
		return nil, fmt.Errorf("graphql: no backend registered for %q", backend)
	}
	return fn(ctx, database)
}
