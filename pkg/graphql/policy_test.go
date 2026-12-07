package graphql

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/caddyserver/caddy/v2"
)

type fakeFS struct {
	root string
}

func (f fakeFS) Open(name string) (fs.File, error) {
	if filepath.IsAbs(name) {
		return os.Open(name)
	}
	return os.Open(filepath.Join(f.root, name))
}
func (f fakeFS) Stat(name string) (fs.FileInfo, error) {
	if filepath.IsAbs(name) {
		return os.Stat(name)
	}
	return os.Stat(filepath.Join(f.root, name))
}
func (f fakeFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if filepath.IsAbs(name) {
		return os.ReadDir(name)
	}
	return os.ReadDir(filepath.Join(f.root, name))
}

type fakeFileSystems struct {
	m map[string]fs.FS
}

func (f fakeFileSystems) Register(k string, v fs.FS) {}
func (f fakeFileSystems) Unregister(k string)        {}
func (f fakeFileSystems) Get(k string) (fs.FS, bool) { v, ok := f.m[k]; return v, ok }
func (f fakeFileSystems) Default() fs.FS             { return f.m["default"] }

var _ caddy.FileSystems = fakeFileSystems{}

func writePolicy(t *testing.T, dir, table, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, table+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write policy: %v", err)
	}
}

func TestLoadPolicyMissingFileIsFullAccess(t *testing.T) {
	p, err := LoadPolicy(nil, t.TempDir(), "app.notes")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(p.Relations) != 0 || len(p.Fields) != 0 || len(p.Roles) != 0 {
		t.Fatalf("missing file should be empty: %+v", p)
	}
}

func TestLoadPolicyNoDirIsFullAccess(t *testing.T) {
	p, err := LoadPolicy(nil, "", "app.notes")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if p.Roles == nil {
		t.Fatal("roles map is nil")
	}
}

func TestLoadPolicyRelationshipsAndFields(t *testing.T) {
	dir := t.TempDir()
	writePolicy(t, dir, "app_notes", `
relationships:
  author:
    table: app.authors
    mapping:
      author_id: id
  comments:
    table: app.comments
    mapping:
      id: note_id
    many: true
fields:
  word_count:
    sql: "SELECT length(body) FROM app.notes WHERE id = :id"
role:
  user:
    select: [id, body]
    insert:
      columns: [body]
`)
	p, err := LoadPolicy(nil, dir, "app.notes")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(p.Relations) != 2 {
		t.Fatalf("got %d relations, want 2", len(p.Relations))
	}
	byName := map[string]Relation{}
	for _, r := range p.Relations {
		byName[r.Name] = r
	}
	author, ok := byName["author"]
	if !ok {
		t.Fatalf("author missing: %+v", byName)
	}
	if author.Table != "app.authors" || author.Many {
		t.Fatalf("author = %+v", author)
	}
	if author.Mapping["author_id"] != "id" {
		t.Fatalf("author mapping = %+v", author.Mapping)
	}
	comments := byName["comments"]
	if !comments.Many {
		t.Fatalf("comments should be many: %+v", comments)
	}
	if len(p.Fields) != 1 || p.Fields[0].Name != "word_count" {
		t.Fatalf("fields = %+v", p.Fields)
	}
	role, ok := p.Roles["user"]
	if !ok || role == nil {
		t.Fatalf("user role missing: %+v", p.Roles)
	}
	if !role.Allows("id") || role.Allows("author_id") {
		t.Errorf("select columns wrong: %+v", role.Select)
	}
	if !role.CanInsert() || role.CanUpdate() || role.CanDelete() {
		t.Errorf("permissions wrong: %+v", role)
	}
}

func TestLoadPolicyRejectsIncompleteEntries(t *testing.T) {
	cases := []struct{ name, body string }{
		{"relation without table", "relationships:\n  a:\n    mapping:\n      x: y\n"},
		{"relation without mapping", "relationships:\n  a:\n    table: app.b\n"},
		{"field without sql", "fields:\n  f:\n    other: 1\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writePolicy(t, dir, "app_notes", c.body)
			if _, err := LoadPolicy(nil, dir, "app.notes"); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestLoadPolicyRejectsBadYAML(t *testing.T) {
	dir := t.TempDir()
	writePolicy(t, dir, "app_notes", "role: [not, a, map]\n")
	if _, err := LoadPolicy(nil, dir, "app.notes"); err == nil {
		t.Fatal("expected an error")
	}
}

func TestRoleNilDeniesEverything(t *testing.T) {
	var r *Role
	if r.Allows("id") || r.CanInsert() || r.CanUpdate() || r.CanDelete() {
		t.Fatal("a nil role must deny everything")
	}
}

func TestLoadPolicyReadsFromDefaultFilesystem(t *testing.T) {
	dir := t.TempDir()
	writePolicy(t, dir, "app_notes", `
role:
  user:
    select: [id]
`)
	fsyses := fakeFileSystems{m: map[string]fs.FS{"default": fakeFS{root: dir}}}
	p, err := LoadPolicy(fsyses, dir, "app.notes")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	role, ok := p.Roles["user"]
	if !ok || role == nil || !role.Allows("id") {
		t.Fatalf("expected user role allowing id, got %+v", p.Roles)
	}
}

func TestLoadPolicyReadsFromPrefixedFilesystem(t *testing.T) {
	dir := t.TempDir()
	writePolicy(t, dir, "app_notes", `
role:
  user:
    select: [id]
`)
	fsyses := fakeFileSystems{m: map[string]fs.FS{"app": fakeFS{root: dir}}}
	p, err := LoadPolicy(fsyses, "app:.", "app.notes")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	role, ok := p.Roles["user"]
	if !ok || role == nil || !role.Allows("id") {
		t.Fatalf("expected user role allowing id, got %+v", p.Roles)
	}
}

func TestLoadPolicyUnknownPrefixedFilesystemErrors(t *testing.T) {
	fsyses := fakeFileSystems{m: map[string]fs.FS{"app": fakeFS{root: t.TempDir()}}}
	if _, err := LoadPolicy(fsyses, "nope:.", "app.notes"); err == nil {
		t.Fatal("expected an error for unknown filesystem")
	}
}

func TestLoadPolicyMissingFileInPrefixedFilesystemIsFullAccess(t *testing.T) {
	fsyses := fakeFileSystems{m: map[string]fs.FS{"app": fakeFS{root: t.TempDir()}}}
	p, err := LoadPolicy(fsyses, "app:.", "app.missing")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if p.Roles == nil {
		t.Fatal("missing file should still yield a roles map")
	}
}
