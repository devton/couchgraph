package project

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestChildren(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, DefaultFile), "projects:\n  - ./movies\n  - notes/api.yaml\n")
	write(t, filepath.Join(dir, "movies", DefaultFile), "couchdb:\n  database: films\n")
	write(t, filepath.Join(dir, "notes", "api.yaml"), "name: memo\n")

	root, err := Load(filepath.Join(dir, DefaultFile))
	if err != nil {
		t.Fatal(err)
	}
	if !root.IsWorkspace() {
		t.Fatal("expected a workspace")
	}
	children, err := root.Children()
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Fatalf("got %d children", len(children))
	}
	if c := children[0]; c.Name != "movies" || c.CouchDB.Database != "films" || c.Dir != filepath.Join(dir, "movies") {
		t.Errorf("movies child = %+v", c)
	}
	if c := children[1]; c.Name != "memo" || c.Dir != filepath.Join(dir, "notes") {
		t.Errorf("notes child = %+v", c)
	}
}

func TestChildrenErrors(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"duplicate name": {
			files: map[string]string{"a/" + DefaultFile: "name: x\n", "b/" + DefaultFile: "name: x\n"},
			want:  `name "x" is used by both`,
		},
		"invalid name": {
			files: map[string]string{"a/" + DefaultFile: "name: a/b\n", "b/" + DefaultFile: ""},
			want:  "must match",
		},
		"nested workspace": {
			files: map[string]string{"a/" + DefaultFile: "projects: [../b]\n", "b/" + DefaultFile: ""},
			want:  "nested workspaces",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, DefaultFile), "projects: [./a, ./b]\n")
			for f, c := range tc.files {
				write(t, filepath.Join(dir, f), c)
			}
			root, err := Load(filepath.Join(dir, DefaultFile))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := root.Children(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSingleProjectIsNotWorkspace(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, DefaultFile), "couchdb:\n  database: one\n")
	p, err := Load(filepath.Join(dir, DefaultFile))
	if err != nil {
		t.Fatal(err)
	}
	if p.IsWorkspace() {
		t.Fatal("single project reported as workspace")
	}
}
