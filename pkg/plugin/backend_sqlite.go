package plugin

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/caddyserver/caddy/v2"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
	_ "github.com/frinknet/caddy-sqlite"
	sqlitedb "github.com/frinknet/caddy-sqlite/pkg/database"
	sqliteplugin "github.com/frinknet/caddy-sqlite/pkg/plugin"
)

// This is the SQLite adapter. It has no build tag, so it always registers:
// building caddy with caddy-graphql and caddy-sqlite is enough, no tags needed.
// The pgsql and mysql adapters follow the same pattern once their modules are
// in go.mod — each registers itself in init with no tag.

// sqliteSite adapts a caddy-sqlite cluster to Site.
type sqliteSite struct {
	cluster *sqlitedb.Cluster
	canon   func(string) (string, bool)
}

func (s *sqliteSite) Dialect() graphql.Dialect                { return graphql.SQLite }
func (s *sqliteSite) CanonicalSchema(n string) (string, bool) { return s.canon(n) }
func (s *sqliteSite) Anchor() *sql.DB                         { return s.cluster.Anchor() }
func (s *sqliteSite) Runtime() graphql.Runtime                { return &clusterRuntime{cluster: s.cluster} }

// clusterRuntime adapts a caddy-sqlite cluster to the slice the GraphQL engine
// needs: reads, writes and generation counters all run through the cluster.
type clusterRuntime struct {
	cluster *sqlitedb.Cluster
}

func (r *clusterRuntime) Query(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	return r.cluster.QueryCached(ctx, sqlText, args)
}

func (r *clusterRuntime) Write(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*graphql.BatchResult, error) {
	res, err := r.cluster.WriteStmt(ctx, schema, sqlText, args, returnsRows)
	if err != nil {
		return nil, err
	}
	return &graphql.BatchResult{Rows: res.Rows, HasRows: res.HasRows, Affected: res.Affected}, nil
}

func (r *clusterRuntime) GenFor(schema string) uint64 { return r.cluster.GenFor(schema) }

var _ graphql.Runtime = (*clusterRuntime)(nil)

func init() {
	RegisterBackend("sqlite", func(ctx caddy.Context, database string) (Site, error) {
		appIface, err := ctx.App("sqlite")
		if err != nil {
			return nil, err
		}
		engine, ok := appIface.(*sqliteplugin.Engine)
		if !ok {
			return nil, fmt.Errorf("graphql: unexpected sqlite app type %T", appIface)
		}
		site, err := engine.Cluster(database)
		if err != nil {
			return nil, err
		}
		return &sqliteSite{cluster: site.Cluster(), canon: site.CanonicalSchema}, nil
	})
}
