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
