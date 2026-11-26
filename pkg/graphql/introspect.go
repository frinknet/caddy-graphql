package graphql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Column is one column of an exposed table or view.
type Column struct {
	Name    string
	Type    string
	NotNull bool
	PK      int
}

// ForeignKey is one side of a foreign key constraint: the column on this table
// and the column it points at on another table.
type ForeignKey struct {
	Column    string
	RefTable  string
	RefColumn string
}

// Table is one exposed table or view. A view is read-only for every role.
type Table struct {
	Schema      string
	Name        string
	View        bool
	Columns     []Column
	ForeignKeys []ForeignKey

	// Backend is the database this table was introspected from. The engine
	// routes reads and writes for the table through it, so one schema can span
	// several backends. Nil means the engine's default backend.
	Backend Backend
	// BackendKey identifies the backend group for cross-backend checks.
	BackendKey string
}

// Qualified is the `schema.table` spelling every statement uses.
func (t *Table) Qualified() string { return t.Schema + "." + t.Name }

// Column looks up a column by name, case-insensitively, the way SQLite does.
func (t *Table) Column(name string) (Column, bool) {
	for _, c := range t.Columns {
		if strings.EqualFold(c.Name, name) {
			return c, true
		}
	}
	return Column{}, false
}

// PrimaryKey names the single-column primary key, if the table has one.
func (t *Table) PrimaryKey() (string, bool) {
	best, name := 0, ""
	for _, c := range t.Columns {
		if c.PK > best {
			best, name = c.PK, c.Name
		}
	}
	return name, name != ""
}

// QuoteIdent quotes one SQLite identifier.
func QuoteIdent(s string) string { return quoteIdentSQLite(s) }

func quoteIdentSQLite(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// Introspect reads the columns and foreign keys of every table and view in the
// named schemas, keyed by lowercased `schema.table`, using the SQLite dialect.
func Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*Table, error) {
	return introspectSQLite(ctx, db, schemas)
}

func introspectSQLite(ctx context.Context, db *sql.DB, schemas []string) (map[string]*Table, error) {
	out := make(map[string]*Table)
	for _, schema := range schemas {
		rows, err := db.QueryContext(ctx,
			"SELECT name, type FROM "+quoteIdentSQLite(schema)+".sqlite_master "+
				"WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%' ORDER BY name")
		if err != nil {
			return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
		}
		var names, kinds []string
		for rows.Next() {
			var name, kind string
			if err := rows.Scan(&name, &kind); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
			}
			names, kinds = append(names, name), append(kinds, kind)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
		}
		for i, name := range names {
			t := &Table{Schema: schema, Name: name, View: kinds[i] == "view"}
			if err := t.load(ctx, db); err != nil {
				return nil, err
			}
			out[strings.ToLower(t.Qualified())] = t
		}
	}
	return out, nil
}

func (t *Table) load(ctx context.Context, db *sql.DB) error {
	colRows, err := db.QueryContext(ctx,
		`SELECT name, type, "notnull", pk FROM pragma_table_info(?, ?)`,
		t.Name, t.Schema)
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	for colRows.Next() {
		var c Column
		var typ sql.NullString
		if err := colRows.Scan(&c.Name, &typ, &c.NotNull, &c.PK); err != nil {
			colRows.Close()
			return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
		}
		c.Type = typ.String
		t.Columns = append(t.Columns, c)
	}
	err = colRows.Err()
	colRows.Close()
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}

	fkRows, err := db.QueryContext(ctx,
		`SELECT "from", "table", "to" FROM pragma_foreign_key_list(?, ?)`,
		t.Name, t.Schema)
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	for fkRows.Next() {
		var fk ForeignKey
		var to sql.NullString
		if err := fkRows.Scan(&fk.Column, &fk.RefTable, &to); err != nil {
			fkRows.Close()
			return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
		}
		fk.RefColumn = to.String
		if fk.RefColumn == "" {
			fk.RefColumn = "rowid"
		}
		t.ForeignKeys = append(t.ForeignKeys, fk)
	}
	err = fkRows.Err()
	fkRows.Close()
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	return nil
}

// introspectInformationSchema reads tables, columns, primary keys and foreign
// keys from information_schema, the standard catalog shared by PostgreSQL and
// MySQL. ph renders the placeholder for the 1-based argument position: "$" for
// PostgreSQL ($1, $2, ...), "?" for MySQL. exclude, when non-empty, drops
// system schemas whose name has that prefix.
func introspectInformationSchema(ctx context.Context, db *sql.DB, schemas []string, ph, exclude, schemaCol string) (map[string]*Table, error) {
	p := func(n int) string {
		if ph == "$" {
			return "$" + itoa(n)
		}
		return "?"
	}
	out := make(map[string]*Table)
	for _, schema := range schemas {
		listSQL := "SELECT table_name, table_type FROM information_schema.tables WHERE " +
			schemaCol + " = " + p(1) + " AND table_type IN ('BASE TABLE','VIEW')" +
			" ORDER BY table_name"

		var names, kinds []string
		err := func() error {
			rows, err := db.QueryContext(ctx, listSQL, schema)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var name, typ string
				if err := rows.Scan(&name, &typ); err != nil {
					return err
				}
				names = append(names, name)
				kinds = append(kinds, typ)
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
		}
		for i, name := range names {
			t := &Table{Schema: schema, Name: name, View: strings.EqualFold(kinds[i], "VIEW")}
			if err := t.loadInformationSchema(ctx, db, schemaCol, p); err != nil {
				return nil, err
			}
			out[strings.ToLower(t.Qualified())] = t
		}
	}
	return out, nil
}

func (t *Table) loadInformationSchema(ctx context.Context, db *sql.DB, schemaCol string, p func(int) string) error {
	colSQL := "SELECT column_name, data_type, is_nullable FROM information_schema.columns WHERE " +
		schemaCol + " = " + p(1) + " AND table_name = " + p(2) + " ORDER BY ordinal_position"
	colRows, err := db.QueryContext(ctx, colSQL, t.Schema, t.Name)
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	for colRows.Next() {
		var c Column
		var nullable sql.NullString
		if err := colRows.Scan(&c.Name, &c.Type, &nullable); err != nil {
			colRows.Close()
			return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
		}
		c.NotNull = strings.EqualFold(nullable.String, "NO")
		t.Columns = append(t.Columns, c)
	}
	err = colRows.Err()
	colRows.Close()
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}

	pkSQL := "SELECT kcu.column_name FROM information_schema.table_constraints tc " +
		"JOIN information_schema.key_column_usage kcu " +
		"ON kcu.constraint_name = tc.constraint_name AND kcu." + schemaCol + " = tc." + schemaCol + " " +
		"WHERE tc.constraint_type = 'PRIMARY KEY' AND tc." + schemaCol + " = " + p(1) +
		" AND tc.table_name = " + p(2)
	pkRows, err := db.QueryContext(ctx, pkSQL, t.Schema, t.Name)
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	pkIndex := 0
	for pkRows.Next() {
		var name string
		if err := pkRows.Scan(&name); err != nil {
			pkRows.Close()
			return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
		}
		pkIndex++
		for i := range t.Columns {
			if strings.EqualFold(t.Columns[i].Name, name) {
				t.Columns[i].PK = pkIndex
			}
		}
	}
	err = pkRows.Err()
	pkRows.Close()
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}

	fkSQL := "SELECT kcu.column_name, ccu.table_name, ccu.column_name " +
		"FROM information_schema.table_constraints tc " +
		"JOIN information_schema.key_column_usage kcu " +
		"ON kcu.constraint_name = tc.constraint_name AND kcu." + schemaCol + " = tc." + schemaCol + " " +
		"JOIN information_schema.constraint_column_usage ccu " +
		"ON ccu.constraint_name = tc.constraint_name AND ccu." + schemaCol + " = tc." + schemaCol + " " +
		"WHERE tc.constraint_type = 'FOREIGN KEY' AND tc." + schemaCol + " = " + p(1) +
		" AND tc.table_name = " + p(2)
	fkRows, err := db.QueryContext(ctx, fkSQL, t.Schema, t.Name)
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	for fkRows.Next() {
		var fk ForeignKey
		if err := fkRows.Scan(&fk.Column, &fk.RefTable, &fk.RefColumn); err != nil {
			fkRows.Close()
			return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
		}
		t.ForeignKeys = append(t.ForeignKeys, fk)
	}
	err = fkRows.Err()
	fkRows.Close()
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	return nil
}
