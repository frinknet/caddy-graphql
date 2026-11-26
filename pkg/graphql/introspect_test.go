package graphql

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func testDB(t *testing.T, ddl string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "gql.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("ddl: %v", err)
	}
	return db
}

const schemaDDL = `
CREATE TABLE authors (
    id   INTEGER PRIMARY KEY,
    name TEXT NOT NULL
);
CREATE TABLE notes (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    body      TEXT NOT NULL,
    author_id INTEGER REFERENCES authors(id)
);
CREATE VIEW recent_notes AS SELECT id, body FROM notes;
`

func TestIntrospectTablesViewsAndColumns(t *testing.T) {
	db := testDB(t, schemaDDL)
	tables, err := Introspect(context.Background(), db, []string{"main"})
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	if len(tables) != 3 {
		t.Fatalf("got %d tables, want 3: %v", len(tables), tables)
	}
	notes, ok := tables["main.notes"]
	if !ok {
		t.Fatalf("main.notes missing: %v", tables)
	}
	if notes.View {
		t.Error("notes is a table, not a view")
	}
	if len(notes.Columns) != 3 {
		t.Fatalf("notes has %d columns, want 3", len(notes.Columns))
	}
	if pk, ok := notes.PrimaryKey(); !ok || pk != "id" {
		t.Fatalf("primary key = %q, %v; want id, true", pk, ok)
	}
	recent, ok := tables["main.recent_notes"]
	if !ok {
		t.Fatalf("main.recent_notes missing: %v", tables)
	}
	if !recent.View {
		t.Error("recent_notes is a view, not a table")
	}
}

func TestIntrospectForeignKeys(t *testing.T) {
	db := testDB(t, schemaDDL)
	tables, err := Introspect(context.Background(), db, []string{"main"})
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	notes := tables["main.notes"]
	if len(notes.ForeignKeys) != 1 {
		t.Fatalf("notes has %d foreign keys, want 1", len(notes.ForeignKeys))
	}
	fk := notes.ForeignKeys[0]
	if fk.Column != "author_id" || fk.RefTable != "authors" || fk.RefColumn != "id" {
		t.Fatalf("fk = %+v, want author_id -> authors.id", fk)
	}
}

func TestIntrospectOnlyNamedSchemas(t *testing.T) {
	db := testDB(t, schemaDDL)
	tables, err := Introspect(context.Background(), db, nil)
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	if len(tables) != 0 {
		t.Fatalf("no schemas named, got %d tables", len(tables))
	}
}

func TestQuoteIdent(t *testing.T) {
	if got := QuoteIdent(`a"b`); got != `"a""b"` {
		t.Fatalf("QuoteIdent = %s", got)
	}
}
