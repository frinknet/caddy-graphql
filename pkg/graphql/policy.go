package graphql

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/caddyserver/caddy/v2"
	"go.yaml.in/yaml/v3"
)

// osFS is a read-only fs.FS backed by the local operating system, used as the
// default filesystem when no Caddy filesystem registry is available.
type osFS struct{}

func (osFS) Open(name string) (fs.File, error)     { return os.Open(name) }
func (osFS) Stat(name string) (fs.FileInfo, error) { return os.Stat(name) }
func (osFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return os.ReadDir(name)
}
func (osFS) ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }

var (
	_ fs.StatFS     = (*osFS)(nil)
	_ fs.ReadDirFS  = (*osFS)(nil)
	_ fs.ReadFileFS = (*osFS)(nil)
)

// splitFSName splits name at the first colon into <fsname>:path. With no colon,
// the whole name is the path and the filesystem is the default.
func splitFSName(name string) (string, string) {
	if i := strings.IndexByte(name, ':'); i >= 0 {
		return name[:i], name[i+1:]
	}
	return "", name
}

// resolveFS resolves a <fsname>:path reference against the filesystem map.
// Unprefixed paths use the default filesystem. Prefixed paths select the
// registered filesystem by name.
func resolveFS(fsysMap caddy.FileSystems, name string) (fs.FS, string, error) {
	fsName, fsPath := splitFSName(name)

	var fsys fs.FS
	if fsName == "" {
		if fsysMap == nil {
			fsys = osFS{}
		} else {
			fsys = fsysMap.Default()
		}
	} else {
		if fsysMap == nil {
			return nil, "", fmt.Errorf("graphql: unknown filesystem %q", fsName)
		}
		var ok bool
		fsys, ok = fsysMap.Get(fsName)
		if !ok {
			return nil, "", fmt.Errorf("graphql: unknown filesystem %q", fsName)
		}
	}
	return fsys, fsPath, nil
}

// Relation is one declared relationship: a name, the remote table, and the
// column pairs that link the two. One pair is the ordinary foreign key; more
// than one is a composite link, joined with AND. When Through is set the link
// crosses a junction table: Via maps this table to the junction, Using maps the
// junction to the remote, and the relation is many-to-many.
type Relation struct {
	Name    string
	Table   string
	Mapping map[string]string
	Many    bool

	Through string            // junction table (schema.table)
	Via     map[string]string // this table's columns -> junction columns
	Using   map[string]string // junction columns -> remote columns
}

// Field is one computed column: SQL run against the row's own table, with
// every column of the row bound by name.
type Field struct {
	Name string
	SQL  string
}

// Role is one role's permissions on one table. A nil *Role means the role has
// no access at all.
type Role struct {
	Select []string
	Insert *InsertPerm
	Update *UpdatePerm
	Delete *DeletePerm
}

// InsertPerm limits which columns an insert may set.
type InsertPerm struct {
	Columns []string
}

// UpdatePerm limits which columns an update may set and which rows it may
// touch.
type UpdatePerm struct {
	Columns []string
	Filter  map[string]any
}

// DeletePerm limits which rows a delete may touch.
type DeletePerm struct {
	Filter map[string]any
}

// Trigger is one event trigger on a table: a name, the operations that fire
// it, the webhook URL, optional headers, and an optional filter. After a
// successful mutation the engine POSTs a JSON payload to URL; a trigger whose
// filter does not match the mutated row stays silent.
type Trigger struct {
	Name    string
	On      TriggerOn
	URL     string
	Headers map[string]string
	Filter  map[string]any
}

// TriggerOn selects which operations fire a trigger. A zero value (all false)
// means every operation, matching Hasura's default.
type TriggerOn struct {
	Insert bool
	Update bool
	Delete bool
}

// Fires reports whether the trigger runs for an operation ("INSERT",
// "UPDATE", "DELETE").
func (t Trigger) Fires(op string) bool {
	switch op {
	case "INSERT":
		return t.On.Insert || !t.On.any()
	case "UPDATE":
		return t.On.Update || !t.On.any()
	case "DELETE":
		return t.On.Delete || !t.On.any()
	}
	return false
}

func (o TriggerOn) any() bool { return o.Insert || o.Update || o.Delete }

// TablePolicy is everything declared for one exposed table beyond its name.
type TablePolicy struct {
	Relations []Relation
	Fields    []Field
	Roles     map[string]*Role
	// Enums maps a column to its allowed string values, exposed as a GraphQL
	// enum. Scalars maps a column to a named custom scalar.
	Enums    map[string][]string
	Scalars  map[string]string
	Triggers []Trigger
}

// policyFile mirrors the YAML shape: relationships and fields are maps keyed
// by name, and every other top-level key is a role.
type policyFile struct {
	Relationships map[string]relationFile `yaml:"relationships"`
	Fields        map[string]fieldFile    `yaml:"fields"`
	Enums         map[string][]string     `yaml:"enums"`
	Scalars       map[string]string       `yaml:"scalars"`
	Triggers      map[string]triggerFile  `yaml:"triggers"`
	Role          map[string]*roleFile    `yaml:"role"`
}

type triggerFile struct {
	On      *triggerOnFile    `yaml:"on"`
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers"`
	Filter  map[string]any    `yaml:"filter"`
}

type triggerOnFile struct {
	Insert *bool `yaml:"insert"`
	Update *bool `yaml:"update"`
	Delete *bool `yaml:"delete"`
}

type relationFile struct {
	Table   string            `yaml:"table"`
	Mapping map[string]string `yaml:"mapping"`
	Many    bool              `yaml:"many"`
}

type fieldFile struct {
	SQL string `yaml:"sql"`
}

type roleFile struct {
	Select []string    `yaml:"select"`
	Insert *insertFile `yaml:"insert"`
	Update *updateFile `yaml:"update"`
	Delete *deleteFile `yaml:"delete"`
}

type insertFile struct {
	Columns []string `yaml:"columns"`
}

type updateFile struct {
	Columns []string       `yaml:"columns"`
	Filter  map[string]any `yaml:"filter"`
}

type deleteFile struct {
	Filter map[string]any `yaml:"filter"`
}

// LoadPolicy reads one table's policy file. A missing file is not an error:
// the table is full access for the roles the Caddyfile names. dir may carry a
// <fsname>: prefix to select a registered filesystem; unprefixed paths use the
// default filesystem.
func LoadPolicy(fsysMap caddy.FileSystems, dir, table string) (*TablePolicy, error) {
	if dir == "" {
		return &TablePolicy{Roles: map[string]*Role{}}, nil
	}
	fsys, fsDir, err := resolveFS(fsysMap, dir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(fsDir, strings.ReplaceAll(table, ".", "_")+".yaml")
	raw, err := fs.ReadFile(fsys, path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &TablePolicy{Roles: map[string]*Role{}}, nil
		}
		return nil, fmt.Errorf("graphql: policy %s: %w", path, err)
	}
	var pf policyFile
	if err := yaml.Unmarshal(raw, &pf); err != nil {
		return nil, fmt.Errorf("graphql: policy %s: %w", path, err)
	}
	out := &TablePolicy{Roles: map[string]*Role{}, Enums: pf.Enums, Scalars: pf.Scalars}
	for name, r := range pf.Relationships {
		if r.Table == "" {
			return nil, fmt.Errorf("graphql: policy %s: relationship %q has no table", path, name)
		}
		if len(r.Mapping) == 0 {
			return nil, fmt.Errorf("graphql: policy %s: relationship %q has no mapping", path, name)
		}
		out.Relations = append(out.Relations, Relation{
			Name:    name,
			Table:   r.Table,
			Mapping: r.Mapping,
			Many:    r.Many,
		})
	}
	for name, f := range pf.Fields {
		if f.SQL == "" {
			return nil, fmt.Errorf("graphql: policy %s: field %q has no sql", path, name)
		}
		out.Fields = append(out.Fields, Field{Name: name, SQL: f.SQL})
	}
	for name, tf := range pf.Triggers {
		if tf.URL == "" {
			return nil, fmt.Errorf("graphql: policy %s: trigger %q has no url", path, name)
		}
		t := Trigger{Name: name, URL: tf.URL, Headers: tf.Headers, Filter: tf.Filter}
		if tf.On != nil {
			t.On = TriggerOn{}
			if tf.On.Insert != nil {
				t.On.Insert = *tf.On.Insert
			}
			if tf.On.Update != nil {
				t.On.Update = *tf.On.Update
			}
			if tf.On.Delete != nil {
				t.On.Delete = *tf.On.Delete
			}
		}
		out.Triggers = append(out.Triggers, t)
	}
	for name, rf := range pf.Role {
		if rf == nil {
			out.Roles[name] = nil
			continue
		}
		r := &Role{Select: rf.Select}
		if rf.Insert != nil {
			r.Insert = &InsertPerm{Columns: rf.Insert.Columns}
		}
		if rf.Update != nil {
			r.Update = &UpdatePerm{Columns: rf.Update.Columns, Filter: rf.Update.Filter}
		}
		if rf.Delete != nil {
			r.Delete = &DeletePerm{Filter: rf.Delete.Filter}
		}
		out.Roles[name] = r
	}
	return out, nil
}

// role returns a role's policy. A table with no policy at all, or a policy
// that names no roles, is full access; a policy that names roles denies any
// role it does not list.
func (p *TablePolicy) role(name string) *Role {
	if p == nil || len(p.Roles) == 0 {
		// No policy at all is full access, writes included.
		return &Role{Insert: &InsertPerm{}, Update: &UpdatePerm{}, Delete: &DeletePerm{}}
	}
	return p.Roles[name]
}

// Allows reports whether a role may select a column. A role with no policy
// allows everything; a policy with an empty list allows nothing.
func (r *Role) Allows(col string) bool {
	if r == nil {
		return false
	}
	if r.Select == nil {
		return true
	}
	for _, c := range r.Select {
		if strings.EqualFold(c, col) {
			return true
		}
	}
	return false
}

// CanInsert reports whether a role may insert.
func (r *Role) CanInsert() bool { return r != nil && r.Insert != nil }

// CanUpdate reports whether a role may update.
func (r *Role) CanUpdate() bool { return r != nil && r.Update != nil }

// CanDelete reports whether a role may delete.
func (r *Role) CanDelete() bool { return r != nil && r.Delete != nil }
