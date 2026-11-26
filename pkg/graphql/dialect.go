package graphql

import (
	"context"
	"database/sql"
	"strings"
)

// Dialect is the per-engine SQL surface the GraphQL engine needs. Everything
// above it (selection flattening, roles, policies, relationships, the SSE
// subscription loop) is shared; only the four things that differ between
// SQLite, PostgreSQL and MySQL live here. A backend plugin selects a dialect
// by its module id, so one engine serves all three unchanged.
type Dialect interface {
	// Name is the engine identifier: "sqlite", "postgres" or "mysql".
	Name() string

	// QuoteIdent quotes one identifier (column or table).
	QuoteIdent(s string) string

	// QuoteLit quotes a string literal.
	QuoteLit(s string) string

	// ILike is the case-insensitive LIKE operator: ILIKE on PostgreSQL, LIKE on
	// engines whose LIKE already folds case.
	ILike() string

	// Similar is the SIMILAR TO operator, or "" when the engine lacks it.
	Similar() string

	// Regex is the regex match operator for case-sensitive (ci=false) or
	// insensitive (ci=true) matching, or "" when the engine lacks it.
	Regex(ci bool) string

	// Placeholder returns the bind placeholder for the 1-based argument n.
	// SQLite and MySQL use "?"; PostgreSQL uses "$n".
	Placeholder(n int) string

	// JSONObject renders the engine's JSON object constructor from already
	// rendered "key, value" pairs.
	JSONObject(pairs []string) string

	// JSONArray wraps a rendered object expression in the engine's array
	// aggregation, so a nested selection is one correlated subquery.
	JSONArray(objExpr string) string

	// DecodeJSON normalizes a value read from the aggregated "data" column
	// into the bytes of a JSON document. SQLite and MySQL hand back a string;
	// PostgreSQL jsonb hands back []byte. ok is false for a NULL.
	DecodeJSON(v any) (raw []byte, ok bool)

	// SupportsReturning reports whether INSERT/UPDATE/DELETE ... RETURNING is
	// native (SQLite and PostgreSQL). MySQL emulates it.
	SupportsReturning() bool

	// LastInsertIDExpr is the SQL expression yielding the just-inserted row's
	// id for engines without RETURNING, or "" when unsupported. MySQL returns
	// "LAST_INSERT_ID()".
	LastInsertIDExpr() string

	// Introspect reads the tables, views, columns and foreign keys of the
	// named schemas through the borrowed pool, keyed by lowercased
	// "schema.table".
	Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*Table, error)
}

// SQLite is the default dialect. The package-level QuoteIdent, QuoteLit and
// Introspect predate the abstraction and delegate here, so existing callers
// and tests keep their exact behaviour.
var SQLite Dialect = sqliteDialect{}

type sqliteDialect struct{}

func (sqliteDialect) Name() string               { return "sqlite" }
func (sqliteDialect) QuoteIdent(s string) string { return quoteIdentSQLite(s) }
func (sqliteDialect) QuoteLit(s string) string   { return quoteLitSQLite(s) }
func (sqliteDialect) Placeholder(int) string     { return "?" }
func (sqliteDialect) ILike() string              { return "LIKE" }
func (sqliteDialect) Similar() string            { return "" }
func (sqliteDialect) Regex(bool) string          { return "" }
func (sqliteDialect) SupportsReturning() bool    { return true }
func (sqliteDialect) LastInsertIDExpr() string   { return "" }

func (sqliteDialect) JSONObject(pairs []string) string {
	return "json_object(" + strings.Join(pairs, ", ") + ")"
}

func (sqliteDialect) JSONArray(objExpr string) string {
	return "json_group_array(" + objExpr + ")"
}

func (sqliteDialect) DecodeJSON(v any) ([]byte, bool) {
	switch t := v.(type) {
	case string:
		return []byte(t), t != ""
	case []byte:
		return t, len(t) > 0
	default:
		return nil, false
	}
}

func (sqliteDialect) Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*Table, error) {
	return introspectSQLite(ctx, db, schemas)
}

// Postgres serves PostgreSQL. jsonb aggregation returns []byte, placeholders are
// $n, and introspection reads information_schema.
var Postgres Dialect = pgDialect{}

type pgDialect struct{}

func (pgDialect) Name() string               { return "postgres" }
func (pgDialect) QuoteIdent(s string) string { return quoteIdentSQLite(s) }
func (pgDialect) QuoteLit(s string) string   { return quoteLitSQLite(s) }
func (pgDialect) Placeholder(n int) string   { return "$" + itoa(n) }
func (pgDialect) ILike() string              { return "ILIKE" }
func (pgDialect) Similar() string            { return "SIMILAR TO" }
func (pgDialect) Regex(ci bool) string {
	if ci {
		return "~*"
	}
	return "~"
}
func (pgDialect) SupportsReturning() bool  { return true }
func (pgDialect) LastInsertIDExpr() string { return "" }

func (pgDialect) JSONObject(pairs []string) string {
	return "jsonb_build_object(" + strings.Join(pairs, ", ") + ")"
}

func (pgDialect) JSONArray(objExpr string) string { return "jsonb_agg(" + objExpr + ")" }

func (pgDialect) DecodeJSON(v any) ([]byte, bool) {
	switch t := v.(type) {
	case []byte:
		return t, len(t) > 0
	case string:
		return []byte(t), t != ""
	default:
		return nil, false
	}
}

func (pgDialect) Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*Table, error) {
	return introspectInformationSchema(ctx, db, schemas, "$", "pg_", "table_schema")
}

// MySQL serves MySQL and MariaDB. It has no RETURNING, so the insert path reads
// the row back with LAST_INSERT_ID().
var MySQL Dialect = mysqlDialect{}

type mysqlDialect struct{}

func (mysqlDialect) Name() string               { return "mysql" }
func (mysqlDialect) QuoteIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
func (mysqlDialect) QuoteLit(s string) string   { return quoteLitSQLite(s) }
func (mysqlDialect) Placeholder(int) string     { return "?" }
func (mysqlDialect) ILike() string              { return "LIKE" }
func (mysqlDialect) Similar() string            { return "" }
func (mysqlDialect) Regex(bool) string          { return "REGEXP" }
func (mysqlDialect) SupportsReturning() bool    { return false }
func (mysqlDialect) LastInsertIDExpr() string   { return "LAST_INSERT_ID()" }

func (mysqlDialect) JSONObject(pairs []string) string {
	return "json_object(" + strings.Join(pairs, ", ") + ")"
}

func (mysqlDialect) JSONArray(objExpr string) string { return "json_arrayagg(" + objExpr + ")" }

func (mysqlDialect) DecodeJSON(v any) ([]byte, bool) {
	switch t := v.(type) {
	case []byte:
		return t, len(t) > 0
	case string:
		return []byte(t), t != ""
	default:
		return nil, false
	}
}

func (mysqlDialect) Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*Table, error) {
	return introspectInformationSchema(ctx, db, schemas, "?", "", "table_schema")
}

// itoa is a tiny allocation-free integer formatter for placeholder numbers.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
