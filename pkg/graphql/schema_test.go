package graphql

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func (r *testRuntime) Watch(schema string) <-chan struct{} {
	ch := make(chan struct{}, 1)
	close(ch)
	return ch
}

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
		Context:       WithClaims(context.Background(), map[string]any{"x-graphql-role": "anonymous"}),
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

func TestCrossBackendRelationshipIsEmitted(t *testing.T) {
	e, dbA, dbB := twoBackendEngine(t,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name TEXT)`,
		[]Expose{{Table: "main.notes"}, {Table: "main.authors"}},
		map[string]*TablePolicy{
			"main.notes": {Relations: []Relation{{
				Name: "authors", Table: "main.authors", Many: true,
				Mapping: map[string]string{"id": "id"},
			}}},
		})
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
	obj := s.QueryType().Fields()["main_notes"].Type.(*graphql.List).OfType.(*graphql.Object)
	if f := obj.Fields()["authors"]; f == nil {
		t.Fatal("a cross-backend relationship must be a field")
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ main_notes { id body authors { name } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	rows, _ := data["main_notes"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", data)
	}
	row := rows[0].(map[string]any)
	authors, _ := row["authors"].([]any)
	if len(authors) != 1 {
		t.Fatalf("cross-backend authors = %v, want 1", row["authors"])
	}
	if a := authors[0].(map[string]any); a["name"] != "ann" {
		t.Fatalf("author = %v", a)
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

func TestUpdateSetOperators(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
	}, map[string]*TablePolicy{
		"main.notes": {Roles: map[string]*Role{
			"user": {
				Select: []string{"id", "body", "author_id"},
				Update: &UpdatePerm{Columns: []string{"body", "author_id"}},
			},
		}},
	})
	if _, err := db.Exec(`INSERT INTO notes (id, body, author_id) VALUES (1, 'hello', 5)`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `mutation { update_main_notes(where: {id: {_eq: 1}}, _set: {author_id: {_inc: 3}}) }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	var authorID int
	if err := db.QueryRow(`SELECT author_id FROM notes WHERE id = 1`).Scan(&authorID); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if authorID != 8 {
		t.Fatalf("author_id = %d, want 8 after _inc", authorID)
	}
}

func TestUpdateSetLiteralStillWorks(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
	}, map[string]*TablePolicy{
		"main.notes": {Roles: map[string]*Role{
			"user": {
				Select: []string{"id", "body"},
				Update: &UpdatePerm{Columns: []string{"body"}},
			},
		}},
	})
	if _, err := db.Exec(`INSERT INTO notes (id, body) VALUES (1, 'hello')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `mutation { update_main_notes(where: {id: {_eq: 1}}, _set: {body: "world"}) }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	var body string
	if err := db.QueryRow(`SELECT body FROM notes WHERE id = 1`).Scan(&body); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if body != "world" {
		t.Fatalf("body = %q, want world", body)
	}
}

func TestDistinctOnCollapsesPerValue(t *testing.T) {
	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	for _, row := range []struct {
		body     string
		authorID int
	}{
		{"a", 1}, {"b", 1}, {"c", 2},
	} {
		if _, err := db.Exec(`INSERT INTO notes (body, author_id) VALUES (?, ?)`, row.body, row.authorID); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ main_notes(distinct_on: ["author_id"], order_by: {id: asc}) { id author_id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	rows, _ := res.Data.(map[string]any)["main_notes"].([]any)
	if len(rows) != 2 {
		t.Fatalf("distinct_on should collapse to 2 rows, got %d: %v", len(rows), rows)
	}
}

// TestTriggerFiresOnInsert starts a webhook server, declares a trigger on
// main.notes, runs an insert, and asserts the POST arrives with the new row.
func TestTriggerFiresOnInsert(t *testing.T) {
	var got map[string]any
	done := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got = body
		done <- struct{}{}
	}))
	defer srv.Close()

	e, db := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
	}, map[string]*TablePolicy{
		"main.notes": {Roles: map[string]*Role{
			"user": {Select: []string{"id", "body"}, Insert: &InsertPerm{Columns: []string{"body"}}},
		}, Triggers: []Trigger{{
			Name: "note_created",
			On:   TriggerOn{Insert: true},
			URL:  srv.URL,
		}},
		}})
	if _, err := db.Exec(`INSERT INTO notes (id, body) VALUES (1, 'seed')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `mutation { insert_main_notes_one(object: {body: "hi"}) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("trigger did not fire")
	}
	if got["trigger"] != "note_created" || got["op"] != "INSERT" {
		t.Fatalf("payload = %v", got)
	}
	data, _ := got["data"].(map[string]any)
	if data["body"] != "hi" {
		t.Fatalf("data = %v, want body hi", data)
	}
}

// TestTriggerRespectsFilter asserts a trigger whose filter does not match the
// mutated row stays silent.
func TestTriggerRespectsFilter(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}, Writes: []string{"user"}, HasWrites: true},
	}, map[string]*TablePolicy{
		"main.notes": {Roles: map[string]*Role{
			"user": {Select: []string{"id", "body"}, Insert: &InsertPerm{Columns: []string{"body"}}},
		}, Triggers: []Trigger{{
			Name:   "big_only",
			On:     TriggerOn{Insert: true},
			URL:    srv.URL,
			Filter: map[string]any{"id": map[string]any{"_gt": 100}},
		}},
		}})
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `mutation { insert_main_notes_one(object: {body: "hi"}) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	time.Sleep(300 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("filtered trigger fired %d times, want 0", n)
	}
}

// TestRemoteStitchingReturnsTypedResult verifies that a stitched remote field
// returns a properly typed result (not a JSON scalar) and forwards the full
// query with arguments and nested selection upstream.
func TestRemoteStitchingReturnsTypedResult(t *testing.T) {
	// A minimal upstream GraphQL server.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		// Return a typed result.
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"users": []any{
					map[string]any{"id": 1, "name": "ann"},
					map[string]any{"id": 2, "name": "bob"},
				},
			},
		})
	}))
	defer upstream.Close()

	e, _ := newTestEngine(t, schemaDDL, []Expose{
		{Table: "main.notes", Reads: []string{"user"}},
	}, nil)
	e.Remotes = []RemoteSource{{
		Name:   "ext",
		URL:    upstream.URL,
		Client: upstream.Client(),
		Fields: []string{"users"},
		Types: map[string]*RemoteType{
			"Query": {Kind: "OBJECT", Fields: []RemoteField{
				{Name: "users", Type: "[User!]!"},
			}},
			"User": {Kind: "OBJECT", Fields: []RemoteField{
				{Name: "id", Type: "Int!"},
				{Name: "name", Type: "String!"},
			}},
			"Int":    {Kind: "SCALAR"},
			"String": {Kind: "SCALAR"},
		},
	}}
	s, err := e.Schema("user")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	// The remote field should be in the query root with a proper list type.
	f := s.QueryType().Fields()["ext_users"]
	if f == nil {
		t.Fatal("ext_users missing from query root")
	}
	// The type should be a list of User objects, not a JSON scalar.
	// [User!]! = NonNull(List(NonNull(User)))
	nn, ok := f.Type.(*graphql.NonNull)
	if !ok {
		t.Fatalf("ext_users type = %T, want *graphql.NonNull", f.Type)
	}
	list, ok := nn.OfType.(*graphql.List)
	if !ok {
		t.Fatalf("ext_users non-null inner = %T, want *graphql.List", nn.OfType)
	}
	elemNN, ok := list.OfType.(*graphql.NonNull)
	if !ok {
		t.Fatalf("ext_users list element = %T, want *graphql.NonNull", list.OfType)
	}
	obj, ok := elemNN.OfType.(*graphql.Object)
	if !ok {
		t.Fatalf("ext_users element inner = %T, want *graphql.Object", elemNN.OfType)
	}
	if obj.Name() != "User" {
		t.Fatalf("element type name = %q, want User", obj.Name())
	}
	// Query it and verify the result is properly typed.
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ ext_users { id name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	users, _ := data["ext_users"].([]any)
	if len(users) != 2 {
		t.Fatalf("users = %v, want 2", data["ext_users"])
	}
	if u := users[0].(map[string]any); u["name"] != "ann" {
		t.Fatalf("user = %v", u)
	}
}

// TestCrossBackendRelationshipStitchesData verifies that a cross-backend
// relationship returns stitched data by querying the child backend separately.
func TestCrossBackendRelationshipStitchesData(t *testing.T) {
	e, dbA, dbB := twoBackendEngine(t,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE authors (id INTEGER PRIMARY KEY, name TEXT)`,
		[]Expose{{Table: "main.notes"}, {Table: "main.authors"}},
		map[string]*TablePolicy{
			"main.authors": {Relations: []Relation{{
				Name: "notes", Table: "main.notes", Many: true,
				Mapping: map[string]string{"id": "id"},
			}}},
		})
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
		RequestString: `{ main_authors { name notes { body } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data := res.Data.(map[string]any)
	rows, _ := data["main_authors"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", data)
	}
	row := rows[0].(map[string]any)
	notes, _ := row["notes"].([]any)
	if len(notes) != 1 {
		t.Fatalf("cross-backend notes = %v, want 1 (row: %v)", row["notes"], row)
	}
	if n := notes[0].(map[string]any); n["body"] != "hi" {
		t.Fatalf("note = %v", n)
	}
}
