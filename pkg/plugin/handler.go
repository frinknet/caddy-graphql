package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	gql "github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"go.uber.org/zap"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
)

// GraphQL serves one GraphQL endpoint over databases declared by database
// plugins (caddy-sqlite, caddy-pgsql, caddy-mysql, caddy-mssql). It opens no
// connection: reads, writes and subscriptions run through the borrowed
// clusters, so batching, the cache, migrations and readonly stay the backend
// plugins'. Several backends can be merged into one endpoint; the SQL dialect
// is chosen per backend, so one handler serves all engines unchanged.
//
// Backends are configured through Caddy's module namespace
// `graphql.backends.<driver>`. Each DB plugin registers a module in that
// namespace implementing the Backend interface. caddy-graphql imports nothing
// from any DB plugin — the dependency flows DB plugin → caddy-graphql only.
type GraphQL struct {
	// Backends maps a backend driver (e.g. "sqlite", "pgsql") to its module
	// configuration. Loaded through Caddy's graphql.backends namespace.
	Backends caddy.ModuleMap `json:"backends,omitempty" caddy:"namespace=graphql.backends"`

	// Backend is the legacy default backend driver (sqlite if unset).
	Backend string `json:"backend,omitempty"`
	// Database is the legacy default database name.
	Database string `json:"database,omitempty"`

	Role    string           `json:"role,omitempty"`
	Policy  string           `json:"policy,omitempty"`
	Remote  string           `json:"remote,omitempty"`
	Remotes []Remote         `json:"remotes,omitempty"`
	Exposes []graphql.Expose `json:"exposes,omitempty"`
	Actions []graphql.Action `json:"actions,omitempty"`

	backends []Backend // populated in Provision
	engine   *graphql.Engine
	client   *http.Client
	log      *zap.Logger

	// docCache holds parsed and validated GraphQL documents keyed by
	// "query\x00role", so repeated queries skip both the parse and validate
	// steps (gql.Do re-parses and re-validates every call). The schema is
	// fixed after provisioning, so a (query, role) pair's validation result
	// is stable.
	docCache sync.Map
}

// cachedDoc pairs a parsed document with its validation error (nil when valid).
type cachedDoc struct {
	doc    *ast.Document
	valErr error
}

// Remote is a stitched remote schema: its root fields merge into the local one.
type Remote struct {
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
}

func (*GraphQL) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.graphql",
		New: func() caddy.Module { return new(GraphQL) },
	}
}

// ParseGraphQL adapts the `graphql` directive.
func ParseGraphQL(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	m := new(GraphQL)
	if err := m.UnmarshalCaddyfile(h.Dispenser); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *GraphQL) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	for n := d.Nesting(); d.NextBlock(n); {
		switch d.Val() {
		case "backend":
			// Legacy shorthand: backend <driver> [<database>]
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Backend = d.Val()
			if d.NextArg() {
				m.Database = d.Val()
			}
		case "databases":
			// Legacy shorthand: databases <driver:database> ...
			args := d.RemainingArgs()
			if len(args) == 0 {
				return d.ArgErr()
			}
			for _, tok := range args {
				driver, database, ok := strings.Cut(tok, ":")
				if !ok || driver == "" || database == "" {
					return d.Errf("graphql: database %q must be driver:database", tok)
				}
				if m.Backends == nil {
					m.Backends = make(caddy.ModuleMap)
				}
				m.Backends[driver] = json.RawMessage(`{"database":"` + database + `"}`)
			}
		case "database":
			// Legacy shorthand: database <name> (defaults to sqlite driver)
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Database = d.Val()
			if m.Backend == "" {
				m.Backend = "sqlite"
			}
		case "remote":
			if !d.NextArg() {
				return d.ArgErr()
			}
			first := d.Val()
			if d.NextArg() {
				// remote <name> <url>: a stitched remote schema.
				m.Remotes = append(m.Remotes, Remote{Name: first, URL: d.Val()})
			} else {
				// remote <url>: a passthrough proxy.
				m.Remote = first
			}
		case "action":
			if !d.NextArg() {
				return d.ArgErr()
			}
			name := d.Val()
			if !d.NextArg() {
				return d.ArgErr()
			}
			kind := d.Val()
			var query, mutation bool
			switch kind {
			case "query":
				query = true
			case "mutation":
				mutation = true
			default:
				return d.Errf("graphql: action %s must be query or mutation, got %q", name, kind)
			}
			if !d.NextArg() {
				return d.ArgErr()
			}
			a := graphql.Action{Name: name, Query: query, Mutation: mutation, Operation: d.Val()}
			for d.NextBlock(n + 1) {
				switch d.Val() {
				case "roles":
					a.Roles = append(a.Roles, d.RemainingArgs()...)
				default:
					return d.Errf("graphql: unknown action option %q", d.Val())
				}
			}
			m.Actions = append(m.Actions, a)
		case "role":
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Role = d.Val()
		case "policy":
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Policy = d.Val()
		case "expose":
			if !d.NextArg() {
				return d.ArgErr()
			}
			ex := graphql.Expose{Table: d.Val()}
			for d.NextBlock(n + 1) {
				switch d.Val() {
				case "reads":
					ex.Reads = append(ex.Reads, d.RemainingArgs()...)
				case "writes":
					ex.HasWrites = true
					ex.Writes = append(ex.Writes, d.RemainingArgs()...)
				default:
					return d.Errf("graphql: unknown expose option %q", d.Val())
				}
			}
			m.Exposes = append(m.Exposes, ex)
		default:
			return d.Errf("graphql: unknown option %q", d.Val())
		}
	}
	if len(m.Exposes) == 0 && m.Remote == "" {
		return d.Err("graphql: at least one expose is required")
	}
	return nil
}

func (m *GraphQL) Provision(ctx caddy.Context) error {
	m.log = ctx.Logger(m)
	if m.Role == "" {
		m.Role = "anonymous"
	}
	if m.client == nil {
		m.client = &http.Client{Timeout: 30 * time.Second}
	}
	if m.Remote != "" {
		// Remote passthrough: no local engine, the handler proxies upstream.
		return nil
	}
	// Load backends through Caddy's graphql.backends namespace. When backends
	// are declared explicitly in the Caddyfile (the `backends` block), each
	// configured module is loaded with its config. Otherwise the legacy
	// `backend <driver> [<database>]` shorthand synthesizes config for a
	// single backend. Auto-discovery (caddy.GetModules) is only used for
	// explicitly configured backends, since each backend needs a database
	// name and cannot be provisioned with nil config.
	if len(m.Backends) > 0 {
		compiled := caddy.GetModules("graphql.backends")
		configured := make(map[string]json.RawMessage)
		for name, raw := range m.Backends {
			configured[name] = raw
		}

		for _, modInfo := range compiled {
			name := strings.TrimPrefix(string(modInfo.ID), "graphql.backends.")
			raw, isConfigured := configured[name]
			if !isConfigured {
				continue // compiled-in but not configured; skip
			}
			delete(configured, name)

			val, err := ctx.LoadModuleByID(string(modInfo.ID), raw)
			if err != nil {
				return fmt.Errorf("graphql: loading backend %s: %w", name, err)
			}
			b, isBackend := val.(Backend)
			if !isBackend {
				return fmt.Errorf("graphql: backend module %s (%T) does not implement Backend", modInfo.ID, val)
			}
			m.backends = append(m.backends, b)
		}

		// Anything left in configured was requested but not compiled into the binary.
		if len(configured) > 0 {
			names := make([]string, 0, len(configured))
			for name := range configured {
				names = append(names, name)
			}
			sort.Strings(names)
			return fmt.Errorf("graphql: no such backend module(s): %s", strings.Join(names, ", "))
		}
	} else if m.Backend != "" || m.Database != "" {
		// Legacy single backend shorthand: backend <driver> [<database>]
		driver := m.Backend
		if driver == "" {
			driver = "sqlite"
		}
		cfg := map[string]any{}
		if m.Database != "" {
			cfg["database"] = m.Database
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		mod, err := ctx.LoadModuleByID("graphql.backends."+driver, raw)
		if err != nil {
			return fmt.Errorf("graphql: loading legacy backend %q: %w", driver, err)
		}
		b, isBackend := mod.(Backend)
		if !isBackend {
			return fmt.Errorf("graphql: backend module %T does not implement Backend", mod)
		}
		m.backends = append(m.backends, b)
	}

	if len(m.backends) == 0 {
		return fmt.Errorf("graphql: no backends configured; declare at least one in the graphql.backends namespace")
	}

	merged := map[string]*graphql.Table{}
	for i, b := range m.backends {
		d := b.Dialect()

		// Collect the distinct schemas to introspect from the exposed tables
		// this backend declares. An expose naming a schema the backend does not
		// own is left for another source (or caught by the presence check).
		seen := map[string]bool{}
		var schemas []string
		for _, ex := range m.Exposes {
			canonical, ok := b.CanonicalSchema(schemaOf(ex.Table))
			if !ok {
				continue
			}
			if !seen[canonical] {
				seen[canonical] = true
				schemas = append(schemas, canonical)
			}
		}
		if len(schemas) == 0 {
			continue
		}
		tables, err := b.Introspect(ctx, b.Anchor(), schemas)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("%s/%d", d.Name(), i)
		for k, tb := range tables {
			// First backend in the list wins: an expose resolves against each
			// configured database in order, and the first that actually has the
			// table provides it.
			if _, exists := merged[k]; exists {
				continue
			}
			tb.Backend = b
			tb.BackendKey = key
			merged[k] = tb
		}
	}

	policies := map[string]*graphql.TablePolicy{}
	for _, ex := range m.Exposes {
		key := strings.ToLower(ex.Table)
		if _, ok := merged[key]; !ok {
			return fmt.Errorf("graphql: exposed table %q is not in any configured database", ex.Table)
		}
		pol, err := graphql.LoadPolicy(ctx.FileSystems(), m.Policy, ex.Table)
		if err != nil {
			return err
		}
		policies[key] = pol
	}
	m.engine = &graphql.Engine{
		Tables:   merged,
		Policies: policies,
		Exposes:  m.Exposes,
		Actions:  m.Actions,
		Logger:   m.log,
	}
	// Stitched remote schemas: introspect each upstream and merge its root
	// fields and types into the local schema.
	for _, r := range m.Remotes {
		fields, types, err := introspectRemote(ctx, r.URL)
		if err != nil {
			return fmt.Errorf("graphql: remote %s: %w", r.Name, err)
		}
		m.engine.Remotes = append(m.engine.Remotes, graphql.RemoteSource{
			Name: r.Name, URL: r.URL, Client: m.client, Fields: fields, Types: types,
		})
	}
	// Build every role's schema now, so a bad policy fails validation rather
	// than the first request. A stored action body is parsed and validated
	// here too, so a typo fails `caddy validate`.
	for _, ex := range m.Exposes {
		for _, role := range append(append([]string{}, ex.Reads...), ex.Writes...) {
			if _, err := m.engine.Schema(role); err != nil {
				return fmt.Errorf("graphql: role %q: %w", role, err)
			}
		}
	}
	if err := m.engine.Prepare(); err != nil {
		return err
	}
	// Publish the engine so the `graphql` template function can reach it.
	registerEndpoint(backendsKey(m.backends), &endpoint{engine: m.engine, role: m.Role})
	return nil
}

func (m *GraphQL) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	if m.Remote != "" {
		return m.serveRemote(w, r)
	}
	repl, _ := r.Context().Value(caddy.ReplacerCtxKey).(*caddy.Replacer)
	role := m.Role
	if repl != nil {
		role = repl.ReplaceAll(role, "")
	}
	if role == "" {
		role = "anonymous"
	}
	if !m.engine.Known(role) {
		return caddyhttp.Error(http.StatusForbidden, fmt.Errorf("role %q is not configured", role))
	}
	schema, err := m.engine.Schema(role)
	if err != nil {
		return caddyhttp.Error(http.StatusForbidden, fmt.Errorf("role %q: %w", role, err))
	}

	// A WebSocket upgrade is a subscription transport, not a request body: the
	// client sends operations as messages after the handshake.
	if isWebSocketUpgrade(r) {
		return m.serveWS(w, r, schema, role, claims(r))
	}

	var req struct {
		Query         string         `json:"query"`
		Variables     map[string]any `json:"variables"`
		OperationName string         `json:"operationName"`
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return caddyhttp.Error(http.StatusBadRequest, err)
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return caddyhttp.Error(http.StatusBadRequest, err)
	}
	ctx := graphql.WithClaims(r.Context(), claims(r))
	ctx = context.WithValue(ctx, graphql.QueryKey, req.Query)

	if isSubscription(r, req.Query) {
		return m.serveSSE(w, schema, req, ctx)
	}
	doc, err := m.parseAndValidate(req.Query, role, &schema)
	if err != nil {
		return caddyhttp.Error(http.StatusBadRequest, err)
	}
	res := gql.Execute(gql.ExecuteParams{
		Schema:        schema,
		AST:           doc,
		OperationName: req.OperationName,
		Args:          req.Variables,
		Context:       ctx,
	})
	w.Header().Set("Content-Type", "application/json")
	data, err := json.Marshal(res)
	if err != nil {
		return caddyhttp.Error(http.StatusInternalServerError, err)
	}
	_, err = w.Write(data)
	return err
}

type graphQLRequest struct {
	Query         string         `json:"query"`
	Variables     map[string]any `json:"variables"`
	OperationName string         `json:"operationName"`
}

// introspectRemote asks an upstream GraphQL endpoint for its root query fields
// and type definitions, so the local schema can present remote types with
// proper structure instead of a JSON scalar.
func introspectRemote(ctx context.Context, url string) ([]string, map[string]*graphql.RemoteType, error) {
	q := `{ __schema {
		queryType { fields { name type { kind name ofType { kind name ofType { kind name } } } } }
		types { kind name fields(includeDeprecated: true) { name type { kind name ofType { kind name ofType { kind name } } } } }
	} }`
	payload, _ := json.Marshal(map[string]any{"query": q})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Data struct {
			Schema struct {
				QueryType struct {
					Fields []struct {
						Name string   `json:"name"`
						Type *typeRef `json:"type"`
					} `json:"fields"`
				} `json:"queryType"`
				Types []struct {
					Kind   string `json:"kind"`
					Name   string `json:"name"`
					Fields []struct {
						Name string   `json:"name"`
						Type *typeRef `json:"type"`
					} `json:"fields"`
				} `json:"types"`
			} `json:"__schema"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, err
	}
	// Build type map.
	types := map[string]*graphql.RemoteType{}
	for _, t := range out.Data.Schema.Types {
		if strings.HasPrefix(t.Name, "__") {
			continue
		}
		rt := &graphql.RemoteType{Kind: t.Kind}
		for _, f := range t.Fields {
			ref := ""
			if f.Type != nil {
				ref = typeRefString(f.Type.Kind, f.Type.Name, f.Type.OfType)
			}
			rt.Fields = append(rt.Fields, graphql.RemoteField{
				Name: f.Name,
				Type: ref,
			})
		}
		types[t.Name] = rt
	}
	// Collect root field names and their types.
	var names []string
	queryType := types["Query"]
	if queryType != nil {
		for _, f := range queryType.Fields {
			if !strings.HasPrefix(f.Name, "__") {
				names = append(names, f.Name)
			}
		}
	}
	return names, types, nil
}

// typeRef is one node in a GraphQL type reference chain.
type typeRef struct {
	Kind   string   `json:"kind"`
	Name   string   `json:"name"`
	OfType *typeRef `json:"ofType"`
}

// typeRefString renders a type reference as a string like "[User!]!".
func typeRefString(kind, name string, ofType *typeRef) string {
	if kind == "NON_NULL" && ofType != nil {
		return typeRefString(ofType.Kind, ofType.Name, ofType.OfType) + "!"
	}
	if kind == "LIST" && ofType != nil {
		return "[" + typeRefString(ofType.Kind, ofType.Name, ofType.OfType) + "]"
	}
	return name
}

// serveRemote proxies the request to the upstream GraphQL endpoint declared by
// `remote`, forwarding the body and headers and copying the response back. This
// is the passthrough source: a remote schema is reached as-is, not stitched.
func (m *GraphQL) serveRemote(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return caddyhttp.Error(http.StatusBadRequest, err)
	}
	up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, m.Remote, bytes.NewReader(body))
	if err != nil {
		return caddyhttp.Error(http.StatusBadGateway, err)
	}
	up.Header.Set("Content-Type", "application/json")
	if role := r.Header.Get("X-Hasura-Role"); role != "" {
		up.Header.Set("X-Hasura-Role", role)
	}
	resp, err := m.client.Do(up)
	if err != nil {
		return caddyhttp.Error(http.StatusBadGateway, err)
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, err = io.Copy(w, resp.Body)
	return err
}

// serveSSE streams a subscription as Server-Sent Events, one frame per result.
func (m *GraphQL) serveSSE(w http.ResponseWriter, schema gql.Schema, req graphQLRequest, ctx context.Context) error {
	// Caddy's writer does not implement http.Flusher directly; the response
	// controller reaches the underlying one.
	ctrl := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	events := gql.Subscribe(gql.Params{
		Schema:         schema,
		RequestString:  req.Query,
		VariableValues: req.Variables,
		OperationName:  req.OperationName,
		Context:        ctx,
	})
	for res := range events {
		payload, err := json.Marshal(res)
		if err != nil {
			return caddyhttp.Error(http.StatusInternalServerError, err)
		}
		fmt.Fprintf(w, "event: next\ndata: %s\n\n", payload)
		ctrl.Flush()
	}
	fmt.Fprint(w, "event: complete\ndata: {}\n\n")
	ctrl.Flush()
	return nil
}

// isSubscription reports whether a request is a subscription, by operation or
// by the client's Accept header.
func isSubscription(r *http.Request, query string) bool {
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(query), "subscription")
}

// claims collects X-Hasura-* headers from the request for use in GraphQL
// role resolution and policy evaluation. Directly access known headers for
// efficiency instead of iterating all headers on every request.
func claims(r *http.Request) map[string]any {
	out := map[string]any{}
	// Directly access known headers set by fronting auth handlers
	if v := r.Header.Get("X-Hasura-Role"); v != "" {
		out["x-graphql-role"] = v
	}
	if v := r.Header.Get("X-Hasura-User-Id"); v != "" {
		out["x-graphql-user-id"] = v
	}
	if v := r.Header.Get("X-Hasura-Group-Role"); v != "" {
		out["x-graphql-group-role"] = v
	}
	if v := r.Header.Get("X-Hasura-Group-Id"); v != "" {
		out["x-graphql-group-id"] = v
	}
	if v := r.Header.Get("X-Hasura-Allowed-Role"); v != "" {
		out["x-graphql-allowed-role"] = v
	}
	if v := r.Header.Get("X-Hasura-Allowed-Group"); v != "" {
		out["x-graphql-allowed-group"] = v
	}
	if v := r.Header.Get("X-Hasura-Is-Admin"); v != "" {
		out["x-graphql-is-admin"] = v
	}
	// Dynamically collect any other X-Hasura-* headers not explicitly listed
	for name, vals := range r.Header {
		if strings.HasPrefix(name, "X-Hasura-") && len(vals) > 0 {
			k := strings.ToLower(name)
			if _, ok := out[k]; !ok {
				out[k] = vals[0]
			}
		}
	}
	return out
}

// parseAndValidate parses and validates a query once per (query, role) pair,
// caching the result so repeated requests skip both steps. The schema is fixed
// after provisioning, so validation is stable for a given role.
func (m *GraphQL) parseAndValidate(query, role string, schema *gql.Schema) (*ast.Document, error) {
	key := query + "\x00" + role
	if c, ok := m.docCache.Load(key); ok {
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
	m.docCache.Store(key, &cachedDoc{doc: doc, valErr: valErr})
	if valErr != nil {
		return nil, valErr
	}
	return doc, nil
}

// schemaOf splits `schema.table` into the schema half.
func schemaOf(table string) string {
	if i := strings.IndexByte(table, '.'); i >= 0 {
		return table[:i]
	}
	return table
}

// backendsKey returns a stable registry key for the merged engine, derived
// from the loaded backends' dialect names so the template function can look
// it up.
func backendsKey(backends []Backend) string {
	keys := make([]string, 0, len(backends))
	for _, b := range backends {
		keys = append(keys, b.Dialect().Name())
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

var (
	_ caddy.Provisioner           = (*GraphQL)(nil)
	_ caddyhttp.MiddlewareHandler = (*GraphQL)(nil)
	_ caddyfile.Unmarshaler       = (*GraphQL)(nil)
)
