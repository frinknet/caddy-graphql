package plugin

import (
	"context"
	"fmt"
	"sync"
	"text/template"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	gql "github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
)

// endpoint is one provisioned GraphQL engine and the role a template call runs
// as. The graphql handler registers it; the `graphql` template function looks
// it up by backend/database (or the sole default) at render time.
type endpoint struct {
	engine *graphql.Engine
	role   string
}

var (
	endpointMu      sync.RWMutex
	endpoints       = map[string]*endpoint{}
	defaultEndpoint *endpoint
)

// endpointKey is the registry key for a backend/database pair.
func endpointKey(backend, database string) string {
	if backend == "" {
		backend = "sqlite"
	}
	return backend + "/" + database
}

// registerEndpoint records a provisioned engine so the template function can
// reach it. The first one registered is the default for a template function
// that names no backend/database.
func registerEndpoint(key string, ep *endpoint) {
	endpointMu.Lock()
	defer endpointMu.Unlock()
	endpoints[key] = ep
	if defaultEndpoint == nil {
		defaultEndpoint = ep
	}
}

// lookupEndpoint returns the engine for a backend/database key, or the default
// when key is empty.
func lookupEndpoint(key string) (*endpoint, bool) {
	endpointMu.RLock()
	defer endpointMu.RUnlock()
	if key == "" {
		return defaultEndpoint, defaultEndpoint != nil
	}
	ep, ok := endpoints[key]
	return ep, ok
}

// TemplateFuncs is the `graphql` template function: `{{ graphql "<query>" [vars] }}`
// runs a GraphQL operation against the provisioned endpoint and returns its
// data, so a page can render query results server-side from the same schema the
// /graphql endpoint serves. It is wired into a site with
// `templates { extensions graphql }`.
type TemplateFuncs struct {
	Backend  string `json:"backend,omitempty"`
	Database string `json:"database,omitempty"`

	key string

	// docCache holds parsed and validated GraphQL documents keyed by
	// "query\x00role", so repeated template renders skip both steps.
	docCache sync.Map
}

func (*TemplateFuncs) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.templates.functions.graphql",
		New: func() caddy.Module { return new(TemplateFuncs) },
	}
}

// Provision resolves the engine key. The engine itself is looked up lazily at
// render time, because the graphql handler may provision after this module.
func (t *TemplateFuncs) Provision(ctx caddy.Context) error {
	t.key = endpointKey(t.Backend, t.Database)
	return nil
}

// UnmarshalCaddyfile accepts an optional block naming the target endpoint:
//
//	extensions {
//		graphql {
//			backend  sqlite
//			database main
//		}
//	}
//
// With no block the function uses the default (first) graphql endpoint.
func (t *TemplateFuncs) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	for d.NextBlock(0) {
		switch d.Val() {
		case "backend":
			if !d.NextArg() {
				return d.ArgErr()
			}
			t.Backend = d.Val()
		case "database":
			if !d.NextArg() {
				return d.ArgErr()
			}
			t.Database = d.Val()
		default:
			return d.Errf("graphql: unknown template option %q", d.Val())
		}
	}
	return nil
}

// CustomTemplateFunctions exposes `graphql` to every template this module is
// wired into.
func (t *TemplateFuncs) CustomTemplateFunctions() template.FuncMap {
	return template.FuncMap{"graphql": t.funcGraphql}
}

// funcGraphql runs query (a GraphQL operation string) with optional variables
// and returns the result's data map. A failed operation returns an error, which
// the templates handler turns into a 500.
func (t *TemplateFuncs) funcGraphql(query string, vars ...any) (any, error) {
	ep, ok := lookupEndpoint(t.key)
	if !ok {
		return nil, fmt.Errorf("graphql: no graphql endpoint configured for %q", t.key)
	}
	schema, err := ep.engine.Schema(ep.role)
	if err != nil {
		return nil, err
	}
	var variableValues map[string]any
	if len(vars) > 0 {
		variableValues, _ = vars[0].(map[string]any)
	}
	doc, err := t.parseAndValidate(query, ep.role, &schema)
	if err != nil {
		return nil, err
	}
	res := gql.Execute(gql.ExecuteParams{
		Schema:       schema,
		AST:          doc,
		Args:         variableValues,
		Context:      context.Background(),
	})
	if len(res.Errors) > 0 {
		return nil, res.Errors[0]
	}
	return res.Data, nil
}

// parseAndValidate parses and validates a query once per (query, role) pair,
// caching the result so repeated template renders skip both steps.
func (t *TemplateFuncs) parseAndValidate(query, role string, schema *gql.Schema) (*ast.Document, error) {
	key := query + "\x00" + role
	if c, ok := t.docCache.Load(key); ok {
		cd := c.(*cachedDoc)
		if cd.valErr != nil {
			return nil, cd.valErr
		}
		return cd.doc, nil
	}
	doc, err := parser.Parse(parser.ParseParams{Source: query})
	if err != nil {
		return nil, err
	}
	vr := gql.ValidateDocument(schema, doc, nil)
	var valErr error
	if !vr.IsValid {
		valErr = fmt.Errorf("graphql: %v", vr.Errors)
	}
	t.docCache.Store(key, &cachedDoc{doc: doc, valErr: valErr})
	if valErr != nil {
		return nil, valErr
	}
	return doc, nil
}

var (
	_ caddy.Provisioner     = (*TemplateFuncs)(nil)
	_ caddyfile.Unmarshaler = (*TemplateFuncs)(nil)
	_ caddy.Module          = (*TemplateFuncs)(nil)
)
