package graphql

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

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"go.uber.org/zap"
)

// BatchResult is the outcome of one write, backend-agnostic. A backend adapts
// its own result type to this so the engine depends on no database driver.
type BatchResult struct {
	Rows     []map[string]any
	HasRows  bool
	Affected int64
}

// Runtime is the slice of a database the GraphQL engine needs. A backend adapts
// its cluster to this, so the engine never opens a connection and depends on no
// driver.
type Runtime interface {
	Query(ctx context.Context, sqlText string, args []any) ([]map[string]any, error)
	Write(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*BatchResult, error)
	GenFor(schema string) uint64
	// Watch returns a channel that is signaled whenever GenFor(schema) changes,
	// regardless of write source. caddy-graphql uses it to wake subscription
	// loops instead of polling. The backend must signal on every invalidation,
	// including writes from direct SQL, bulk imports, cron jobs, and other
	// clients. Signals may be coalesced; GenFor is the source of truth.
	Watch(schema string) <-chan struct{}
}

// Backend is one borrowed database: the dialect its SQL is written in and the
// runtime statements run through. A single graphql endpoint can merge several
// backends (sqlite + pgsql + mysql); each table remembers the backend it came
// from, so a query routes to the right engine and dialect.
type Backend interface {
	Dialect() Dialect
	Runtime() Runtime
}

// Action is one stored GraphQL operation named in the Caddyfile. Its variables
// become the action field's arguments and the operation's root field type
// becomes the field's type, so the action returns whatever that root field
// returns. The body runs through the same schema with the caller's claims, so
// an action can never reach a table or column the role cannot already reach.
type Action struct {
	Name      string
	Query     bool
	Mutation  bool
	Operation string
	Roles     []string
}

// RemoteSource is a stitched remote GraphQL schema: its root query fields are
// merged into the local schema and resolved by forwarding to the upstream.
// Types maps a type name to its kind and fields, so the local schema can
// present the remote's types with proper structure instead of a JSON scalar.
type RemoteSource struct {
	Name   string
	URL    string
	Client *http.Client
	Fields []string
	Types  map[string]*RemoteType
}

// RemoteType describes one type from a remote schema: its kind (OBJECT,
// SCALAR, ENUM, etc.) and, for object types, its fields.
type RemoteType struct {
	Kind   string
	Fields []RemoteField
}

// RemoteField is one field of a remote object type.
type RemoteField struct {
	Name string
	Type string // the type name, possibly wrapped in [] or !
}

// backend bundles a dialect and a runtime into a Backend.
type backend struct {
	d Dialect
	r Runtime
}

func (b backend) Dialect() Dialect { return b.d }
func (b backend) Runtime() Runtime { return b.r }

// pollInterval is how often a subscription looks for a new generation. The
// cluster bumps a counter on every commit, so this is a cheap read of an
// atomic, not a query.
const pollInterval = 200 * time.Millisecond

// claimsKey carries the request's claims through the context.
type claimsKeyType struct{}

var claimsKey = claimsKeyType{}

// queryKey carries the raw GraphQL query string through the request context,
// so resolvers can cache compiled SQL statements by (query, role) instead of
// recompiling them on every request.
type queryKeyType struct{}

// QueryKey is exported so the handler can stash the request's query in the
// context before execution.
var QueryKey = queryKeyType{}

func timeAfter(d time.Duration) <-chan time.Time { return time.After(d) }

// Expose is one `expose` block: the table and the roles that may read and
// write it. A role in neither list sees nothing.
type Expose struct {
	Table string
	Reads []string
	// Writes is nil unless the block names `writes`: a bare expose is
	// read-only, and `writes` with no roles is writes for every role.
	Writes    []string
	HasWrites bool
}

// Engine builds one GraphQL schema per role and runs the statements behind it.
type Engine struct {
	Runtime  Runtime
	Dialect  Dialect
	Tables   map[string]*Table
	Policies map[string]*TablePolicy
	Exposes  []Expose
	Remotes  []RemoteSource
	Actions  []Action

	// Logger receives best-effort diagnostics (a failed event trigger). Nil
	// disables logging; the plugin sets it from the Caddy context.
	Logger *zap.Logger

	mu      sync.Mutex
	schemas sync.Map

	// actionDocs holds each action's parsed document, keyed by action name.
	// Built once in prepare, read by every role's schema build.
	actionDocs map[string]*actionDoc

	// Per-build caches so a table's Where/Order input type is one instance
	// within a role's schema (graphql-go requires unique type names).
	whereCache     map[string]*graphql.InputObject
	orderCache     map[string]*graphql.InputObject
	setCache       map[string]*graphql.InputObject
	setScalarCache map[string]*graphql.Scalar
	aggCache       map[string]*graphql.Object
	enumCache      map[string]*graphql.Enum

	// StmtCache holds compiled SQL statements keyed by "query\x00role", so a
	// repeated query skips CompileSelect entirely (the app-layer equivalent of
	// a prepared statement). The schema is fixed after provisioning, so a
	// (query, role) pair's compiled statement is stable.
	StmtCache sync.Map
}

// compiledStmt pairs a compiled SQL statement with the function that rebinds
// per-request argument values (where filters, limit, offset) in placeholder
// order, so the same statement can be re-executed with new variables.
type compiledStmt struct {
	sql  string
	bind func(claims map[string]any, args *[]any)
}

func (e *Engine) dialect() Dialect {
	if e.Dialect == nil {
		return SQLite
	}
	return e.Dialect
}

// defaultBackend is the engine-wide backend used when a table has none of its
// own (single-backend setups and tests).
func (e *Engine) defaultBackend() Backend {
	return backend{d: e.dialect(), r: e.Runtime}
}

// backendFor returns the backend a table's statements run through. A table
// carries the backend it was introspected from; a table with none of its own
// belongs to the engine's default one, which is what a single-backend engine
// and every test are.
func (e *Engine) backendFor(t *Table) Backend {
	if t != nil && t.Backend != nil {
		return t.Backend
	}
	return e.defaultBackend()
}

// sameBackend reports whether two tables live on the same backend, so a
// relationship between them can be compiled into one statement.
func (e *Engine) sameBackend(a, b *Table) bool {
	return e.backendKey(a) == e.backendKey(b)
}

func (e *Engine) backendKey(t *Table) string {
	if t != nil {
		return t.BackendKey
	}
	return ""
}

// Schema returns the schema for a role, building it on first use.
func (e *Engine) Schema(role string) (graphql.Schema, error) {
	if s, ok := e.schemas.Load(role); ok {
		return s.(graphql.Schema), nil
	}
	s, err := e.build(role)
	if err != nil {
		return graphql.Schema{}, err
	}
	e.schemas.Store(role, s)
	return s, nil
}

// Prepare parses and validates every declared action once. A typo in a stored
// operation therefore fails `caddy validate` rather than the first request. It
// is idempotent.
func (e *Engine) Prepare() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.prepare()
}

// prepare is Prepare with the lock held. build calls it so the probe schema it
// validates action bodies against is itself complete.
func (e *Engine) prepare() error {
	if e.actionDocs != nil {
		return nil
	}
	e.actionDocs = map[string]*actionDoc{}
	if len(e.Actions) == 0 {
		return nil
	}
	// Every role an action names, plus the unfiltered probe role, so a body is
	// checked against the schema it will actually run in.
	roles := []string{""}
	for _, a := range e.Actions {
		roles = append(roles, a.Roles...)
	}
	// A probe is built with the in-flight marker set so it does not re-enter
	// prepare, and it carries no action fields: an action whose body names
	// another action would otherwise recurse. The probe's types are throwaway,
	// so buildSchema gives each one a private type cache.
	probes := map[string]graphql.Schema{}
	for _, role := range roles {
		if _, seen := probes[role]; seen {
			continue
		}
		s, err := e.buildSchema(role, true)
		if err != nil {
			return err
		}
		probes[role] = s
	}
	docs := map[string]*actionDoc{}
	for _, a := range e.Actions {
		probe := probes[""]
		if len(a.Roles) > 0 {
			probe = probes[a.Roles[0]]
		}
		doc, err := e.prepareAction(probe, a)
		if err != nil {
			return fmt.Errorf("graphql: action %s: %w", a.Name, err)
		}
		docs[a.Name] = doc
	}
	e.actionDocs = docs
	return nil
}

// actionDoc is one action's stored operation, parsed and validated once. The
// root field is not kept: its type belongs to the throwaway probe schema, and a
// live schema may not reuse another schema's type instances. The action's type
// is recovered from the role's own schema at build time, by name.
type actionDoc struct {
	op   *ast.OperationDefinition
	root string
	args graphql.FieldConfigArgument
	// defaults are the argument values fixed when the operation was stored:
	// every root-field argument the operation passes a literal to. A variable
	// is absent, so it stays caller-supplied.
	defaults map[string]any
}

// prepareAction parses one stored operation and validates it against the probe
// schema, so a bad body fails at provision. The operation must have exactly one
// root field: that field's type is the action's type.
func (e *Engine) prepareAction(probe graphql.Schema, a Action) (*actionDoc, error) {
	doc, err := parser.Parse(parser.ParseParams{Source: a.Operation})
	if err != nil {
		return nil, err
	}
	var op *ast.OperationDefinition
	for _, def := range doc.Definitions {
		if o, ok := def.(*ast.OperationDefinition); ok {
			if op != nil {
				return nil, fmt.Errorf("operation must hold exactly one definition")
			}
			op = o
		}
	}
	if op == nil {
		return nil, fmt.Errorf("operation has no operation definition")
	}
	if vr := graphql.ValidateDocument(&probe, doc, graphql.SpecifiedRules); len(vr.Errors) > 0 {
		return nil, vr.Errors[0]
	}
	if op.SelectionSet == nil || len(op.SelectionSet.Selections) != 1 {
		return nil, fmt.Errorf("operation must select exactly one root field")
	}
	root, ok := op.SelectionSet.Selections[0].(*ast.Field)
	if !ok {
		return nil, fmt.Errorf("operation must select exactly one root field")
	}
	var parent graphql.Type = probe.QueryType()
	if op.Operation == ast.OperationTypeMutation {
		parent = probe.MutationType()
	}
	if parent == nil {
		return nil, fmt.Errorf("mutation root is not available to this role")
	}
	field := parent.(*graphql.Object).Fields()[root.Name.Value]
	if field == nil {
		return nil, fmt.Errorf("unknown root field %q", root.Name.Value)
	}
	args, err := actionArgs(probe, field, op.VariableDefinitions)
	if err != nil {
		return nil, err
	}
	return &actionDoc{op: op, root: root.Name.Value, args: args, defaults: actionDefaults(field, root)}, nil
}

// actionArgs builds the action field's argument list from the operation's
// variable definitions. A variable takes the type of the root field argument it
// is passed to, so the caller's value arrives already coerced into the shape
// the root field expects instead of a raw map.
func actionArgs(probe graphql.Schema, field *graphql.FieldDefinition, vars []*ast.VariableDefinition) (graphql.FieldConfigArgument, error) {
	byName := map[string]*graphql.Argument{}
	for _, arg := range field.Args {
		byName[arg.Name()] = arg
	}
	out := graphql.FieldConfigArgument{}
	for _, v := range vars {
		if v == nil || v.Variable == nil || v.Variable.Name == nil {
			continue
		}
		name := v.Variable.Name.Value
		if target, ok := byName[name]; ok {
			out[name] = &graphql.ArgumentConfig{Type: target.Type}
			continue
		}
		// A variable the root field does not take is used further in, where the
		// operation's own variable values resolve it.
		t, err := InputFromAST(probe, v.Type)
		if err != nil {
			return nil, err
		}
		out[name] = &graphql.ArgumentConfig{Type: t}
	}
	return out, nil
}

// actionDefaults collects the root-field arguments the operation fixes with a
// literal. They are bound into the stored body at run time, so the caller only
// supplies the variables.
func actionDefaults(field *graphql.FieldDefinition, root *ast.Field) map[string]any {
	if len(root.Arguments) == 0 {
		return nil
	}
	out := map[string]any{}
	for _, a := range root.Arguments {
		if a.Name == nil {
			continue
		}
		if _, isVar := a.Value.(*ast.Variable); isVar {
			continue
		}
		var def *graphql.Argument
		for _, arg := range field.Args {
			if arg.Name() == a.Name.Value {
				def = arg
				break
			}
		}
		if def == nil {
			continue
		}
		out[a.Name.Value] = ValueFromAST(a.Value, def.Type)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// actionField builds one action's root field. Its type is the type the role's
// own schema gives the operation's root field, looked up by name: reusing the
// probe's instance would put two types of one name in the schema. A root field
// the role cannot see is an error, and the action is left out of that role's
// schema.
func (e *Engine) actionField(role string, a Action, doc *actionDoc, queryFields, mutFields graphql.Fields) (*graphql.Field, error) {
	fields := queryFields
	if a.Mutation {
		fields = mutFields
	}
	src := fields[doc.root]
	if src == nil || src.Type == nil {
		return nil, fmt.Errorf("graphql: action %s: root field %q is not available to role %q", a.Name, doc.root, role)
	}
	return &graphql.Field{
		Type:      src.Type,
		Args:      doc.args,
		Resolve:   e.actionResolver(a, doc),
		Subscribe: e.actionSubscribe(a, doc),
	}, nil
}

// actionResolver runs the stored operation through the schema of the role the
// request resolved to, not the role the action was declared for. Because it is
// that role's own schema, an action can reach nothing the caller cannot already
// reach. The action's arguments ride in as the operation's variables, with the
// arguments the body fixed by literal layered underneath.
func (e *Engine) actionResolver(a Action, doc *actionDoc) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		if p.Context == nil {
			p.Context = context.Background()
		}
		role, _ := claims(p.Context)["x-graphql-role"].(string)
		schema, err := e.Schema(role)
		if err != nil {
			return nil, err
		}
		vars := map[string]any{}
		for k, v := range doc.defaults {
			vars[k] = v
		}
		for k, v := range p.Args {
			if v != nil {
				vars[k] = v
			}
		}
		res := gqlDo(schema, a.Operation, vars, p.Context)
		if len(res.Errors) > 0 {
			return nil, res.Errors[0]
		}
		data, _ := res.Data.(map[string]any)
		if data == nil {
			return nil, nil
		}
		return data[rootFieldName(doc)], nil
	}
}

// actionSubscribe serves an action as a subscription when its operation is a
// query: the stored body is re-run whenever the generation moves.
func (e *Engine) actionSubscribe(a Action, doc *actionDoc) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		if p.Context == nil {
			p.Context = context.Background()
		}
		out := make(chan any, 1)
		run := e.actionResolver(a, doc)
		rt := e.Runtime
		var gen func(string) uint64
		if rt != nil {
			gen = rt.GenFor
		}
		go func() {
			defer close(out)
			if v, err := run(p); err == nil {
				out <- v
			}
			var last uint64
			if gen != nil {
				last = gen("")
			}
			for {
				select {
				case <-p.Context.Done():
					return
				case <-timeAfter(pollInterval):
				}
				if gen == nil {
					return
				}
				next := gen("")
				if next == last {
					continue
				}
				last = next
				if v, err := run(p); err == nil {
					out <- v
				}
			}
		}()
		return out, nil
	}
}

// rootFieldName names the single root field an action's operation selects.
func rootFieldName(doc *actionDoc) string {
	if doc == nil || doc.op == nil || doc.op.SelectionSet == nil {
		return ""
	}
	if f, ok := doc.op.SelectionSet.Selections[0].(*ast.Field); ok {
		return f.Name.Value
	}
	return ""
}

// gqlDo is the executor entry point, indirected so the engine file keeps a
// single import for it.
func gqlDo(schema graphql.Schema, query string, vars map[string]any, ctx context.Context) *graphql.Result {
	return graphql.Do(graphql.Params{
		Schema:         schema,
		RequestString:  query,
		VariableValues: vars,
		Context:        ctx,
	})
}

// policyOrFull treats a missing policy file as full access, so a table with no
// file is not silently invisible.
func policyOrFull(p *TablePolicy) *TablePolicy {
	if p == nil {
		return &TablePolicy{}
	}
	return p
}

// Known reports whether a role is named by any expose block.
func (e *Engine) Known(role string) bool {
	for _, x := range e.Exposes {
		// An empty reads list is every role; an empty writes list is every
		// role only when the block actually names `writes`.
		if len(x.Reads) == 0 || (x.HasWrites && len(x.Writes) == 0) {
			return true
		}
		for _, r := range x.Reads {
			if r == role {
				return true
			}
		}
		for _, r := range x.Writes {
			if r == role {
				return true
			}
		}
	}
	return false
}

// canRead reports whether a role may read a table.
func (e *Engine) canRead(role, table string) bool {
	return e.roleAllowed(role, table, false)
}

// canWrite reports whether a role may write a table.
func (e *Engine) canWrite(role, table string) bool {
	return e.roleAllowed(role, table, true)
}

// roleAllowed answers the shared question behind canRead and canWrite. An
// empty role is the unfiltered probe an action body is validated against: it
// sees every table, so a stored operation is checked once against the whole
// schema rather than against whichever role happens to be named first.
func (e *Engine) roleAllowed(role, table string, write bool) bool {
	for _, x := range e.Exposes {
		if !strings.EqualFold(x.Table, table) {
			continue
		}
		// No roles listed means every role, and the unfiltered probe role is
		// every role by definition.
		roles := x.Reads
		if write {
			if !x.HasWrites {
				continue
			}
			roles = x.Writes
		}
		if role == "" || len(roles) == 0 {
			return true
		}
		for _, r := range roles {
			if r == role {
				return true
			}
		}
	}
	return false
}

func (e *Engine) build(role string) (graphql.Schema, error) {
	return e.buildSchema(role, false)
}

// buildSchema builds one role's schema. building marks a probe: a schema built
// only to validate stored operations against, which neither prepares actions
// nor carries action fields of its own.
func (e *Engine) buildSchema(role string, building bool) (graphql.Schema, error) {
	e.whereCache = map[string]*graphql.InputObject{}
	e.orderCache = map[string]*graphql.InputObject{}
	e.setCache = map[string]*graphql.InputObject{}
	e.setScalarCache = map[string]*graphql.Scalar{}
	e.aggCache = map[string]*graphql.Object{}
	e.enumCache = map[string]*graphql.Enum{}
	queryFields := graphql.Fields{}
	subFields := graphql.Fields{}
	mutFields := graphql.Fields{}
	objects := map[string]*graphql.Object{}

	for _, x := range e.Exposes {
		t, ok := e.Tables[strings.ToLower(x.Table)]
		if !ok {
			return graphql.Schema{}, fmt.Errorf("graphql: exposed table %q is not in the database", x.Table)
		}
		pol := e.Policies[strings.ToLower(x.Table)]
		read := e.canRead(role, x.Table)
		write := e.canWrite(role, x.Table) && !t.View

		obj := e.buildObject(t, pol, role, objects)
		if obj == nil {
			continue
		}
		name := fieldName(t)
		if read {
			args := listArgs(e.orderInput(t, policyOrFull(pol).role(role)))
			args["where"] = &graphql.ArgumentConfig{Type: e.whereInput(t, policyOrFull(pol).role(role))}
			queryFields[name] = &graphql.Field{
				Type:    graphql.NewList(obj),
				Args:    args,
				Resolve: e.selectResolver(t, pol, role),
			}
			subFields[name] = &graphql.Field{
				Type:      graphql.NewList(obj),
				Args:      queryFields[name].Args,
				Resolve:   e.selectResolver(t, pol, role),
				Subscribe: e.subscribeResolver(t, pol, role),
			}
			queryFields[name+"_aggregate"] = &graphql.Field{
				Type:    e.aggregateType(t, policyOrFull(pol).role(role)),
				Args:    graphql.FieldConfigArgument{"where": &graphql.ArgumentConfig{Type: e.whereInput(t, policyOrFull(pol).role(role))}},
				Resolve: e.aggregateResolver(t, role),
			}
			subFields[name+"_stream"] = &graphql.Field{
				Type: graphql.NewList(obj),
				Args: graphql.FieldConfigArgument{
					"cursor":     &graphql.ArgumentConfig{Type: graphql.String},
					"batch_size": &graphql.ArgumentConfig{Type: graphql.Int},
					"where":      &graphql.ArgumentConfig{Type: e.whereInput(t, policyOrFull(pol).role(role))},
				},
				Resolve:   e.selectResolver(t, pol, role),
				Subscribe: e.streamResolver(t, pol, role),
			}
		}
		if write {
			e.addMutations(mutFields, t, pol, role, obj)
		}
	}
	// Stitched remote schemas: each remote's root fields join the query root,
	// namespaced by the remote name, and resolve by forwarding upstream. The
	// return type is built from the remote's own type info, so nested
	// selections and arguments are properly typed.
	remoteTypes := map[string]graphql.Output{}
	for _, r := range e.Remotes {
		for _, f := range r.Fields {
			t := e.remoteFieldType(r, f, remoteTypes)
			queryFields[r.Name+"_"+f] = &graphql.Field{
				Type:    t,
				Resolve: e.remoteResolver(r, f),
			}
		}
	}
	// Stored operations are validated against a complete schema, so build the
	// probes once here. building marks such a probe, which must not prepare
	// again.
	if !building {
		if err := e.prepare(); err != nil {
			return graphql.Schema{}, err
		}
	}
	// Stored operations: an action field returns whatever the operation's root
	// field returns, and runs with the caller's claims. A probe is never handed
	// out, so only a real role's schema carries action fields.
	if !building {
		for _, a := range e.Actions {
			doc, ok := e.actionDocs[a.Name]
			if !ok {
				continue
			}
			f, err := e.actionField(role, a, doc, queryFields, mutFields)
			if err != nil {
				// The body names a root field this role cannot see, so the
				// action is not part of the role's schema.
				continue
			}
			if a.Mutation {
				mutFields[a.Name] = f
				continue
			}
			queryFields[a.Name] = f
			subFields[a.Name] = f
		}
	}
	if len(queryFields) == 0 {
		// GraphQL requires a non-empty query root.
		queryFields["_empty"] = &graphql.Field{Type: graphql.String}
	}
	cfg := graphql.SchemaConfig{
		Query: graphql.NewObject(graphql.ObjectConfig{Name: "Query", Fields: queryFields}),
	}
	if len(mutFields) > 0 {
		cfg.Mutation = graphql.NewObject(graphql.ObjectConfig{Name: "Mutation", Fields: mutFields})
	}
	if len(subFields) > 0 {
		cfg.Subscription = graphql.NewObject(graphql.ObjectConfig{Name: "Subscription", Fields: subFields})
	}
	return graphql.NewSchema(cfg)
}

// buildObject builds the GraphQL object for a table: the columns the role may
// select, the declared relationships, and the computed fields.
func (e *Engine) buildObject(t *Table, pol *TablePolicy, role string, objects map[string]*graphql.Object) *graphql.Object {
	typeName := typeName(t)
	if obj, ok := objects[typeName]; ok {
		return obj
	}
	rolePol := policyOrFull(pol).role(role)
	obj := graphql.NewObject(graphql.ObjectConfig{
		Name: typeName,
		Fields: graphql.FieldsThunk(func() graphql.Fields {
			fields := graphql.Fields{}
			for _, c := range t.Columns {
				if !rolePol.Allows(c.Name) {
					continue
				}
				fields[c.Name] = &graphql.Field{Type: e.colType(pol, c)}
			}
			for _, f := range pol.fields() {
				fields[f.Name] = &graphql.Field{Type: graphql.String}
			}
			for _, rel := range e.relations(t, pol) {
				target, ok := e.Tables[strings.ToLower(rel.Table)]
				if !ok {
					continue
				}
				child := e.buildObject(target, e.Policies[strings.ToLower(rel.Table)], role, objects)
				if child == nil {
					continue
				}
				targetPol := policyOrFull(e.Policies[strings.ToLower(rel.Table)])
				args := listArgs(e.orderInput(target, targetPol.role(role)))
				args["where"] = &graphql.ArgumentConfig{Type: e.whereInput(target, targetPol.role(role))}
				if rel.Many {
					fields[rel.Name] = &graphql.Field{Type: graphql.NewList(child), Args: args}
				} else {
					fields[rel.Name] = &graphql.Field{Type: child, Args: args}
				}
			}
			fields["__typename"] = &graphql.Field{Type: graphql.String}
			return fields
		}),
	})
	objects[typeName] = obj
	return obj
}

// colType picks a column's GraphQL type: a declared enum, a declared custom
// scalar, or the scalar inferred from the SQL type.
func (e *Engine) colType(pol *TablePolicy, c Column) graphql.Output {
	if pol != nil {
		if vals, ok := pol.Enums[c.Name]; ok && len(vals) > 0 {
			return e.enumType(c, vals)
		}
		if name, ok := pol.Scalars[c.Name]; ok && name != "" {
			return jsonScalar
		}
	}
	return scalar(c.Type)
}

func (e *Engine) enumType(c Column, vals []string) *graphql.Enum {
	key := c.Name
	if e.enumCache != nil {
		if en, ok := e.enumCache[key]; ok {
			return en
		}
	}
	vc := graphql.EnumValueConfigMap{}
	for _, v := range vals {
		vc[v] = &graphql.EnumValueConfig{Value: v}
	}
	name := strings.ToUpper(c.Name[:1]) + c.Name[1:]
	en := graphql.NewEnum(graphql.EnumConfig{Name: name + "Enum", Values: vc})
	if e.enumCache != nil {
		e.enumCache[key] = en
	}
	return en
}

// remoteResolver forwards one namespaced root field to the upstream remote and
// returns its data as JSON.
func (e *Engine) remoteResolver(r RemoteSource, field string) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		q := printRemoteField(p.Info, field)
		payload, _ := json.Marshal(map[string]any{"query": q})
		req, err := http.NewRequestWithContext(p.Context, http.MethodPost, r.URL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		client := r.Client
		if client == nil {
			client = http.DefaultClient
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		var out struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		return out.Data[field], nil
	}
}

// remoteFieldType builds the GraphQL output type for a remote root field. It
// looks up the field's type in the remote's type map and constructs the
// corresponding GraphQL type, caching object types by name to avoid
// duplicates. If the remote type info is missing, it falls back to jsonScalar.
func (e *Engine) remoteFieldType(r RemoteSource, field string, cache map[string]graphql.Output) graphql.Output {
	if r.Types == nil {
		return jsonScalar
	}
	// Find the root field's type. The introspection stores the query type's
	// fields; look up the field by name.
	queryType, ok := r.Types["Query"]
	if !ok {
		return jsonScalar
	}
	var fieldType string
	for _, f := range queryType.Fields {
		if f.Name == field {
			fieldType = f.Type
			break
		}
	}
	if fieldType == "" {
		return jsonScalar
	}
	return e.remoteTypeRef(r, fieldType, cache)
}

// remoteTypeRef resolves a type reference string (possibly wrapped in [] or !)
// to a GraphQL output type, building object types from the remote's type map.
func (e *Engine) remoteTypeRef(r RemoteSource, ref string, cache map[string]graphql.Output) graphql.Output {
	ref = strings.TrimSpace(ref)
	// Strip non-null wrapper.
	if strings.HasSuffix(ref, "!") {
		inner := e.remoteTypeRef(r, ref[:len(ref)-1], cache)
		if inner == nil {
			return nil
		}
		return graphql.NewNonNull(inner)
	}
	// Handle list wrapper.
	if strings.HasPrefix(ref, "[") && strings.HasSuffix(ref, "]") {
		inner := e.remoteTypeRef(r, ref[1:len(ref)-1], cache)
		if inner == nil {
			return nil
		}
		return graphql.NewList(inner)
	}
	// Named type.
	name := ref
	if cached, ok := cache[name]; ok {
		return cached
	}
	rt, ok := r.Types[name]
	if !ok {
		// Unknown type: fall back to string.
		return graphql.String
	}
	switch rt.Kind {
	case "OBJECT":
		obj := e.buildRemoteObject(r, name, cache)
		cache[name] = obj
		return obj
	case "SCALAR":
		// Map common scalars.
		switch name {
		case "Int":
			return graphql.Int
		case "Float":
			return graphql.Float
		case "Boolean":
			return graphql.Boolean
		case "ID":
			return graphql.ID
		default:
			return graphql.String
		}
	case "ENUM":
		// Build an enum from the remote's values.
		vc := graphql.EnumValueConfigMap{}
		for _, f := range rt.Fields {
			vc[f.Name] = &graphql.EnumValueConfig{Value: f.Name}
		}
		en := graphql.NewEnum(graphql.EnumConfig{Name: name, Values: vc})
		cache[name] = en
		return en
	default:
		return graphql.String
	}
}

// buildRemoteObject creates a GraphQL object type for a remote OBJECT type.
func (e *Engine) buildRemoteObject(r RemoteSource, name string, cache map[string]graphql.Output) *graphql.Object {
	fields := graphql.Fields{}
	rt := r.Types[name]
	for _, f := range rt.Fields {
		ft := e.remoteTypeRef(r, f.Type, cache)
		if ft == nil {
			continue
		}
		fields[f.Name] = &graphql.Field{Type: ft}
	}
	// Add __typename.
	fields["__typename"] = &graphql.Field{Type: graphql.String}
	return graphql.NewObject(graphql.ObjectConfig{
		Name:   name,
		Fields: fields,
	})
}
func (e *Engine) relations(t *Table, pol *TablePolicy) []Relation {
	var out []Relation
	if pol != nil {
		out = append(out, pol.Relations...)
	}
	seen := map[string]bool{}
	for _, r := range out {
		seen[r.Name] = true
	}
	for _, fk := range t.ForeignKeys {
		name := strings.ReplaceAll(t.Schema+"."+fk.RefTable, ".", "_")
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, Relation{
			Name:    name,
			Table:   t.Schema + "." + fk.RefTable,
			Mapping: map[string]string{fk.Column: fk.RefColumn},
		})
	}
	for _, other := range e.Tables {
		for _, fk := range other.ForeignKeys {
			if !strings.EqualFold(fk.RefTable, t.Name) || seen[other.Name] {
				continue
			}
			seen[other.Name] = true
			out = append(out, Relation{
				Name:    other.Name,
				Table:   other.Qualified(),
				Mapping: map[string]string{fk.RefColumn: fk.Column},
				Many:    true,
			})
		}
	}
	return out
}

func (e *Engine) addMutations(mutFields graphql.Fields, t *Table, pol *TablePolicy, role string, obj *graphql.Object) {
	rp := policyOrFull(pol).role(role)
	name := fieldName(t)
	if rp.CanInsert() {
		input := e.insertInput(t, rp)
		conflict := graphql.FieldConfigArgument{
			"object": &graphql.ArgumentConfig{Type: graphql.NewNonNull(input)},
		}
		onConflict := e.onConflictInput(t)
		if onConflict != nil {
			conflict["on_conflict"] = &graphql.ArgumentConfig{Type: onConflict}
		}
		mutFields["insert_"+name+"_one"] = &graphql.Field{
			Type:    obj,
			Args:    conflict,
			Resolve: e.insertResolver(t, rp),
		}
		mutFields["insert_"+name+"_many"] = &graphql.Field{
			Type: graphql.Int,
			Args: graphql.FieldConfigArgument{
				"objects": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(input)))},
			},
			Resolve: e.insertManyResolver(t, rp),
		}
	}
	if rp.CanUpdate() || rp.CanDelete() {
		// One where input per table and role: two types with the same name are
		// a schema error.
		where := e.whereInput(t, rp)
		pk, hasPK := t.PrimaryKey()
		if rp.CanUpdate() {
			mutFields["update_"+name] = &graphql.Field{
				Type: graphql.Int,
				Args: graphql.FieldConfigArgument{
					"where": &graphql.ArgumentConfig{Type: graphql.NewNonNull(where)},
					"_set":  &graphql.ArgumentConfig{Type: graphql.NewNonNull(e.setInput(t, rp))},
				},
				Resolve: e.updateResolver(t, rp),
			}
			if hasPK {
				pkIn, _ := scalar(pkType(t, pk)).(graphql.Input)
				mutFields["update_"+name+"_by_pk"] = &graphql.Field{
					Type: graphql.Int,
					Args: graphql.FieldConfigArgument{
						pk:     &graphql.ArgumentConfig{Type: graphql.NewNonNull(pkIn)},
						"_set": &graphql.ArgumentConfig{Type: graphql.NewNonNull(e.setInput(t, rp))},
					},
					Resolve: e.updateByPKResolver(t, rp, pk),
				}
			}
		}
		if rp.CanDelete() {
			mutFields["delete_"+name] = &graphql.Field{
				Type: graphql.Int,
				Args: graphql.FieldConfigArgument{
					"where": &graphql.ArgumentConfig{Type: graphql.NewNonNull(where)},
				},
				Resolve: e.deleteResolver(t, rp),
			}
			if hasPK {
				pkIn, _ := scalar(pkType(t, pk)).(graphql.Input)
				mutFields["delete_"+name+"_by_pk"] = &graphql.Field{
					Type: graphql.Int,
					Args: graphql.FieldConfigArgument{
						pk: &graphql.ArgumentConfig{Type: graphql.NewNonNull(pkIn)},
					},
					Resolve: e.deleteByPKResolver(t, rp, pk),
				}
			}
		}
	}
}

// onConflictInput is the upsert target: the conflict columns and the update
// set. Nil when the table has no primary key to conflict on.
func (e *Engine) onConflictInput(t *Table) *graphql.InputObject {
	pk, ok := t.PrimaryKey()
	if !ok {
		return nil
	}
	pkIn, _ := scalar(pkType(t, pk)).(graphql.Input)
	return graphql.NewInputObject(graphql.InputObjectConfig{
		Name: typeName(t) + "OnConflict",
		Fields: graphql.InputObjectConfigFieldMap{
			"constraint":     &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(pkIn)},
			"update_columns": &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.String)},
		},
	})
}

// pkType returns the SQL type of a table's primary key column.
func pkType(t *Table, pk string) string {
	if c, ok := t.Column(pk); ok {
		return c.Type
	}
	return "INTEGER"
}

func (e *Engine) insertInput(t *Table, rp *Role) *graphql.InputObject {
	fields := graphql.InputObjectConfigFieldMap{}
	for _, c := range t.Columns {
		if !rp.Allows(c.Name) {
			continue
		}
		fields[c.Name] = &graphql.InputObjectFieldConfig{Type: scalar(c.Type)}
	}
	return graphql.NewInputObject(graphql.InputObjectConfig{
		Name:   typeName(t) + "Insert",
		Fields: fields,
	})
}

func (e *Engine) setInput(t *Table, rp *Role) *graphql.InputObject {
	key := typeName(t)
	if e.setCache != nil {
		if s, ok := e.setCache[key]; ok {
			return s
		}
	}
	fields := graphql.InputObjectConfigFieldMap{}
	for _, c := range t.Columns {
		if !rp.Allows(c.Name) {
			continue
		}
		fields[c.Name] = &graphql.InputObjectFieldConfig{Type: e.setScalar(t, c)}
	}
	s := graphql.NewInputObject(graphql.InputObjectConfig{
		Name:   typeName(t) + "Set",
		Fields: fields,
	})
	if e.setCache != nil {
		e.setCache[key] = s
	}
	return s
}

// setScalar is the per-column `_set` field type: a custom scalar that accepts
// either a plain literal (the Hasura form) or an operator map
// (`_inc`/`_dec`/`_append`/`_prepend`/`_delete_key`). It parses to a plain Go
// value, so the update path can tell a literal from an operator by shape.
func (e *Engine) setScalar(t *Table, c Column) *graphql.Scalar {
	key := typeName(t) + c.Name + "SetOp"
	if e.setScalarCache == nil {
		e.setScalarCache = map[string]*graphql.Scalar{}
	}
	if s, ok := e.setScalarCache[key]; ok {
		return s
	}
	s := graphql.NewScalar(graphql.ScalarConfig{
		Name:         key,
		Serialize:    func(v any) any { return v },
		ParseValue:   func(v any) any { return v },
		ParseLiteral: func(a ast.Value) any { return literalValue(a) },
	})
	e.setScalarCache[key] = s
	return s
}

// whereInput is the filter grammar: per-column operators plus _and/_or/_not,
// which nest, so a filter can be as deep as it needs to be.
func (e *Engine) whereInput(t *Table, rp *Role) *graphql.InputObject {
	key := typeName(t)
	if e.whereCache != nil {
		if w, ok := e.whereCache[key]; ok {
			return w
		}
	}
	fields := graphql.InputObjectConfigFieldMap{}
	for _, c := range t.Columns {
		if !rp.Allows(c.Name) {
			continue
		}
		in, _ := scalar(c.Type).(graphql.Input)
		list := graphql.NewList(in)
		fields[c.Name] = &graphql.InputObjectFieldConfig{
			Type: graphql.NewInputObject(graphql.InputObjectConfig{
				Name: typeName(t) + c.Name + "Cmp",
				Fields: graphql.InputObjectConfigFieldMap{
					"_eq":      &graphql.InputObjectFieldConfig{Type: in},
					"_neq":     &graphql.InputObjectFieldConfig{Type: in},
					"_gt":      &graphql.InputObjectFieldConfig{Type: in},
					"_gte":     &graphql.InputObjectFieldConfig{Type: in},
					"_lt":      &graphql.InputObjectFieldConfig{Type: in},
					"_lte":     &graphql.InputObjectFieldConfig{Type: in},
					"_like":    &graphql.InputObjectFieldConfig{Type: graphql.String},
					"_nlike":   &graphql.InputObjectFieldConfig{Type: graphql.String},
					"_ilike":   &graphql.InputObjectFieldConfig{Type: graphql.String},
					"_nilike":  &graphql.InputObjectFieldConfig{Type: graphql.String},
					"_similar": &graphql.InputObjectFieldConfig{Type: graphql.String},
					"_regex":   &graphql.InputObjectFieldConfig{Type: graphql.String},
					"_iregex":  &graphql.InputObjectFieldConfig{Type: graphql.String},
					"_in":      &graphql.InputObjectFieldConfig{Type: list},
					"_nin":     &graphql.InputObjectFieldConfig{Type: list},
					"_is_null": &graphql.InputObjectFieldConfig{Type: graphql.Boolean},
				},
			}),
		}
	}
	where := graphql.NewInputObject(graphql.InputObjectConfig{
		Name:   typeName(t) + "Where",
		Fields: fields,
	})
	// Cache before recursing so a relationship cycle (notes -> authors -> notes)
	// resolves to this same instance.
	if e.whereCache != nil {
		e.whereCache[key] = where
	}
	// _and/_or take a list of the same where; _not takes one.
	where.AddFieldConfig("_and", &graphql.InputObjectFieldConfig{Type: graphql.NewList(where)})
	where.AddFieldConfig("_or", &graphql.InputObjectFieldConfig{Type: graphql.NewList(where)})
	where.AddFieldConfig("_not", &graphql.InputObjectFieldConfig{Type: where})
	// A relationship name filters the parent by its related rows. A link that
	// crosses backends has no correlated subquery behind it, so it is not a
	// filter either.
	for _, rel := range e.relations(t, nil) {
		target := e.Tables[strings.ToLower(rel.Table)]
		if target == nil || !e.sameBackend(t, target) {
			continue
		}
		where.AddFieldConfig(rel.Name, &graphql.InputObjectFieldConfig{Type: e.whereInput(target, &Role{})})
	}
	return where
}

var ascDesc = graphql.NewEnum(graphql.EnumConfig{
	Name: "OrderDirection",
	Values: graphql.EnumValueConfigMap{
		"asc":  &graphql.EnumValueConfig{Value: "asc"},
		"desc": &graphql.EnumValueConfig{Value: "desc"},
	},
})

// jsonScalar passes structured values (the per-column aggregate maps) through
// to the response as JSON.
var jsonScalar = graphql.NewScalar(graphql.ScalarConfig{
	Name:         "JSON",
	Serialize:    func(v any) any { return v },
	ParseValue:   func(v any) any { return v },
	ParseLiteral: func(a ast.Value) any { return nil },
})

// aggregateType is the `<field>_aggregate` result: an `aggregate` object with a
// row count plus per-column sum/avg/min/max maps, matching Hasura's shape.
func (e *Engine) aggregateType(t *Table, rp *Role) *graphql.Object {
	if e.aggCache != nil {
		if a, ok := e.aggCache[typeName(t)]; ok {
			return a
		}
	}
	stats := graphql.NewObject(graphql.ObjectConfig{
		Name: typeName(t) + "AggregateStats",
		Fields: graphql.Fields{
			"count": &graphql.Field{Type: graphql.Int},
			"sum":   &graphql.Field{Type: jsonScalar},
			"avg":   &graphql.Field{Type: jsonScalar},
			"min":   &graphql.Field{Type: jsonScalar},
			"max":   &graphql.Field{Type: jsonScalar},
		},
	})
	agg := graphql.NewObject(graphql.ObjectConfig{
		Name:   typeName(t) + "Aggregate",
		Fields: graphql.Fields{"aggregate": &graphql.Field{Type: stats}},
	})
	if e.aggCache != nil {
		e.aggCache[typeName(t)] = agg
	}
	return agg
}

// aggregateResolver runs one aggregate statement over the role's columns.
func (e *Engine) aggregateResolver(t *Table, role string) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		return e.runAggregate(p.Context, t, role, asMap(p.Args["where"]), claims(p.Context))
	}
}

// runAggregate builds and runs the aggregate statement for a table.
func (e *Engine) runAggregate(ctx context.Context, t *Table, role string, where map[string]any, cl map[string]any) (any, error) {
	b := e.backendFor(t)
	d := b.Dialect()
	qi := d.QuoteIdent
	rp := policyOrFull(e.Policies[strings.ToLower(t.Qualified())]).role(role)

	exprs := []string{"count(*) AS \"count\""}
	for _, c := range t.Columns {
		if !rp.Allows(c.Name) {
			continue
		}
		col := qi(c.Name)
		exprs = append(exprs,
			"sum("+col+") AS \"sum_"+c.Name+"\"",
			"avg("+col+") AS \"avg_"+c.Name+"\"",
			"min("+col+") AS \"min_"+c.Name+"\"",
			"max("+col+") AS \"max_"+c.Name+"\"")
	}
	sql := "SELECT " + strings.Join(exprs, ", ") + " FROM " + qi(t.Schema) + "." + qi(t.Name)
	var args []any
	if where != nil {
		cond, _ := renderWhere(d, qi, where, cl, &args)
		if cond != "" {
			sql += " WHERE " + cond
		}
	}
	rows, err := b.Runtime().Query(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	sum, avg, mn, mx := map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}
	out := map[string]any{"count": 0, "sum": sum, "avg": avg, "min": mn, "max": mx}
	if len(rows) == 0 {
		return map[string]any{"aggregate": out}, nil
	}
	row := rows[0]
	out["count"] = row["count"]
	for k, v := range row {
		switch {
		case strings.HasPrefix(k, "sum_"):
			sum[strings.TrimPrefix(k, "sum_")] = v
		case strings.HasPrefix(k, "avg_"):
			avg[strings.TrimPrefix(k, "avg_")] = v
		case strings.HasPrefix(k, "min_"):
			mn[strings.TrimPrefix(k, "min_")] = v
		case strings.HasPrefix(k, "max_"):
			mx[strings.TrimPrefix(k, "max_")] = v
		}
	}
	return map[string]any{"aggregate": out}, nil
}
func (e *Engine) orderInput(t *Table, rp *Role) *graphql.InputObject {
	key := typeName(t)
	if e.orderCache != nil {
		if o, ok := e.orderCache[key]; ok {
			return o
		}
	}
	fields := graphql.InputObjectConfigFieldMap{}
	for _, c := range t.Columns {
		if !rp.Allows(c.Name) {
			continue
		}
		fields[c.Name] = &graphql.InputObjectFieldConfig{Type: ascDesc}
	}
	o := graphql.NewInputObject(graphql.InputObjectConfig{
		Name:   typeName(t) + "Order",
		Fields: fields,
	})
	if e.orderCache != nil {
		e.orderCache[key] = o
	}
	return o
}

// listArgs are the args every root and relationship field accepts for paging.
func listArgs(order *graphql.InputObject) graphql.FieldConfigArgument {
	return graphql.FieldConfigArgument{
		"limit":       &graphql.ArgumentConfig{Type: graphql.Int},
		"offset":      &graphql.ArgumentConfig{Type: graphql.Int},
		"order_by":    &graphql.ArgumentConfig{Type: graphql.NewList(order)},
		"distinct_on": &graphql.ArgumentConfig{Type: graphql.NewList(graphql.String)},
	}
}

func (e *Engine) selectResolver(t *Table, pol *TablePolicy, role string) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		if p.Context == nil {
			p.Context = context.Background()
		}
		sel, err := selection(p.Info)
		if err != nil {
			return nil, err
		}
		sel = e.augmentForStitching(t, pol, sel)
		b := e.backendFor(t)
		query, _ := p.Context.Value(QueryKey).(string)
		key := t.Qualified() + "\x00" + query + "\x00" + role
		var cs *compiledStmt
		if c, ok := e.StmtCache.Load(key); ok {
			cs = c.(*compiledStmt)
		}
		var sql string
		var bind func(map[string]any, *[]any)
		var args []any
		if cs != nil {
			// Cache hit: reuse the compiled statement; only rebind the
			// per-request argument values (where filters, limit, offset).
			sql = cs.sql
			bind = cs.bind
		} else {
			// Cache miss: compile once, then cache the statement plus a bind
			// function so later requests skip CompileSelect entirely.
			var compileArgs []any
			var err error
			sql, err = CompileSelect(sel, CompileOptions{
				Table: t, Policy: pol, Role: role, Claims: claims(p.Context), Dialect: b.Dialect(),
				Where: asMap(p.Args["where"]), Args: &compileArgs,
			}, e.Tables)
			if err != nil {
				return nil, err
			}
			bind = CompileBind(sel, CompileOptions{
				Table: t, Policy: pol, Where: asMap(p.Args["where"]), Dialect: b.Dialect(),
			}, e.Tables)
			cs = &compiledStmt{sql: sql, bind: bind}
			e.StmtCache.Store(key, cs)
		}
		bind(claims(p.Context), &args)
		rows, err := b.Runtime().Query(p.Context, sql, args)
		if err != nil {
			return nil, err
		}
		out, err := decodeRows(b.Dialect(), rows)
		if err != nil {
			return nil, err
		}
		// Stitch cross-backend relationships: the SQL compiled without them,
		// so query each child backend and merge the results into the parent
		// rows by the relation's mapping.
		list, _ := out.([]any)
		if err := e.stitchCrossBackend(p.Context, t, sel, list, role, claims(p.Context)); err != nil {
			return nil, err
		}
		return out, nil
	}
}

// stitchCrossBackend fills in relationship fields that cross backends. It
// walks the selection set, finds relations whose target lives on a different
// backend, queries the child rows through the target's backend, and merges
// them into each parent row by the relation's column mapping.
func (e *Engine) stitchCrossBackend(ctx context.Context, t *Table, sel *SelectionSet, rows []any, role string, cl map[string]any) error {
	if len(rows) == 0 || sel == nil {
		return nil
	}
	pol := e.Policies[strings.ToLower(t.Qualified())]
	for _, f := range sel.Fields {
		if f.Select == nil {
			continue
		}
		rel, ok := e.findRelation(pol, t, f.Name)
		if !ok {
			continue
		}
		target := e.Tables[strings.ToLower(rel.Table)]
		if target == nil || e.sameBackend(t, target) {
			continue
		}
		// Collect the mapping values from parent rows.
		localCols := make([]string, 0, len(rel.Mapping))
		for k := range rel.Mapping {
			localCols = append(localCols, k)
		}
		sort.Strings(localCols)
		// Build a lookup: local value -> parent row indices.
		lookup := map[string][]int{}
		for i, row := range rows {
			m, ok := row.(map[string]any)
			if !ok {
				continue
			}
			key := make([]any, len(localCols))
			for j, c := range localCols {
				key[j] = m[c]
			}
			k := fmt.Sprint(key...)
			lookup[k] = append(lookup[k], i)
		}
		// Query child rows from the target backend. Ensure the mapping
		// columns are selected so the join key is present in the result.
		childPol := e.Policies[strings.ToLower(target.Qualified())]
		childSel := e.augmentSelection(f.Select, rel.Mapping)
		childArgs := f.Args
		childRows, err := e.queryChildRows(ctx, target, childPol, role, childSel, childArgs)
		if err != nil {
			return err
		}
		// Group child rows by the remote mapping columns.
		remoteCols := make([]string, 0, len(rel.Mapping))
		for _, v := range rel.Mapping {
			remoteCols = append(remoteCols, v)
		}
		_ = remoteCols
		childByKey := map[string][]any{}
		for _, cr := range childRows {
			cm, ok := cr.(map[string]any)
			if !ok {
				continue
			}
			key := make([]any, len(localCols))
			for j, rc := range localCols {
				remoteCol := rel.Mapping[rc]
				key[j] = cm[remoteCol]
			}
			k := fmt.Sprint(key...)
			childByKey[k] = append(childByKey[k], cr)
		}
		// Merge into parent rows.
		for k, indices := range lookup {
			children := childByKey[k]
			if children == nil {
				children = []any{}
			}
			if !rel.Many && len(children) > 0 {
				children = children[:1]
			}
			for _, idx := range indices {
				pm := rows[idx].(map[string]any)
				pm[f.Alias] = children
				if !rel.Many {
					if len(children) > 0 {
						pm[f.Alias] = children[0]
					} else {
						pm[f.Alias] = nil
					}
				}
			}
		}
		// Recurse into the child selection for nested cross-backend relations.
		for _, cr := range childRows {
			cm, ok := cr.(map[string]any)
			if !ok {
				continue
			}
			childList := []any{cm}
			if err := e.stitchCrossBackend(ctx, target, childSel, childList, role, cl); err != nil {
				return err
			}
		}
	}
	return nil
}

// augmentForStitching returns a copy of sel with the local mapping columns of
// any cross-backend relationship added as top-level fields, so the parent SQL
// selects the join key and the stitcher can match rows.
func (e *Engine) augmentForStitching(t *Table, pol *TablePolicy, sel *SelectionSet) *SelectionSet {
	if sel == nil {
		return sel
	}
	needed := map[string]bool{}
	for _, f := range sel.Fields {
		if f.Select == nil {
			continue
		}
		rel, ok := e.findRelation(pol, t, f.Name)
		if !ok {
			continue
		}
		target := e.Tables[strings.ToLower(rel.Table)]
		if target == nil || e.sameBackend(t, target) {
			continue
		}
		for local := range rel.Mapping {
			needed[local] = true
		}
	}
	if len(needed) == 0 {
		return sel
	}
	present := map[string]bool{}
	for _, f := range sel.Fields {
		present[f.Name] = true
	}
	fields := make([]SelectedField, len(sel.Fields))
	copy(fields, sel.Fields)
	for col := range needed {
		if !present[col] {
			fields = append(fields, SelectedField{Alias: col, Name: col})
		}
	}
	return &SelectionSet{Fields: fields, Args: sel.Args}
}

// augmentSelection returns a copy of sel with the mapping columns added as
// top-level fields (if not already present), so the stitcher can match child
// rows to parent rows by the relation's join key.
func (e *Engine) augmentSelection(sel *SelectionSet, mapping map[string]string) *SelectionSet {
	if sel == nil {
		return &SelectionSet{Fields: []SelectedField{}}
	}
	// Collect the remote columns we need (the values of the mapping).
	needed := map[string]bool{}
	for _, remote := range mapping {
		needed[remote] = true
	}
	// Check which are already in the selection.
	present := map[string]bool{}
	for _, f := range sel.Fields {
		present[f.Name] = true
	}
	// Build the augmented field list.
	fields := make([]SelectedField, len(sel.Fields))
	copy(fields, sel.Fields)
	for col := range needed {
		if !present[col] {
			fields = append(fields, SelectedField{Alias: col, Name: col})
		}
	}
	return &SelectionSet{Fields: fields, Args: sel.Args}
}

// findRelation looks up a relation by field name, checking the policy first
// then falling back to the foreign key graph.
func (e *Engine) findRelation(pol *TablePolicy, t *Table, name string) (Relation, bool) {
	if pol != nil {
		for _, r := range pol.Relations {
			if r.Name == name {
				return r, true
			}
		}
	}
	for _, fk := range t.ForeignKeys {
		if strings.EqualFold(fk.Column, name) ||
			strings.EqualFold(strings.TrimSuffix(fk.Column, "_id"), name) ||
			strings.EqualFold(fk.RefTable, name) ||
			name == strings.ReplaceAll(t.Schema+"."+fk.RefTable, ".", "_") {
			return Relation{
				Name:    strings.ReplaceAll(t.Schema+"."+fk.RefTable, ".", "_"),
				Table:   t.Schema + "." + fk.RefTable,
				Mapping: map[string]string{fk.Column: fk.RefColumn},
			}, true
		}
	}
	for _, other := range e.Tables {
		for _, fk := range other.ForeignKeys {
			if !strings.EqualFold(fk.RefTable, t.Name) {
				continue
			}
			if strings.EqualFold(other.Name, name) || strings.EqualFold(fk.Column, name) {
				return Relation{
					Name:    other.Name,
					Table:   other.Qualified(),
					Mapping: map[string]string{fk.RefColumn: fk.Column},
					Many:    true,
				}, true
			}
		}
	}
	return Relation{}, false
}

// queryChildRows runs a selection against the child table's own backend and
// returns the decoded rows.
func (e *Engine) queryChildRows(ctx context.Context, t *Table, pol *TablePolicy, role string, sel *SelectionSet, args map[string]any) ([]any, error) {
	b := e.backendFor(t)
	childSel := *sel
	childSel.Args = args
	var bindArgs []any
	sql, err := CompileSelect(&childSel, CompileOptions{
		Table: t, Policy: pol, Role: role, Claims: claims(ctx), Dialect: b.Dialect(),
		Where: asMap(args["where"]), Args: &bindArgs,
	}, e.Tables)
	if err != nil {
		return nil, err
	}
	rows, err := b.Runtime().Query(ctx, sql, bindArgs)
	if err != nil {
		return nil, err
	}
	out, err := decodeRows(b.Dialect(), rows)
	if err != nil {
		return nil, err
	}
	list, _ := out.([]any)
	return list, nil
}

func (e *Engine) subscribeResolver(t *Table, pol *TablePolicy, role string) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		if p.Context == nil {
			p.Context = context.Background()
		}
		out := make(chan any, 1)
		rt := e.backendFor(t).Runtime()
		go func() {
			defer close(out)
			// The current state goes out first, so a subscriber sees the rows
			// that already exist instead of waiting for the next write.
			if v, err := e.selectResolver(t, pol, role)(p); err == nil {
				out <- v
			}
			last := rt.GenFor(t.Schema)
			watch := rt.Watch(t.Schema)
			for {
				select {
				case <-p.Context.Done():
					return
				case <-watch:
				}
				gen := rt.GenFor(t.Schema)
				if gen == last {
					continue
				}
				last = gen
				if v, err := e.selectResolver(t, pol, role)(p); err == nil {
					out <- v
				}
			}
		}()
		return out, nil
	}
}

// streamResolver emits batches of rows ordered by the primary key, advancing a
// cursor, the Hasura `_stream` shape. It re-queries when the schema generation
// moves, so a subscriber sees new rows without re-running the whole selection.
func (e *Engine) streamResolver(t *Table, pol *TablePolicy, role string) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		if p.Context == nil {
			p.Context = context.Background()
		}
		pk, hasPK := t.PrimaryKey()
		if !hasPK {
			return nil, fmt.Errorf("graphql: %s has no primary key to stream by", t.Qualified())
		}
		batch := 100
		if n, ok := p.Args["batch_size"].(int); ok && n > 0 {
			batch = n
		}
		cursor := ""
		if c, ok := p.Args["cursor"].(string); ok {
			cursor = c
		}
		out := make(chan any, 1)
		rt := e.backendFor(t).Runtime()
		go func() {
			defer close(out)
			last := rt.GenFor(t.Schema)
			for {
				rows, err := e.streamBatch(p.Context, t, pol, role, pk, cursor, batch, p.Args["where"])
				if err != nil {
					return
				}
				if len(rows) > 0 {
					out <- rows
					if v, ok := rows[len(rows)-1][pk]; ok {
						cursor = fmt.Sprintf("%v", v)
					}
					continue
				}
				select {
				case <-p.Context.Done():
					return
				case <-timeAfter(pollInterval):
				}
				if gen := rt.GenFor(t.Schema); gen != last {
					last = gen
				}
			}
		}()
		return out, nil
	}
}

// streamBatch reads one page of rows with pk > cursor, ordered by pk.
func (e *Engine) streamBatch(ctx context.Context, t *Table, pol *TablePolicy, role, pk, cursor string, batch int, whereArg any) ([]map[string]any, error) {
	b := e.backendFor(t)
	d := b.Dialect()
	where := asMap(whereArg)
	if where == nil {
		where = map[string]any{}
	}
	if cursor != "" {
		where[pk] = map[string]any{"_gt": cursor}
	}
	sel := &SelectionSet{Fields: []SelectedField{{Alias: pk, Name: pk}}, Args: map[string]any{
		"limit": batch, "order_by": []any{map[string]any{pk: "asc"}},
	}}
	opts := CompileOptions{Table: t, Policy: pol, Role: role, Dialect: d, Where: where}
	var args []any
	opts.Args = &args
	sql, err := CompileSelect(sel, opts, e.Tables)
	if err != nil {
		return nil, err
	}
	rows, err := b.Runtime().Query(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	v, err := decodeRows(d, rows)
	if err != nil {
		return nil, err
	}
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (e *Engine) insertResolver(t *Table, rp *Role) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		obj, _ := p.Args["object"].(map[string]any)
		cols, vals := splitObject(t, rp, obj)
		if len(cols) == 0 {
			return nil, fmt.Errorf("graphql: nothing to insert")
		}
		b := e.backendFor(t)
		d := b.Dialect()
		qi := d.QuoteIdent
		placeholders := make([]string, len(cols))
		args := make([]any, len(cols))
		for i, c := range cols {
			placeholders[i] = d.Placeholder(i + 1)
			args[i] = vals[c]
		}
		sql := "INSERT INTO " + qi(t.Schema) + "." + qi(t.Name) +
			" (" + quoteList(d, cols) + ") VALUES (" + strings.Join(placeholders, ", ") + ")"
		if oc, ok := p.Args["on_conflict"].(map[string]any); ok {
			sql += " " + e.onConflictClause(d, t, oc)
		}
		if d.SupportsReturning() {
			// RETURNING * so the response carries every column, not only the
			// ones inserted: a selection may ask for a column the insert did
			// not set.
			sql += " RETURNING *"
			res, err := b.Runtime().Write(p.Context, t.Schema, sql, args, true)
			if err != nil {
				return nil, err
			}
			if len(res.Rows) == 0 {
				e.fireTriggers(t, "INSERT", map[string]any{})
				return map[string]any{}, nil
			}
			e.fireTriggers(t, "INSERT", res.Rows[0])
			return res.Rows[0], nil
		}
		// No RETURNING (MySQL): write, then read the row back by last insert id
		// when the table has a single primary key.
		if _, err := b.Runtime().Write(p.Context, t.Schema, sql, args, false); err != nil {
			return nil, err
		}
		if expr := d.LastInsertIDExpr(); expr != "" {
			if pk, ok := t.PrimaryKey(); ok {
				back := "SELECT * FROM " + qi(t.Schema) + "." + qi(t.Name) + " WHERE " + qi(pk) + " = " + expr
				rows, err := b.Runtime().Query(p.Context, back, nil)
				if err != nil {
					return nil, err
				}
				if len(rows) > 0 {
					e.fireTriggers(t, "INSERT", rows[0])
					return rows[0], nil
				}
			}
		}
		e.fireTriggers(t, "INSERT", map[string]any{})
		return map[string]any{}, nil
	}
}

func (e *Engine) insertManyResolver(t *Table, rp *Role) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		objs, _ := p.Args["objects"].([]any)
		var affected int64
		for _, o := range objs {
			m, _ := o.(map[string]any)
			origCols, vals := splitObject(t, rp, m)
			if len(origCols) == 0 {
				affected++
				continue
			}
			b := e.backendFor(t)
			d := b.Dialect()
			qi := d.QuoteIdent
			// Build column list and args only for columns that have non-nil values
			// in the GraphQL input. Columns without values (or with nil values) are
			// omitted; the database will apply DEFAULT values automatically.
			var cols []string
			args := make([]any, 0, len(cols))
			for _, c := range origCols {
				if v, ok := vals[c]; ok && v != nil {
					cols = append(cols, c)
					args = append(args, v)
				}
			}
			if len(cols) == 0 {
				affected++
				continue
			}
			placeholders := make([]string, len(cols))
			for i := range placeholders {
				placeholders[i] = d.Placeholder(i + 1)
			}
			sql := "INSERT INTO " + qi(t.Schema) + "." + qi(t.Name) +
				" (" + quoteList(d, cols) + ") VALUES (" + strings.Join(placeholders, ", ") + ")"
			res, err := b.Runtime().Write(p.Context, t.Schema, sql, args, false)
			if err != nil {
				return nil, err
			}
			_ = res
			affected++
		}
		return affected, nil
	}
}

func (e *Engine) updateByPKResolver(t *Table, rp *Role, pk string) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		where := map[string]any{pk: map[string]any{"_eq": p.Args[pk]}}
		args := map[string]any{"where": where, "_set": p.Args["_set"]}
		return e.updateResolver(t, rp)(graphql.ResolveParams{Context: p.Context, Args: args})
	}
}

func (e *Engine) deleteByPKResolver(t *Table, rp *Role, pk string) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		where := map[string]any{pk: map[string]any{"_eq": p.Args[pk]}}
		return e.deleteResolver(t, rp)(graphql.ResolveParams{Context: p.Context, Args: map[string]any{"where": where}})
	}
}

// onConflictClause renders an upsert tail. constraint names the conflict column
// (the primary key); update_columns lists the columns to set on conflict, or
// empty for "update everything".
func (e *Engine) onConflictClause(d Dialect, t *Table, oc map[string]any) string {
	qi := d.QuoteIdent
	constraint, _ := oc["constraint"].(string)
	if constraint == "" {
		if pk, ok := t.PrimaryKey(); ok {
			constraint = pk
		}
	}
	if constraint == "" {
		return ""
	}
	cols := asStringSlice(oc["update_columns"])
	if len(cols) == 0 {
		for _, c := range t.Columns {
			if !strings.EqualFold(c.Name, constraint) {
				cols = append(cols, c.Name)
			}
		}
	}
	sets := make([]string, 0, len(cols))
	for _, c := range cols {
		sets = append(sets, qi(c)+" = excluded."+qi(c))
	}
	return "ON CONFLICT (" + qi(constraint) + ") DO UPDATE SET " + strings.Join(sets, ", ")
}

func asStringSlice(v any) []string {
	l, _ := v.([]any)
	out := make([]string, 0, len(l))
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (e *Engine) updateResolver(t *Table, rp *Role) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		set, _ := p.Args["_set"].(map[string]any)
		where, _ := p.Args["where"].(map[string]any)
		b := e.backendFor(t)
		d := b.Dialect()
		qi := d.QuoteIdent
		sets, args := e.setClauses(d, t, rp, set)
		if len(sets) == 0 {
			return int64(0), nil
		}
		cond, condArgs := e.whereClause(d, t, rp, where, claims(p.Context))
		args = append(args, condArgs...)
		sql := "UPDATE " + qi(t.Schema) + "." + qi(t.Name) +
			" SET " + strings.Join(sets, ", ") + " WHERE " + cond
		res, err := b.Runtime().Write(p.Context, t.Schema, sql, args, false)
		if err != nil {
			return nil, err
		}
		e.fireTriggers(t, "UPDATE", map[string]any{"where": where, "_set": set})
		return res.Affected, nil
	}
}

// setClauses renders the SET list for an update from the `_set` argument. Each
// column value is either a literal (the plain Hasura form) or an operator map
// (`_inc`/`_dec`/`_append`/`_prepend`/`_delete_key`). Operators that reference
// the column's current value render `col = <expr>` and bind their operand;
// literals bind directly.
func (e *Engine) setClauses(d Dialect, t *Table, rp *Role, set map[string]any) ([]string, []any) {
	qi := d.QuoteIdent
	var sets []string
	var args []any
	for k, v := range set {
		c, ok := t.Column(k)
		if !ok || !rp.Allows(c.Name) || v == nil {
			continue
		}
		col := qi(c.Name)
		if m, ok := v.(map[string]any); ok {
			if expr, operand, ok := setOperator(d, col, m); ok {
				sets = append(sets, col+" = "+expr)
				if operand != nil {
					args = append(args, operand)
				}
				continue
			}
		}
		sets = append(sets, col+" = "+d.Placeholder(len(args)+1))
		args = append(args, v)
	}
	return sets, args
}

// setOperator renders the right-hand side of an operator map and returns the
// operand to bind (nil for `_delete_key`, whose key is inlined). ok is false
// when the map names no recognized operator, in which case the caller treats
// the value as a literal.
func setOperator(d Dialect, col string, m map[string]any) (expr string, operand any, ok bool) {
	ph := d.Placeholder(1)
	switch {
	case m["_inc"] != nil:
		return col + " + " + ph, m["_inc"], true
	case m["_dec"] != nil:
		return col + " - " + ph, m["_dec"], true
	case m["_append"] != nil:
		return "json_insert(" + col + ", '$[#]', json(" + ph + "))", m["_append"], true
	case m["_prepend"] != nil:
		return "json_insert(" + col + ", '$[0]', json(" + ph + "))", m["_prepend"], true
	case m["_delete_key"] != nil:
		if s, isStr := m["_delete_key"].(string); isStr && s != "" {
			return "json_remove(" + col + ", '$." + s + "')", nil, true
		}
	}
	return "", nil, false
}

// fireTriggers emits one webhook per matching trigger after a successful
// mutation. It is best-effort and asynchronous: a slow or dead hook is logged
// and never blocks or fails the GraphQL response. The payload carries the
// trigger name, the operation, the table, and the mutation's data: the new row
// for an insert, the where+_set for an update, the where for a delete.
func (e *Engine) fireTriggers(t *Table, op string, data map[string]any) {
	pol := e.Policies[strings.ToLower(t.Qualified())]
	if pol == nil || len(pol.Triggers) == 0 {
		return
	}
	for _, tr := range pol.Triggers {
		if !tr.Fires(op) {
			continue
		}
		if len(tr.Filter) > 0 && !e.triggerMatches(tr.Filter, data) {
			continue
		}
		payload, err := json.Marshal(map[string]any{
			"trigger": tr.Name,
			"op":      op,
			"table":   t.Qualified(),
			"data":    data,
		})
		if err != nil {
			continue
		}
		go e.postTrigger(tr, payload)
	}
}

// postTrigger POSTs one trigger payload, logging any failure. It runs in its
// own goroutine so the mutation returns without waiting on the webhook.
func (e *Engine) postTrigger(tr Trigger, payload []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tr.URL, bytes.NewReader(payload))
	if err != nil {
		e.logTrigger(tr, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range tr.Headers {
		req.Header.Set(k, v)
	}
	resp, err := triggerClient.Do(req)
	if err != nil {
		e.logTrigger(tr, err)
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 400 {
		e.logTrigger(tr, fmt.Errorf("status %d", resp.StatusCode))
	}
}

func (e *Engine) logTrigger(tr Trigger, err error) {
	if e.Logger != nil {
		e.Logger.Error("graphql: trigger failed", zap.String("trigger", tr.Name), zap.Error(err))
	}
}

// triggerClient is the shared webhook client. A trigger must never stall a
// mutation, so the per-request timeout bounds it.
var triggerClient = &http.Client{Timeout: 10 * time.Second}

// triggerMatches reports whether a trigger's filter matches the mutation data.
// For an insert the data is the new row; for an update/delete it is the
// where+_set map. A filter is the same per-column grammar a where uses, so it
// is evaluated column by column against the data.
func (e *Engine) triggerMatches(filter map[string]any, data map[string]any) bool {
	for col, cond := range filter {
		m, ok := cond.(map[string]any)
		if !ok {
			if v, exists := data[col]; !exists || v != cond {
				return false
			}
			continue
		}
		got, exists := data[col]
		if !exists {
			return false
		}
		for op, operand := range m {
			if !matchOp(got, op, operand) {
				return false
			}
		}
	}
	return true
}

// matchOp evaluates one comparison operator against a value.
func matchOp(got any, op string, operand any) bool {
	switch op {
	case "_eq":
		return fmt.Sprint(got) == fmt.Sprint(operand)
	case "_neq":
		return fmt.Sprint(got) != fmt.Sprint(operand)
	case "_gt":
		return cmpNum(got, operand) > 0
	case "_gte":
		return cmpNum(got, operand) >= 0
	case "_lt":
		return cmpNum(got, operand) < 0
	case "_lte":
		return cmpNum(got, operand) <= 0
	}
	return false
}

func cmpNum(a, b any) int {
	af, aok := toFloat(a)
	bf, bok := toFloat(b)
	if !aok || !bok {
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	}
	switch {
	case af < bf:
		return -1
	case af > bf:
		return 1
	}
	return 0
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

func (e *Engine) deleteResolver(t *Table, rp *Role) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		where, _ := p.Args["where"].(map[string]any)
		b := e.backendFor(t)
		d := b.Dialect()
		qi := d.QuoteIdent
		cond, args := e.whereClause(d, t, rp, where, claims(p.Context))
		sql := "DELETE FROM " + qi(t.Schema) + "." + qi(t.Name) + " WHERE " + cond
		res, err := b.Runtime().Write(p.Context, t.Schema, sql, args, false)
		if err != nil {
			return nil, err
		}
		e.fireTriggers(t, "DELETE", map[string]any{"where": where})
		return res.Affected, nil
	}
}

// whereClause renders the role's own filter, then the request's, so a role can
// never widen its own scope. The request filter supports _and/_or/_not and the
// per-column operators, nested to any depth.
func (e *Engine) whereClause(d Dialect, t *Table, rp *Role, where map[string]any, claims map[string]any) (string, []any) {
	qi := d.QuoteIdent
	var parts []string
	var args []any
	if rp != nil {
		for col, v := range rp.Update.Filter {
			parts = append(parts, qi(col)+" = "+d.Placeholder(len(args)+1))
			args = append(args, resolveSessionVar(v, claims))
		}
	}
	// Reuse the compiler's relationship-aware renderer so a mutation's where can
	// filter by a related table (EXISTS), not just by columns.
	c := &Compiler{tables: e.Tables, dialect: d}
	if cond, _, err := c.renderWhere(t, where, CompileOptions{Claims: claims, Args: &args}); err != nil {
		return "", nil
	} else if cond != "" {
		parts = append(parts, cond)
	}
	if len(parts) == 0 {
		parts = append(parts, "1 = 1")
	}
	return strings.Join(parts, " AND "), args
}

// renderWhere turns one where map into a SQL condition, appending bind args to
// *args and returning the condition ("" for an empty map).
func renderWhere(d Dialect, qi func(string) string, where map[string]any, claims map[string]any, args *[]any) (string, []any) {
	var parts []string
	ph := func() string { return d.Placeholder(len(*args) + 1) }
	for key, v := range where {
		switch strings.ToLower(key) {
		case "_and":
			parts = append(parts, renderAndOr(d, qi, v, claims, args, " AND "))
		case "_or":
			parts = append(parts, renderAndOr(d, qi, v, claims, args, " OR "))
		case "_not":
			if sub, _ := renderWhere(d, qi, asMap(v), claims, args); sub != "" {
				parts = append(parts, "NOT ("+sub+")")
			}
		default:
			col := qi(key)
			for op, val := range asMap(v) {
				switch strings.ToLower(op) {
				case "_is_null":
					if b, _ := val.(bool); b {
						parts = append(parts, col+" IS NULL")
					} else {
						parts = append(parts, col+" IS NOT NULL")
					}
				case "_in", "_nin":
					list := asList(val)
					if len(list) == 0 {
						if op == "_in" {
							parts = append(parts, "1 = 0")
						} else {
							parts = append(parts, "1 = 1")
						}
						continue
					}
					phs := make([]string, len(list))
					for i, item := range list {
						phs[i] = ph()
						*args = append(*args, item)
					}
					neg := ""
					if op == "_nin" {
						neg = "NOT "
					}
					parts = append(parts, col+" "+neg+"IN ("+strings.Join(phs, ", ")+")")
				default:
					if lk, ok := likeOp(d, strings.ToLower(op)); ok {
						parts = append(parts, col+" "+lk+" "+ph())
						*args = append(*args, resolveSessionVar(val, claims))
						continue
					}
					// A pattern operator the engine lacks is skipped, not
					// silently turned into equality.
					switch strings.ToLower(op) {
					case "_similar", "_regex", "_iregex":
						continue
					}
					parts = append(parts, col+" "+sqlOp(op)+" "+ph())
					*args = append(*args, resolveSessionVar(val, claims))
				}
			}
		}
	}
	return strings.Join(parts, " AND "), *args
}

// likeOp maps a LIKE/pattern operator to the dialect's SQL. Regex and SIMILAR
// are only emitted where the engine has them; elsewhere they are skipped.
func likeOp(d Dialect, op string) (string, bool) {
	switch op {
	case "_like":
		return "LIKE", true
	case "_nlike":
		return "NOT LIKE", true
	case "_ilike":
		return d.ILike(), true
	case "_nilike":
		return "NOT " + d.ILike(), true
	case "_similar":
		if d.Similar() != "" {
			return d.Similar(), true
		}
	case "_regex":
		if r := d.Regex(false); r != "" {
			return r, true
		}
	case "_iregex":
		if r := d.Regex(true); r != "" {
			return r, true
		}
	}
	return "", false
}

func renderAndOr(d Dialect, qi func(string) string, v any, claims map[string]any, args *[]any, join string) string {
	var subs []string
	for _, item := range asList(v) {
		if s, _ := renderWhere(d, qi, asMap(item), claims, args); s != "" {
			subs = append(subs, "("+s+")")
		}
	}
	return strings.Join(subs, join)
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func splitObject(t *Table, rp *Role, obj map[string]any) ([]string, map[string]any) {
	cols := make([]string, 0, len(obj))
	vals := map[string]any{}
	for k, v := range obj {
		c, ok := t.Column(k)
		if !ok || !rp.Allows(c.Name) || v == nil {
			continue
		}
		cols = append(cols, c.Name)
		vals[c.Name] = v
	}
	return cols, vals
}

func decodeRows(d Dialect, rows []map[string]any) (any, error) {
	if len(rows) == 0 {
		return []any{}, nil
	}
	raw, ok := d.DecodeJSON(rows[0]["data"])
	if !ok {
		return []any{}, nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("graphql: decode: %w", err)
	}
	return out, nil
}

func selection(info graphql.ResolveInfo) (*SelectionSet, error) {
	if len(info.FieldASTs) == 0 || info.FieldASTs[0].SelectionSet == nil {
		return nil, fmt.Errorf("graphql: field has no selection")
	}
	sel, err := convertSelection(info.FieldASTs[0].SelectionSet, info.Fragments)
	if err != nil {
		return nil, err
	}
	// The root field's own arguments (limit) ride on the selection set, not on
	// a child field.
	if args := fieldArgs(info.FieldASTs[0]); len(args) > 0 {
		sel.Args = args
	}
	return sel, nil
}

func fieldArgs(f *ast.Field) map[string]any {
	if len(f.Arguments) == 0 {
		return nil
	}
	out := map[string]any{}
	for _, a := range f.Arguments {
		out[a.Name.Value] = literalValue(a.Value)
	}
	return out
}

func claims(ctx context.Context) map[string]any {
	if ctx == nil {
		return map[string]any{}
	}
	if c, ok := ctx.Value(claimsKey).(map[string]any); ok {
		return c
	}
	return map[string]any{}
}

func sqlOp(op string) string {
	switch op {
	case "_eq":
		return "="
	case "_neq":
		return "!="
	case "_gt":
		return ">"
	case "_gte":
		return ">="
	case "_lt":
		return "<"
	case "_lte":
		return "<="
	case "_like":
		return "LIKE"
	default:
		return "="
	}
}

func quoteList(d Dialect, cols []string) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = d.QuoteIdent(c)
	}
	return strings.Join(out, ", ")
}

// fieldName is the GraphQL name of a table: `app.notes` becomes `app_notes`.
func fieldName(t *Table) string {
	return strings.ReplaceAll(t.Qualified(), ".", "_")
}

// typeName is the GraphQL type of a table: `app.notes` becomes `AppNotes`.
func typeName(t *Table) string {
	parts := strings.Split(t.Qualified(), ".")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, "")
}

// scalar maps a column type to a GraphQL scalar. It accepts the type names all
// three engines report (SQLite's own, and information_schema's for PostgreSQL
// and MySQL); anything unrecognized is a string, which is always safe.
func scalar(sqlType string) graphql.Output {
	switch strings.ToUpper(sqlType) {
	case "INT", "INTEGER", "INT2", "INT4", "INT8", "BIGINT", "SMALLINT",
		"SERIAL", "BIGSERIAL", "TINYINT", "MEDIUMINT":
		return graphql.Int
	case "REAL", "FLOAT", "FLOAT4", "FLOAT8", "DOUBLE", "DOUBLE PRECISION",
		"NUMERIC", "DECIMAL":
		return graphql.Float
	case "BOOL", "BOOLEAN":
		return graphql.Boolean
	default:
		return graphql.String
	}
}

func (p *TablePolicy) fields() []Field {
	if p == nil {
		return nil
	}
	return p.Fields
}
