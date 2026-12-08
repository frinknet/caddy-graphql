package graphql

import (
	"strings"
	"testing"
)

func compileTables() map[string]*Table {
	return map[string]*Table{
		"app.authors": {
			Schema: "app", Name: "authors",
			Columns: []Column{{Name: "id", Type: "INTEGER", PK: 1}, {Name: "name", Type: "TEXT"}},
		},
		"app.notes": {
			Schema: "app", Name: "notes",
			Columns: []Column{
				{Name: "id", Type: "INTEGER", PK: 1},
				{Name: "body", Type: "TEXT"},
				{Name: "author_id", Type: "INTEGER"},
			},
			ForeignKeys: []ForeignKey{{Column: "author_id", RefTable: "authors", RefColumn: "id"}},
		},
		"app.comments": {
			Schema: "app", Name: "comments",
			Columns: []Column{
				{Name: "id", Type: "INTEGER", PK: 1},
				{Name: "note_id", Type: "INTEGER"},
				{Name: "text", Type: "TEXT"},
			},
			ForeignKeys: []ForeignKey{{Column: "note_id", RefTable: "notes", RefColumn: "id"}},
		},
	}
}

func TestCompileSelectSingleTable(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{Fields: []SelectedField{
		{Alias: "id", Name: "id"},
		{Alias: "body", Name: "body"},
	}}
	var args []any
	sql, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &args}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, want := range []string{
		"SELECT json_group_array(json_object(",
		"'id', t1.\"id\"",
		"'body', t1.\"body\"",
		"FROM \"app\".\"notes\" AS t1",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("sql missing %q:\n%s", want, sql)
		}
	}
	if strings.Count(sql, "SELECT") != 1 {
		t.Errorf("single table should be one SELECT:\n%s", sql)
	}
}

func TestCompileSelectNestedIsOneStatement(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{Fields: []SelectedField{
		{Alias: "id", Name: "id"},
		{Alias: "author", Name: "author", Select: &SelectionSet{Fields: []SelectedField{
			{Alias: "name", Name: "name"},
		}}},
		{Alias: "comments", Name: "comments", Select: &SelectionSet{Fields: []SelectedField{
			{Alias: "text", Name: "text"},
		}}},
	}}
	var args []any
	sql, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &args}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if n := strings.Count(sql, "SELECT"); n != 3 {
		t.Fatalf("nested query should be one statement with subqueries, got %d SELECTs:\n%s", n, sql)
	}
	if !strings.Contains(sql, `t2."id" = t1."author_id"`) {
		t.Errorf("object relation join missing:\n%s", sql)
	}
	if !strings.Contains(sql, "json_group_array(json_object(") {
		t.Errorf("array relation should use json_group_array:\n%s", sql)
	}
	if !strings.Contains(sql, `t3."note_id" = t1."id"`) {
		t.Errorf("reverse relation join missing:\n%s", sql)
	}
}

func TestCompileSelectLimitBinds(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{
		Fields: []SelectedField{{Alias: "id", Name: "id"}},
		Args:   map[string]any{"limit": 5},
	}
	var args []any
	sql, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &args}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(sql, "LIMIT ?") {
		t.Fatalf("limit should bind, never interpolate:\n%s", sql)
	}
	if len(args) != 1 || args[0] != 5 {
		t.Fatalf("args = %v, want [5]", args)
	}
}

func TestCompileSelectHonoursRoleColumns(t *testing.T) {
	tables := compileTables()
	pol := &TablePolicy{Roles: map[string]*Role{
		"user": {Select: []string{"id"}},
	}}
	sel := &SelectionSet{Fields: []SelectedField{
		{Alias: "id", Name: "id"},
		{Alias: "body", Name: "body"},
	}}
	var args []any
	sql, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Policy: pol, Role: "user", Args: &args}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if strings.Contains(sql, "'body'") {
		t.Errorf("role may not select body:\n%s", sql)
	}
	if !strings.Contains(sql, "'id'") {
		t.Errorf("role should see id:\n%s", sql)
	}
}

func TestCompileSelectComputedFieldBindsRowColumns(t *testing.T) {
	tables := compileTables()
	pol := &TablePolicy{Fields: []Field{
		{Name: "word_count", SQL: "SELECT length(:body) FROM app.notes WHERE id = :id"},
	}}
	sel := &SelectionSet{Fields: []SelectedField{{Alias: "wc", Name: "word_count"}}}
	var args []any
	sql, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Policy: pol, Args: &args}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(sql, `length(t1."body")`) {
		t.Errorf("field should bind the row's body:\n%s", sql)
	}
	if strings.Contains(sql, ":body") || strings.Contains(sql, ":id") {
		t.Errorf("placeholders should be substituted:\n%s", sql)
	}
}

func TestCompileSelectUnknownFieldIsAnError(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{Fields: []SelectedField{{Alias: "nope", Name: "nope"}}}
	var args []any
	if _, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &args}, tables); err == nil {
		t.Fatal("expected an error for an unknown field")
	}
}

func TestCompileSelectUnknownRelationTableIsAnError(t *testing.T) {
	tables := compileTables()
	pol := &TablePolicy{Relations: []Relation{
		{Name: "ghost", Table: "app.ghosts", Mapping: map[string]string{"id": "id"}},
	}}
	sel := &SelectionSet{Fields: []SelectedField{
		{Alias: "ghost", Name: "ghost", Select: &SelectionSet{Fields: []SelectedField{{Alias: "id", Name: "id"}}}},
	}}
	var args []any
	if _, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Policy: pol, Args: &args}, tables); err == nil {
		t.Fatal("expected an error for an unknown relationship table")
	}
}

func TestCompileSelectCompositeRelationJoinsWithAnd(t *testing.T) {
	tables := compileTables()
	pol := &TablePolicy{Relations: []Relation{
		{Name: "author", Table: "app.authors", Mapping: map[string]string{"author_id": "id", "body": "name"}},
	}}
	sel := &SelectionSet{Fields: []SelectedField{
		{Alias: "author", Name: "author", Select: &SelectionSet{Fields: []SelectedField{{Alias: "name", Name: "name"}}}},
	}}
	var args []any
	sql, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Policy: pol, Args: &args}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(sql, " AND ") {
		t.Errorf("composite link should join with AND:\n%s", sql)
	}
}

func TestBindSQLRejectsUnknownColumn(t *testing.T) {
	exprs := []string{`t1."id"`, `t1."body"`}
	if _, err := BindSQL("SELECT :nope", exprs); err == nil {
		t.Fatal("expected an error for an unknown column")
	}
}

func TestBindSQLSubstitutesEveryColumn(t *testing.T) {
	exprs := []string{`t1."id"`, `t1."body"`}
	got, err := BindSQL("SELECT :body, :id", exprs)
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if got != `SELECT t1."body", t1."id"` {
		t.Fatalf("got %q", got)
	}
}

func TestCompileSelectDistinctOn(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{
		Fields: []SelectedField{{Alias: "id", Name: "id"}},
		Args:   map[string]any{"distinct_on": []any{"author_id"}},
	}
	var args []any
	sql, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &args}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(sql, "ROW_NUMBER() OVER (PARTITION BY \"author_id\")") {
		t.Fatalf("distinct_on should render a window function:\n%s", sql)
	}
	if !strings.Contains(sql, "WHERE _caddy_rn = 1") {
		t.Fatalf("distinct_on should keep the first row per group:\n%s", sql)
	}
}

func TestCompileSelectDistinctOnUnknownColumn(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{
		Fields: []SelectedField{{Alias: "id", Name: "id"}},
		Args:   map[string]any{"distinct_on": []any{"nope"}},
	}
	var args []any
	if _, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &args}, tables); err == nil {
		t.Fatal("expected an error for an unknown distinct_on column")
	}
}

// TestCompileBindMatchesCompileSelect asserts that CompileBind reproduces the
// exact bind args CompileSelect would produce, so a cached statement can be
// re-bound per request instead of recompiled.
func TestCompileBindMatchesCompileSelect(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{
		Fields: []SelectedField{{Alias: "id", Name: "id"}, {Alias: "body", Name: "body"}},
		Args: map[string]any{
			"where": map[string]any{"id": map[string]any{"_eq": 7}},
			"limit": 3,
		},
	}

	var compileArgs []any
	_, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &compileArgs}, tables)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	bind := CompileBind(sel, CompileOptions{Table: tables["app.notes"]}, tables)
	var bindArgs []any
	bind(nil, &bindArgs)

	if len(bindArgs) != len(compileArgs) {
		t.Fatalf("bind args = %v, want %v", bindArgs, compileArgs)
	}
	for i := range bindArgs {
		if bindArgs[i] != compileArgs[i] {
			t.Errorf("bind arg[%d] = %v, want %v", i, bindArgs[i], compileArgs[i])
		}
	}
}

// TestCompileBindNestedMatchesCompileSelect asserts bind args match for a
// nested relation, which binds args during columns() before the top-level
// where/limit.
func TestCompileBindNestedMatchesCompileSelect(t *testing.T) {
	tables := compileTables()
	sel := &SelectionSet{Fields: []SelectedField{
		{Alias: "id", Name: "id"},
		{Alias: "author", Name: "author", Select: &SelectionSet{
			Fields: []SelectedField{{Alias: "name", Name: "name"}},
			Args:   map[string]any{"where": map[string]any{"name": map[string]any{"_eq": "ann"}}},
		}},
	}}
	var compileArgs []any
	if _, err := CompileSelect(sel, CompileOptions{Table: tables["app.notes"], Args: &compileArgs}, tables); err != nil {
		t.Fatalf("compile: %v", err)
	}

	bind := CompileBind(sel, CompileOptions{Table: tables["app.notes"]}, tables)
	var bindArgs []any
	bind(nil, &bindArgs)

	if len(bindArgs) != len(compileArgs) {
		t.Fatalf("bind args = %v, want %v", bindArgs, compileArgs)
	}
	for i := range bindArgs {
		if bindArgs[i] != compileArgs[i] {
			t.Errorf("bind arg[%d] = %v, want %v", i, bindArgs[i], compileArgs[i])
		}
	}
}
