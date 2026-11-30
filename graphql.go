// Package caddygraphqlsqlite registers the graphql handler, which serves a
// GraphQL endpoint over databases declared by a database plugin (caddy-sqlite,
// caddy-pgsql or caddy-mysql).
package caddygraphqlsqlite

import (
	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"

	"github.com/frinknet/caddy-graphql/pkg/plugin"
)

func init() {
	caddy.RegisterModule(new(plugin.GraphQL))
	caddy.RegisterModule(new(plugin.TemplateFuncs))
	httpcaddyfile.RegisterHandlerDirective("graphql", plugin.ParseGraphQL)
	httpcaddyfile.RegisterDirectiveOrder("graphql", "before", "respond")
}

var _ caddy.Module = (*plugin.GraphQL)(nil)
