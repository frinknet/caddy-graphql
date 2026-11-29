package plugin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
)

func parse(t *testing.T, body string) (*GraphQL, error) {
	t.Helper()
	d := caddyfile.NewTestDispenser(body)
	m := new(GraphQL)
	return m, m.UnmarshalCaddyfile(d)
}

func TestParseBareAndBlockExpose(t *testing.T) {
	m, err := parse(t, `graphql {
		database main
		role     {http.request.header.X-Hasura-Role}
		policy   /srv/www/policy
		expose app.notes {
			reads  anonymous user
			writes user
		}
		expose app.tags
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Database != "main" || m.Policy != "/srv/www/policy" {
		t.Fatalf("config = %+v", m)
	}
	if len(m.Exposes) != 2 {
		t.Fatalf("exposes = %+v", m.Exposes)
	}
	notes := m.Exposes[0]
	if notes.Table != "app.notes" || len(notes.Reads) != 2 || len(notes.Writes) != 1 {
		t.Fatalf("notes = %+v", notes)
	}
	if tags := m.Exposes[1]; tags.Table != "app.tags" || len(tags.Reads) != 0 {
		t.Fatalf("tags = %+v", tags)
	}
}

func TestParseRejectsBadConfig(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"no expose", "graphql {\n\t\tdatabase main\n\t}", "at least one expose"},
		{"unknown option", "graphql {\n\t\texpose app.notes\n\t\tnope 1\n\t}", "unknown option"},
		{"unknown expose option", "graphql {\n\t\texpose app.notes {\n\t\t\tnope\n\t\t}\n\t}", "unknown expose option"},
		{"expose without table", "graphql {\n\t\texpose\n\t}", "argument"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parse(t, c.body); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestIsSubscription(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	if isSubscription(req, "subscription { x }") != true {
		t.Error("a subscription operation is a subscription")
	}
	if isSubscription(req, "{ x }") != false {
		t.Error("a query is not a subscription")
	}
	req.Header.Set("Accept", "text/event-stream")
	if isSubscription(req, "{ x }") != true {
		t.Error("the Accept header makes it a subscription")
	}
}

func TestHasuraClaims(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	req.Header.Set("X-Hasura-Role", "user")
	req.Header.Set("X-Hasura-User-Id", "7")
	req.Header.Set("Authorization", "Bearer x")
	claims := hasuraClaims(req)
	if claims["x-hasura-role"] != "user" || claims["x-hasura-user-id"] != "7" {
		t.Fatalf("claims = %v", claims)
	}
	if _, ok := claims["authorization"]; ok {
		t.Error("only x-hasura-* headers are claims")
	}
}

func TestSchemaOf(t *testing.T) {
	if got := schemaOf("app.notes"); got != "app" {
		t.Fatalf("schemaOf = %q", got)
	}
	if got := schemaOf("notes"); got != "notes" {
		t.Fatalf("schemaOf = %q", got)
	}
}

var _ = graphql.Expose{}

func TestParseAction(t *testing.T) {
	m, err := parse(t, `graphql {
		database main
		expose app.notes
		action note query "query note($id: Int!) { app_notes(where: {id: {_eq: $id}}) { id } }" {
			roles user
		}
		action publish mutation "mutation publish($body: String!) { insert_app_notes_one(object: {body: $body}) { id } }"
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(m.Actions) != 2 {
		t.Fatalf("actions = %+v", m.Actions)
	}
	note := m.Actions[0]
	if note.Name != "note" || !note.Query || note.Mutation || len(note.Roles) != 1 || note.Roles[0] != "user" {
		t.Fatalf("note = %+v", note)
	}
	publish := m.Actions[1]
	if publish.Name != "publish" || !publish.Mutation || publish.Query || len(publish.Roles) != 0 {
		t.Fatalf("publish = %+v", publish)
	}
}

func TestParseRejectsBadAction(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"no kind", "graphql {\n\t\texpose app.notes\n\t\taction a\n\t}", "argument"},
		{"bad kind", "graphql {\n\t\texpose app.notes\n\t\taction a nope \"{ x }\"\n\t}", "must be query or mutation"},
		{"no body", "graphql {\n\t\texpose app.notes\n\t\taction a query\n\t}", "argument"},
		{"unknown option", "graphql {\n\t\texpose app.notes\n\t\taction a query \"{ x }\" {\n\t\t\tnope\n\t\t}\n\t}", "unknown action option"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parse(t, c.body); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestParseDatabasesMergesSources(t *testing.T) {
	m, err := parse(t, `graphql {
		databases sqlite:main sqlite:other
		expose app.notes
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(m.Sources) != 2 {
		t.Fatalf("sources = %+v", m.Sources)
	}
	if m.Sources[0].Backend != "sqlite" || m.Sources[0].Database != "main" {
		t.Fatalf("source 0 = %+v", m.Sources[0])
	}
	if m.Sources[1].Backend != "sqlite" || m.Sources[1].Database != "other" {
		t.Fatalf("source 1 = %+v", m.Sources[1])
	}
}

func TestParseBackendBlockMergesSources(t *testing.T) {
	m, err := parse(t, `graphql {
		backend sqlite { database main }
		backend pgsql  { database analytics }
		expose app.notes
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(m.Sources) != 2 {
		t.Fatalf("sources = %+v", m.Sources)
	}
	if m.Sources[1].Backend != "pgsql" || m.Sources[1].Database != "analytics" {
		t.Fatalf("source 1 = %+v", m.Sources[1])
	}
}

func TestParseRejectsBadDatabases(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"no args", "graphql {\n\t\tdatabases\n\t\texpose app.notes\n\t}", "argument"},
		{"no colon", "graphql {\n\t\tdatabases sqlite\n\t\texpose app.notes\n\t}", "must be backend:database"},
		{"empty database", "graphql {\n\t\tdatabases sqlite:\n\t\texpose app.notes\n\t}", "must be backend:database"},
		{"unknown backend option", "graphql {\n\t\tbackend sqlite { nope x }\n\t\texpose app.notes\n\t}", "unknown backend option"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parse(t, c.body); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}
