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
