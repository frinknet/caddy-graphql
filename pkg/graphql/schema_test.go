package graphql

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/graphql-go/graphql"
	_ "modernc.org/sqlite"
)

// testRuntime adapts a plain *sql.DB to Runtime, so the engine can be tested
// without the Caddy app.
type testRuntime struct {
	db  *sql.DB
	gen atomic.Uint64
}

func (r *testRuntime) Query(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	rows, err := r.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		dest := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range dest {
			ptrs[i] = &dest[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for i, c := range cols {
			m[c] = dest[i]
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (r *testRuntime) Write(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*BatchResult, error) {
	if !returnsRows {
		res, err := r.db.ExecContext(ctx, sqlText, args...)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		r.gen.Add(1)
		return &BatchResult{Affected: n}, nil
	}
	rows, err := r.Query(ctx, sqlText, args)
	if err != nil {
		return nil, err
	}
	r.gen.Add(1)
	return &BatchResult{Rows: rows, HasRows: len(rows) > 0}, nil
}

func (r *testRuntime) GenFor(schema string) uint64 { return r.gen.Load() }

func newTestEngine(t *testing.T, ddl string, exposes []Expose, policies map[string]*TablePolicy) (*Engine, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "gql.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("ddl: %v", err)
	}
	tables, err := Introspect(context.Background(), db, []string{"main"})
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	rt := &testRuntime{db: db}
	return &Engine{Runtime: rt, Tables: tables, Policies: policies, Exposes: exposes}, db
}

func TestSchemaOnlyExposedTablesForRole(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
		{Table: "main.authors", Reads: []string{"user"}},
	}, nil)

	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	q := s.QueryType()
	for _, name := range []string{"main_notes", "main_authors"} {
		if q.Fields()[name] == nil {
			t.Errorf("user should see %s", name)
		}
	}
	if q.Fields()["main_recent_notes"] != nil {
		t.Error("an unexposed view must be invisible")
	}

	anon, err := e.Schema("anonymous")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if anon.QueryType().Fields()["main_notes"] != nil {
		t.Error("anonymous has no reads on notes")
	}
}

func TestSchemaViewHasNoMutations(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.recent_notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
	}, nil)
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.MutationType() != nil {
		t.Fatal("a view must not produce a mutation root")
	}
}

func TestSchemaRoleColumnsAreEnforced(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, map[string]*TablePolicy{
		"main.notes": {Roles: map[string]*Role{
			"user": {Select: []string{"id"}},
		}},
	})
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	obj := s.QueryType().Fields()["main_notes"].Type.(*graphql.List).OfType.(*graphql.Object)
	fields := obj.Fields()
	if fields["id"] == nil {
		t.Error("id should be selectable")
	}
	if fields["body"] != nil {
		t.Error("body must not be selectable for this role")
	}
}

func TestQueryReturnsNestedRowsInOneStatement(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.authors", Reads: []string{"user"}},
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	if _, err := db.Exec(`INSERT INTO authors (id, name) VALUES (1, 'ann')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO notes (body, author_id) VALUES ('hello', 1)`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ main_notes { id body main_authors { name } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := res.Data.(map[string]any)
	rows, _ := data["main_notes"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", data)
	}
	row := rows[0].(map[string]any)
	if row["body"] != "hello" {
		t.Errorf("body = %v", row["body"])
	}
	author, _ := row["main_authors"].(map[string]any)
	if author["name"] != "ann" {
		t.Errorf("nested author = %v", row["main_authors"])
	}
}

func TestQueryLimitBinds(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	for _, body := range []string{"a", "b"} {
		if _, err := db.Exec(`INSERT INTO notes (body) VALUES (?)`, body); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ main_notes(limit: 1) { id } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	if rows := data["main_notes"].([]any); len(rows) != 1 {
		t.Fatalf("limit ignored: %v", rows)
	}
}

func TestSubscriptionSendsCurrentStateFirst(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	if _, err := db.Exec(`INSERT INTO notes (body) VALUES ('first')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ch := graphql.Subscribe(graphql.Params{
		Schema:        s,
		RequestString: `subscription { main_notes { body } }`,
		Context:       ctx,
	})
	select {
	case res, ok := <-ch:
		if !ok {
			t.Fatal("subscription closed without a result")
		}
		if len(res.Errors) > 0 {
			t.Fatalf("errors: %v", res.Errors)
		}
		data, _ := res.Data.(map[string]any)
		rows, _ := data["main_notes"].([]any)
		if len(rows) != 1 {
			t.Fatalf("first payload = %v", res.Data)
		}
	case <-ctx.Done():
		t.Fatal("no initial payload")
	}
}

func TestUnknownRoleSeesNothing(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	s, err := e.Schema("nobody")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.QueryType().Fields()["main_notes"] != nil {
		t.Error("a role with no reads must see nothing")
	}
	if s.QueryType().Fields()["_empty"] == nil {
		t.Error("an empty query root still needs a field")
	}
}

func TestMutationResolversAreWiredForWrites(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
	}, map[string]*TablePolicy{
		"main.notes": {Roles: map[string]*Role{
			"user": {
				Select: []string{"id", "body"},
				Insert: &InsertPerm{Columns: []string{"body"}},
				Update: &UpdatePerm{Columns: []string{"body"}},
				Delete: &DeletePerm{},
			},
		}},
	})
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	mut := s.MutationType()
	for _, name := range []string{"insert_main_notes_one", "update_main_notes", "delete_main_notes"} {
		if mut.Fields()[name] == nil {
			t.Errorf("missing mutation %s", name)
		}
	}
}

func TestComputedFieldIsQueryable(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, map[string]*TablePolicy{
		"main.notes": {
			Fields: []Field{{Name: "body_len", SQL: "SELECT length(:body) FROM main.notes WHERE id = :id"}},
			Roles:  map[string]*Role{"user": {}},
		},
	})
	if _, err := db.Exec(`INSERT INTO notes (body) VALUES ('hello')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ main_notes { body_len } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	row := data["main_notes"].([]any)[0].(map[string]any)
	if got := strings.TrimSpace(toString(row["body_len"])); got != "5" {
		t.Fatalf("body_len = %v", row["body_len"])
	}
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func TestBareExposeIsReadOnlyForEveryRole(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes"},
	}, nil)
	for _, role := range []string{"anonymous", "user", "whoever"} {
		s, err := e.Schema(role)
		if err != nil {
			t.Fatalf("schema %s: %v", role, err)
		}
		if s.QueryType().Fields()["main_notes"] == nil {
			t.Errorf("%s should read a bare expose", role)
		}
		if s.MutationType() != nil {
			t.Errorf("%s must not write a bare expose", role)
		}
	}
}

func TestWritesWithNoRolesIsEveryRole(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", HasWrites: true},
	}, nil)
	s, err := e.Schema("anyone")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.MutationType() == nil {
		t.Fatal("writes with no roles should write for every role")
	}
}

func TestReadsWithNoRolesIsEveryRole(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{}},
	}, nil)
	s, err := e.Schema("anyone")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.QueryType().Fields()["main_notes"] == nil {
		t.Fatal("reads with no roles should read for every role")
	}
}

func TestNamedRolesAreNotGrantedToOthers(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
	}, nil)
	s, err := e.Schema("anonymous")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.QueryType().Fields()["main_notes"] != nil {
		t.Fatal("anonymous must not read a user-only expose")
	}
}

func TestActionQueryRunsStoredBody(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	e.Actions = []Action{{
		Name:      "note",
		Query:     true,
		Operation: `query note($id: Int!) { main_notes(where: {id: {_eq: $id}}) { id body } }`,
	}}
	if err := e.Prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO notes (body) VALUES ('hello')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.QueryType().Fields()["note"] == nil {
		t.Fatal("the action field is missing from the query root")
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ note(id: 1) { id body } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	rows, _ := data["note"].([]any)
	if len(rows) != 1 {
		t.Fatalf("action returned %v", data)
	}
	if row := rows[0].(map[string]any); row["body"] != "hello" {
		t.Fatalf("row = %v", row)
	}
}

func TestActionIsInvisibleToOtherRoles(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	e.Actions = []Action{{
		Name:      "note",
		Query:     true,
		Roles:     []string{"user"},
		Operation: `query note($id: Int!) { main_notes(where: {id: {_eq: $id}}) { id } }`,
	}}
	if err := e.Prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	s, err := e.Schema("anonymous")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.QueryType().Fields()["note"] != nil {
		t.Fatal("an action named for one role must be hidden from another")
	}
}

func TestActionCannotWidenRole(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	// The action is named for the user role, so it is validated against that
	// role's schema. What it must not do is run as the server: the body is
	// executed through the caller's own schema, so a claim of another role
	// sees nothing.
	e.Actions = []Action{{
		Name:      "notes",
		Query:     true,
		Roles:     []string{"user"},
		Operation: `query notes { main_notes { id } }`,
	}}
	if err := e.Prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO notes (body) VALUES ('x')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ notes { id } }`,
		Context:       WithClaims(context.Background(), map[string]any{"x-hasura-role": "anonymous"}),
	})
	if len(res.Errors) == 0 {
		t.Fatalf("the action ran for a role that reads nothing: %v", res.Data)
	}
}

func TestActionMutationRunsStoredBody(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Writes: []string{"user"}, HasWrites: true},
	}, nil)
	e.Actions = []Action{{
		Name:      "publish",
		Mutation:  true,
		Operation: `mutation publish($body: String!) { insert_main_notes_one(object: {body: $body}) { id body } }`,
	}}
	if err := e.Prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if s.MutationType() == nil || s.MutationType().Fields()["publish"] == nil {
		t.Fatal("the action field is missing from the mutation root")
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `mutation { publish(body: "hi") { id body } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	row, _ := data["publish"].(map[string]any)
	if row == nil || row["body"] != "hi" {
		t.Fatalf("publish = %v", data)
	}
}

func TestPrepareRejectsBadActionBody(t *testing.T) {
	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	e.Actions = []Action{{
		Name:      "typo",
		Query:     true,
		Operation: `query typo { main_notes { nope } }`,
	}}
	err := e.Prepare()
	if err == nil {
		t.Fatal("a stored operation with an unknown field must fail prepare")
	}
	if !strings.Contains(err.Error(), "typo") {
		t.Fatalf("err = %v, want the action name", err)
	}
}

func TestActionFixedLiteralArgument(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	// The body fixes the limit itself, so the action takes no argument at all.
	e.Actions = []Action{{
		Name:      "latest",
		Query:     true,
		Operation: `query latest { main_notes(limit: 1, order_by: {id: desc}) { id body } }`,
	}}
	if err := e.Prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for _, body := range []string{"a", "b"} {
		if _, err := db.Exec(`INSERT INTO notes (body) VALUES (?)`, body); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ latest { id body } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	rows, _ := res.Data.(map[string]any)["latest"].([]any)
	if len(rows) != 1 {
		t.Fatalf("the stored limit did not apply: %v", res.Data)
	}
}

func TestActionSubscriptionStreamsStoredBody(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	e.Actions = []Action{{
		Name:      "notes",
		Query:     true,
		Operation: `query notes { main_notes { id } }`,
	}}
	if err := e.Prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO notes (body) VALUES ('first')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ch := graphql.Subscribe(graphql.Params{
		Schema:        s,
		RequestString: `subscription { notes { id } }`,
		Context:       ctx,
	})
	select {
	case res, ok := <-ch:
		if !ok {
			t.Fatal("subscription closed without a result")
		}
		if len(res.Errors) > 0 {
			t.Fatalf("errors: %v", res.Errors)
		}
		rows, _ := res.Data.(map[string]any)["notes"].([]any)
		if len(rows) != 1 {
			t.Fatalf("first payload = %v", res.Data)
		}
	case <-ctx.Done():
		t.Fatal("no initial payload")
	}
}

// twoBackendEngine builds an engine over two independent SQLite pools, the way
// the handler does for a multi-source endpoint: each table remembers its own
// backend and backend key.
func twoBackendEngine(t *testing.T, ddlA, ddlB string, exposes []Expose, policies map[string]*TablePolicy) (*Engine, *sql.DB, *sql.DB) {
	t.Helper()
	mk := func(ddl string) (*sql.DB, *testRuntime) {
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "gql.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("ddl: %v", err)
		}
		return db, &testRuntime{db: db}
	}
	dbA, rtA := mk(ddlA)
	dbB, rtB := mk(ddlB)
	tablesA, err := Introspect(context.Background(), dbA, []string{"main"})
	if err != nil {
		t.Fatalf("introspect a: %v", err)
	}
	tablesB, err := Introspect(context.Background(), dbB, []string{"main"})
	if err != nil {
		t.Fatalf("introspect b: %v", err)
	}
	merged := map[string]*Table{}
	for k, tb := range tablesA {
		tb.Backend = backend{d: SQLite, r: rtA}
		tb.BackendKey = "sqlite/a"
		merged[k] = tb
	}
	for k, tb := range tablesB {
		tb.Backend = backend{d: SQLite, r: rtB}
		tb.BackendKey = "sqlite/b"
		merged[k] = tb
	}
	return &Engine{Runtime: rtA, Tables: merged, Policies: policies, Exposes: exposes}, dbA, dbB
}

func TestTwoBackendsRouteEachRootField(t *testing.T) {
	e, dbA, dbB := twoBackendEngine(t,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name TEXT)`,
		[]Expose{{Table: "main.notes"}, {Table: "main.authors"}}, nil)
	if _, err := dbA.Exec(`INSERT INTO notes (id, body) VALUES (1, 'hi')`); err != nil {
		t.Fatalf("seed a: %v", err)
	}
	if _, err := dbB.Exec(`INSERT INTO authors (id, name) VALUES (1, 'ann')`); err != nil {
		t.Fatalf("seed b: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ main_notes { id body } main_authors { id name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	notes, _ := data["main_notes"].([]any)
	authors, _ := data["main_authors"].([]any)
	if len(notes) != 1 || len(authors) != 1 {
		t.Fatalf("notes = %v, authors = %v", data["main_notes"], data["main_authors"])
	}
	if row := authors[0].(map[string]any); row["name"] != "ann" {
		t.Fatalf("author = %v", row)
	}
}

func TestTwoBackendsRouteAggregates(t *testing.T) {
	e, dbA, dbB := twoBackendEngine(t,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name TEXT)`,
		[]Expose{{Table: "main.notes"}, {Table: "main.authors"}}, nil)
	if _, err := dbA.Exec(`INSERT INTO notes (id, body) VALUES (1, 'hi')`); err != nil {
		t.Fatalf("seed a: %v", err)
	}
	if _, err := dbB.Exec(`INSERT INTO authors (id, name) VALUES (1, 'ann')`); err != nil {
		t.Fatalf("seed b: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	for _, q := range []string{
		`{ main_notes_aggregate { aggregate { count } } }`,
		`{ main_authors_aggregate { aggregate { count } } }`,
	} {
		res := graphql.Do(graphql.Params{Schema: s, RequestString: q, Context: context.Background()})
		if len(res.Errors) > 0 {
			t.Fatalf("%s: %v", q, res.Errors)
		}
	}
}

func TestTwoBackendsWriteRoutesToOwnPool(t *testing.T) {
	e, dbA, dbB := twoBackendEngine(t,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name TEXT)`,
		[]Expose{
			{Table: "main.notes", HasWrites: true},
			{Table: "main.authors", HasWrites: true},
		}, nil)
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `mutation { insert_main_authors_one(object: {name: "ann"}) { id name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	var n int
	if err := dbB.QueryRow(`SELECT count(*) FROM authors`).Scan(&n); err != nil {
		t.Fatalf("count b: %v", err)
	}
	if n != 1 {
		t.Fatalf("authors rows in b = %d, want 1", n)
	}
	if err := dbA.QueryRow(`SELECT count(*) FROM notes`).Scan(&n); err != nil {
		t.Fatalf("count a: %v", err)
	}
	if n != 0 {
		t.Fatalf("notes rows in a = %d, want 0", n)
	}
}

func TestCrossBackendRelationshipIsNotEmitted(t *testing.T) {
	e, _, _ := twoBackendEngine(t,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name TEXT)`,
		[]Expose{{Table: "main.notes"}, {Table: "main.authors"}},
		map[string]*TablePolicy{
			"main.notes": {Relations: []Relation{{
				Name: "authors", Table: "main.authors", Many: true,
				Mapping: map[string]string{"id": "id"},
			}}},
		})
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	obj := s.QueryType().Fields()["main_notes"].Type.(*graphql.List).OfType.(*graphql.Object)
	if f := obj.Fields()["authors"]; f != nil {
		t.Fatal("a cross-backend relationship must not be a field")
	}
}

func TestCrossBackendRelationshipIsNotAFilter(t *testing.T) {
	e, _, _ := twoBackendEngine(t,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name TEXT)`,
		[]Expose{{Table: "main.notes"}, {Table: "main.authors"}},
		map[string]*TablePolicy{
			"main.notes": {Relations: []Relation{{
				Name: "authors", Table: "main.authors", Many: true,
				Mapping: map[string]string{"id": "id"},
			}}},
		})
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ main_notes(where: {authors: {name: {_eq: "ann"}}}) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatalf("a cross-backend filter must be rejected: %v", res.Data)
	}
}
