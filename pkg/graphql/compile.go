package graphql

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// CompileOptions carries what the compiler needs that is not part of the
// selection set: the table being queried, the role's policy, the dialect that
// renders engine-specific SQL, and the argument list to bind.
type CompileOptions struct {
	Table   *Table
	Policy  *TablePolicy
	Role    string
	Claims  map[string]any
	Dialect Dialect
	Where   map[string]any
	Args    *[]any
}

func (o CompileOptions) dialect() Dialect {
	if o.Dialect == nil {
		return SQLite
	}
	return o.Dialect
}

// Compiler turns one selection set into a single statement that returns
// the whole nested result as one JSON value. There is no per-row query: every
// relationship becomes a correlated subquery in the same statement.
type Compiler struct {
	tables        map[string]*Table
	dialect       Dialect
	alias         int
	depth         int
	compiledCache sync.Map // cache: key="table:selection_hash" -> string (compiled SQL)
	bindCache     sync.Map // cache: key="table:bind_hash" -> func(map[string]any, *[]any)
}

const maxDepth = 8

// selectionKey returns a deterministic cache key for the selection set's args.
// Sorts map keys to ensure deterministic output regardless of Go map iteration order,
// without allocating via json.Marshal.
func selectionKey(args map[string]any) string {
	var keys []string
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(k)
		b.WriteByte('=')
		v := args[k]
		switch av := v.(type) {
		case string:
			b.WriteString(av)
		case int:
			b.WriteString(strconv.Itoa(av))
		case float64:
			b.WriteString(fmt.Sprintf("%g", av))
		case bool:
			if av {
				b.WriteString("true")
			} else {
				b.WriteString("false")
			}
		case nil:
			b.WriteString("null")
		default:
			b.WriteString(fmt.Sprintf("%v", av))
		}
	}
	return b.String()
}

// SelectionSet is one parsed selection: the fields asked for, with aliases.
type SelectionSet struct {
	Fields []SelectedField
	Args   map[string]any
}

// SelectedField is one field in a selection set.
type SelectedField struct {
	Alias  string
	Name   string
	Args   map[string]any
	Select *SelectionSet
}

// CompileSelect builds the statement for a root field selection. The result is
// one row holding one JSON array, so a nested query costs exactly one round
// trip.
func CompileSelect(sel *SelectionSet, opts CompileOptions, tables map[string]*Table) (string, error) {
	if opts.Table == nil {
		return "", fmt.Errorf("graphql: no table to compile")
	}
	if sel == nil || len(sel.Fields) == 0 {
		return "", fmt.Errorf("graphql: empty selection")
	}
	d := opts.dialect()
	c := &Compiler{tables: tables, dialect: d}
	root := c.freshAlias()
	cols, err := c.columns(opts.Table, root, sel, opts)
	if err != nil {
		return "", err
	}
	qi := d.QuoteIdent
	from := qi(opts.Table.Schema) + "." + qi(opts.Table.Name)
	// distinct_on takes priority: it already folds in where/order/limit/offset,
	// so it must run before innerSelect (which would otherwise claim order_by).
	if inner, changed, err := c.distinctSelect(opts.Table, sel, opts); err != nil {
		return "", err
	} else if changed {
		from = "(" + inner + ") AS " + root
		return "SELECT " + d.JSONArray(d.JSONObject(cols)) + " AS data FROM " + from, nil
	}
	if inner, changed, err := c.innerSelect(opts.Table, sel, opts); err != nil {
		return "", err
	} else if changed {
		from = "(" + inner + ") AS " + root
		sql := "SELECT " + d.JSONArray(d.JSONObject(cols)) + " AS data FROM " + from
		return sql, nil
	}
	sql := "SELECT " + d.JSONArray(d.JSONObject(cols)) + " AS data FROM " +
		from + " AS " + root
	return sql, nil
}

// CompileBind returns a function that appends the bind arguments for sel in
// the same order CompileSelect would bind them, without building any SQL.
// claims are the request's x-graphql claims; args receives the bound values in
// placeholder order. For the same (sel, opts), CompileBind produces the same
// args as CompileSelect, so a compiled statement can be cached and re-bound
// per request instead of recompiled.
func CompileBind(sel *SelectionSet, opts CompileOptions, tables map[string]*Table) func(map[string]any, *[]any) {
	d := opts.dialect()
	qi := d.QuoteIdent
	c := &Compiler{tables: tables, dialect: d}

	// check cache first
	bindKey := opts.Table.Qualified() + ":" + selectionKey(sel.Args)
	if cached, ok := c.bindCache.Load(bindKey); ok {
		return cached.(func(map[string]any, *[]any))
	}

	bind := func(claims map[string]any, args *[]any) {
		// 1. columns() binds nested relation where + limit/offset args, in
		//    field order, skipping cross-backend relations.
		for _, f := range sel.Fields {
			if f.Select == nil {
				continue
			}
			rel, ok := c.relation(opts.Policy, opts.Table, f.Name)
			if !ok {
				continue
			}
			target := tables[strings.ToLower(rel.Table)]
			if target == nil || target.BackendKey != opts.Table.BackendKey {
				continue
			}
			if w := asMap(f.Args["where"]); w != nil {
				renderWhere(d, qi, w, claims, args)
			}
			c.limitOffset(f.Args, args)
		}
		// 2. innerSelect/distinctSelect bind the top-level where (if any) and
		//    the top-level limit/offset. Both compile paths bind the same
		//    things, so replaying them matches either.
		if opts.Where != nil {
			c.renderWhere(opts.Table, opts.Where, CompileOptions{
				Table: opts.Table, Policy: opts.Policy, Claims: claims, Args: args,
			})
		}
		c.limitOffset(sel.Args, args)
	}
	// store in cache
	c.bindCache.Store(bindKey, bind)
	return bind
}

// innerSelect builds the `SELECT * FROM table [WHERE ...] [ORDER BY ...] [LIMIT n]
// [OFFSET n]` that feeds the aggregation, so limit/offset/order apply to the
// rows, not the array. changed reports whether anything was added.
func (c *Compiler) innerSelect(t *Table, sel *SelectionSet, opts CompileOptions) (string, bool, error) {
	// check cache first
	cacheKey := t.Qualified() + ":" + selectionKey(sel.Args)
	if cached, ok := c.compiledCache.Load(cacheKey); ok {
		// return cached SQL; args accumulation continues as normal below
		return cached.(string), true, nil
	}
	d := c.dialect
	qi := d.QuoteIdent
	var sb strings.Builder
	sb.WriteString("SELECT * FROM ")
	sb.WriteString(qi(t.Schema))
	sb.WriteString(".")
	sb.WriteString(qi(t.Name))
	inner := sb.String()
	changed := false

	if opts.Where != nil {
		cond, _, err := c.renderWhere(t, opts.Where, opts)
		if err != nil {
			return "", false, err
		}
		if cond != "" {
			sb.WriteString(" WHERE ")
			sb.WriteString(cond)
			inner = sb.String()
			changed = true
		}
	}
	if ob, err := c.orderClause(t, sel.Args["order_by"]); err != nil {
		return "", false, err
	} else if ob != "" {
		sb.WriteString(" ORDER BY ")
		sb.WriteString(ob)
		inner = sb.String()
		changed = true
	}
	if n, ok := sel.Args["limit"]; ok {
		if v, ok := n.(int); ok && v > 0 {
			*opts.Args = append(*opts.Args, v)
			sb.WriteString(" LIMIT ")
			sb.WriteString(d.Placeholder(len(*opts.Args)))
			inner = sb.String()
			changed = true
		}
	}
	if n, ok := sel.Args["offset"]; ok {
		if v, ok := n.(int); ok && v > 0 {
			*opts.Args = append(*opts.Args, v)
			sb.WriteString(" OFFSET ")
			sb.WriteString(d.Placeholder(len(*opts.Args)))
			inner = sb.String()
			changed = true
		}
	}
	// store in cache
	c.compiledCache.Store(cacheKey, inner)
	return inner, changed, nil
}

// distinctSelect builds the subquery that collapses a table to the first row
// per distinct value, the Hasura `distinct_on` shape. It uses a window
// function (`ROW_NUMBER() OVER (PARTITION BY ... ORDER BY ...)`) rather than
// `DISTINCT ON`, so it collapses on every engine the plugin supports (SQLite,
// PostgreSQL, MySQL 8+). changed reports whether the argument was present.
func (c *Compiler) distinctSelect(t *Table, sel *SelectionSet, opts CompileOptions) (string, bool, error) {
	// check cache first
	cacheKey := t.Qualified() + ":" + selectionKey(sel.Args)
	if cached, ok := c.compiledCache.Load(cacheKey); ok {
		return cached.(string), true, nil
	}
	d := c.dialect
	qi := d.QuoteIdent
	raw, ok := sel.Args["distinct_on"]
	if !ok {
		return "", false, nil
	}
	cols := asStringSlice(raw)
	if len(cols) == 0 {
		return "", false, nil
	}
	quoted := make([]string, 0, len(cols))
	for _, name := range cols {
		col, ok := t.Column(name)
		if !ok {
			return "", false, fmt.Errorf("graphql: distinct_on names unknown column %q", name)
		}
		quoted = append(quoted, qi(col.Name))
	}
	// The row number is 1 for the first row of each distinct group. The
	// order_by (falling back to nothing) decides which row is "first".
	ob, err := c.orderClause(t, sel.Args["order_by"])
	if err != nil {
		return "", false, err
	}
	var sb strings.Builder
	over := "PARTITION BY "
	sb.WriteString(over)
	sb.WriteString(strings.Join(quoted, ", "))
	if ob != "" {
		sb.WriteString(" ORDER BY ")
		sb.WriteString(ob)
	}
	over = sb.String()
	sb.Reset()
	sb.WriteString("SELECT *, ROW_NUMBER() OVER (")
	sb.WriteString(over)
	sb.WriteString(") AS _caddy_rn FROM ")
	sb.WriteString(qi(t.Schema))
	sb.WriteString(".")
	sb.WriteString(qi(t.Name))
	inner := sb.String()
	if opts.Where != nil {
		cond, _, err := c.renderWhere(t, opts.Where, opts)
		if err != nil {
			return "", false, err
		}
		if cond != "" {
			sb.WriteString(" WHERE ")
			sb.WriteString(cond)
			inner = sb.String()
		}
	}
	if n, ok := sel.Args["limit"]; ok {
		if v, ok := n.(int); ok && v > 0 {
			*opts.Args = append(*opts.Args, v)
			sb.WriteString(" LIMIT ")
			sb.WriteString(d.Placeholder(len(*opts.Args)))
			inner = sb.String()
		}
	}
	if n, ok := sel.Args["offset"]; ok {
		if v, ok := n.(int); ok && v > 0 {
			*opts.Args = append(*opts.Args, v)
			sb.WriteString(" OFFSET ")
			sb.WriteString(d.Placeholder(len(*opts.Args)))
			inner = sb.String()
		}
	}
	// store in cache
	c.compiledCache.Store(cacheKey, inner)
	return "SELECT * FROM (" + inner + ") WHERE _caddy_rn = 1", true, nil
}

// orderClause renders `col ASC, col2 DESC` from an order_by argument, which may
// be a single map or a list of single-key maps (Hasura style).
func (c *Compiler) orderClause(t *Table, arg any) (string, error) {
	var parts []string
	add := func(m map[string]any) error {
		for col, dir := range m {
			c2, ok := t.Column(col)
			if !ok {
				return fmt.Errorf("graphql: order_by names unknown column %q", col)
			}
			d := "ASC"
			if s, _ := dir.(string); strings.EqualFold(s, "desc") {
				d = "DESC"
			}
			parts = append(parts, c.dialect.QuoteIdent(c2.Name)+" "+d)
		}
		return nil
	}
	switch v := arg.(type) {
	case map[string]any:
		if err := add(v); err != nil {
			return "", err
		}
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if err := add(m); err != nil {
					return "", err
				}
			}
		}
	}
	var sb strings.Builder
	for i, part := range parts {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(part)
	}
	return sb.String(), nil
}

func (c *Compiler) freshAlias() string {
	c.alias++
	return fmt.Sprintf("t%d", c.alias)
}

// columns renders one json_object argument list for a table at an alias.
func (c *Compiler) columns(t *Table, alias string, sel *SelectionSet, opts CompileOptions) ([]string, error) {
	role := opts.Policy.role(opts.Role)
	if opts.Policy == nil {
		// No policy file: the table is full access for every role.
		role = &Role{}
	}
	var out []string
	ql := c.dialect.QuoteLit
	qi := c.dialect.QuoteIdent
	for _, f := range sel.Fields {
		switch {
		case f.Name == "__typename":
			out = append(out, ql(f.Alias)+", "+ql(t.Qualified()))
		case isColumn(t, f.Name):
			col, _ := t.Column(f.Name)
			if !role.Allows(col.Name) {
				continue
			}
			out = append(out, ql(f.Alias)+", "+alias+"."+qi(col.Name))
		case isPolicyField(opts.Policy, f.Name):
			fd := policyField(opts.Policy, f.Name)
			sub, err := c.fieldSQL(*fd, t, alias)
			if err != nil {
				return nil, err
			}
			out = append(out, ql(f.Alias)+", ("+sub+")")
		default:
			rel, ok := c.relation(opts.Policy, t, f.Name)
			if !ok {
				return nil, fmt.Errorf("graphql: %s has no field %q", t.Qualified(), f.Name)
			}
			// A relationship that crosses backends cannot be a correlated
			// subquery. Skip it here; the resolver stitches it in Go after
			// the parent rows arrive.
			if target := c.tables[strings.ToLower(rel.Table)]; target != nil &&
				target.BackendKey != "" && t.BackendKey != "" && target.BackendKey != t.BackendKey {
				continue
			}
			sub, err := c.relationSQL(rel, t, alias, f, opts)
			if err != nil {
				return nil, err
			}
			out = append(out, ql(f.Alias)+", ("+sub+")")
		}
	}
	return out, nil
}

// renderWhere renders a where map, turning a key that names a relationship into
// an EXISTS subquery so a parent can be filtered by its related rows. Column
// and logical operators are handled by the shared renderWhere. err is set when
// the filter names a relationship that crosses backends: such a link has no
// correlated subquery and is not in the schema, so it is a bad filter rather
// than a silently ignored one.
func (c *Compiler) renderWhere(t *Table, where map[string]any, opts CompileOptions) (string, []any, error) {
	d := c.dialect
	qi := d.QuoteIdent
	var relParts []string
	colWhere := map[string]any{}
	for key, v := range where {
		lk := strings.ToLower(key)
		if lk == "_and" || lk == "_or" || lk == "_not" {
			colWhere[key] = v
			continue
		}
		rel, ok := c.relation(opts.Policy, t, key)
		if !ok {
			colWhere[key] = v
			continue
		}
		target := c.tables[strings.ToLower(rel.Table)]
		if target == nil {
			colWhere[key] = v
			continue
		}
		if target.BackendKey != t.BackendKey {
			return "", nil, fmt.Errorf("graphql: %s cannot be filtered by %q across backends", t.Qualified(), key)
		}
		sub, _ := renderWhere(d, qi, asMap(v), opts.Claims, opts.Args)
		join := c.mappingCondition(qi, "r", qi(t.Name), rel.Mapping)
		relParts = append(relParts, "EXISTS (SELECT 1 FROM "+qi(target.Schema)+"."+qi(target.Name)+" AS r WHERE "+join+condAnd(sub)+")")
	}
	cond, args := renderWhere(d, qi, colWhere, opts.Claims, opts.Args)
	parts := relParts
	if cond != "" {
		parts = append(parts, cond)
	}
	var sb strings.Builder
	for i, part := range parts {
		if i > 0 {
			sb.WriteString(" AND ")
		}
		sb.WriteString(part)
	}
	return sb.String(), args, nil
}

func condAnd(sub string) string {
	if sub == "" {
		return ""
	}
	return " AND (" + sub + ")"
}

// relationSQL renders one relationship as a correlated subquery.
func (c *Compiler) relationSQL(rel Relation, from *Table, alias string, f SelectedField, opts CompileOptions) (string, error) {
	if c.depth >= maxDepth {
		return "", fmt.Errorf("graphql: relationship %q exceeds depth %d", rel.Name, maxDepth)
	}
	target, ok := c.tables[strings.ToLower(rel.Table)]
	if !ok {
		return "", fmt.Errorf("graphql: relationship %q names unknown table %q", rel.Name, rel.Table)
	}
	if f.Select == nil || len(f.Select.Fields) == 0 {
		return "", fmt.Errorf("graphql: relationship %q needs a selection", rel.Name)
	}
	c.depth++
	defer func() { c.depth-- }()

	child := c.freshAlias()
	childOpts := opts
	childOpts.Table = target
	cols, err := c.columns(target, child, f.Select, childOpts)
	if err != nil {
		return "", err
	}
	obj := c.dialect.JSONObject(cols)
	qi := c.dialect.QuoteIdent
	table := qi(target.Schema) + "." + qi(target.Name)

	// The relation's own filter (nested where) and ordering apply to the child
	// rows, so they go inside the subquery.
	where, _ := renderWhere(c.dialect, qi, asMap(f.Args["where"]), opts.Claims, opts.Args)
	order, err := c.orderClause(target, f.Args["order_by"])
	if err != nil {
		return "", err
	}
	limitOffset := c.limitOffset(f.Args, opts.Args)

	if rel.Through != "" {
		// Many-to-many: remote JOIN junction, this table pinned by Via, the
		// remote reached by Using.
		junction, ok := c.tables[strings.ToLower(rel.Through)]
		if !ok {
			return "", fmt.Errorf("graphql: relationship %q names unknown junction %q", rel.Name, rel.Through)
		}
		j := c.freshAlias()
		on2 := c.mappingCondition(qi, j, child, rel.Using)
		on1 := c.mappingCondition(qi, alias, j, rel.Via)
		inner := "SELECT " + child + ".* FROM " + table + " AS " + child +
			" JOIN " + qi(junction.Schema) + "." + qi(junction.Name) + " AS " + j + " ON " + on2
		if where != "" {
			inner += " WHERE " + on1 + " AND (" + where + ")"
		} else {
			inner += " WHERE " + on1
		}
		if order != "" {
			inner += " ORDER BY " + order
		}
		inner += limitOffset
		return "SELECT " + c.dialect.JSONArray(obj) + " FROM (" + inner + ") AS " + child, nil
	}

	on, err := c.joinCondition(rel, alias, child)
	if err != nil {
		return "", err
	}
	if !rel.Many {
		sql := "SELECT " + obj + " FROM " + table + " AS " + child + " WHERE " + on
		if where != "" {
			sql += " AND (" + where + ")"
		}
		return sql + " LIMIT 1", nil
	}
	inner := "SELECT * FROM " + table + " AS " + child + " WHERE " + on
	if where != "" {
		inner += " AND (" + where + ")"
	}
	if order != "" {
		inner += " ORDER BY " + order
	}
	inner += limitOffset
	if where == "" && order == "" && limitOffset == "" {
		return "SELECT " + c.dialect.JSONArray(obj) + " FROM " + table + " AS " + child + " WHERE " + on, nil
	}
	return "SELECT " + c.dialect.JSONArray(obj) + " FROM (" + inner + ") AS " + child, nil
}

// mappingCondition renders `a.x = b.y AND ...` for a local->remote column map.
func (c *Compiler) mappingCondition(qi func(string) string, a, b string, m map[string]string) string {
	local := make([]string, 0, len(m))
	for k := range m {
		local = append(local, k)
	}
	sort.Strings(local)
	parts := make([]string, 0, len(local))
	for _, k := range local {
		parts = append(parts, a+"."+qi(m[k])+" = "+b+"."+qi(k))
	}
	return strings.Join(parts, " AND ")
}

// limitOffset renders ` LIMIT ? OFFSET ?` for a field's args, binding as needed.
func (c *Compiler) limitOffset(args map[string]any, bind *[]any) string {
	var out strings.Builder
	if n, ok := args["limit"]; ok {
		if v, ok := n.(int); ok && v > 0 {
			*bind = append(*bind, v)
			out.WriteString(" LIMIT " + c.dialect.Placeholder(len(*bind)))
		}
	}
	if n, ok := args["offset"]; ok {
		if v, ok := n.(int); ok && v > 0 {
			*bind = append(*bind, v)
			out.WriteString(" OFFSET " + c.dialect.Placeholder(len(*bind)))
		}
	}
	return out.String()
}

// fieldSQL renders one computed field. Its SQL runs on the row's own table,
// with every column bound by name, so a typo is a provision error.
func (c *Compiler) fieldSQL(fd Field, t *Table, alias string) (string, error) {
	if fd.SQL == "" {
		return "", fmt.Errorf("graphql: no field")
	}
	exprs := make([]string, 0, len(t.Columns))
	for _, col := range t.Columns {
		exprs = append(exprs, alias+"."+c.dialect.QuoteIdent(col.Name))
	}
	return BindSQL(fd.SQL, exprs)
}

// relation finds a relationship by name, falling back to the foreign key
// graph when the policy declares none.
func (c *Compiler) relation(p *TablePolicy, t *Table, name string) (Relation, bool) {
	if p != nil {
		for _, r := range p.Relations {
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
	// The reverse direction: another table points at this one. The relation is
	// named after the child table, so `notes { comments }` reaches the rows
	// whose note_id is this note.
	for _, other := range c.tables {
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

// joinCondition renders the ON clause for a relationship at two aliases. The
// mapping is local column to remote column; more than one pair is a composite
// link, joined with AND.
func (c *Compiler) joinCondition(rel Relation, parent, child string) (string, error) {
	local := make([]string, 0, len(rel.Mapping))
	for k := range rel.Mapping {
		local = append(local, k)
	}
	sort.Strings(local)
	qi := c.dialect.QuoteIdent
	parts := make([]string, 0, len(local))
	for _, k := range local {
		parts = append(parts, child+"."+qi(rel.Mapping[k])+" = "+parent+"."+qi(k))
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("graphql: relationship %q has an empty mapping", rel.Name)
	}
	return strings.Join(parts, " AND "), nil
}

// BindSQL rewrites the named placeholders of a computed field's SQL into the
// alias-qualified column expressions that stand for them. The values come from
// the row itself, never from the request, so substitution is safe; a
// placeholder that is not a column of the table is an error.
func BindSQL(sql string, exprs []string) (string, error) {
	byName := map[string]string{}
	for _, e := range exprs {
		byName[placeholderName(e)] = e
	}
	var out strings.Builder
	var missing []string
	for i := 0; i < len(sql); i++ {
		if sql[i] != ':' {
			out.WriteByte(sql[i])
			continue
		}
		j := i + 1
		for j < len(sql) && (isIdentByte(sql[j]) || sql[j] == '_') {
			j++
		}
		name := sql[i+1 : j]
		expr, ok := byName[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		out.WriteString(expr)
		i = j - 1
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("graphql: field binds unknown column %q", missing[0])
	}
	return out.String(), nil
}

func placeholderName(expr string) string {
	name := expr
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return strings.Trim(name, `\"`)
}

func isIdentByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

func isColumn(t *Table, name string) bool {
	_, ok := t.Column(name)
	return ok
}

func isPolicyField(p *TablePolicy, name string) bool {
	return p != nil && policyField(p, name) != nil
}

func policyField(p *TablePolicy, name string) *Field {
	if p == nil {
		return nil
	}
	for i := range p.Fields {
		if p.Fields[i].Name == name {
			return &p.Fields[i]
		}
	}
	return nil
}

// QuoteLit quotes a string as a standard SQL string literal.
func QuoteLit(s string) string { return quoteLitSQLite(s) }

func quoteLitSQLite(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
