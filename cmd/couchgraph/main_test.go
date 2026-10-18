package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadWorkspaceTargets(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"couchgraph.yaml":        "couchdb:\n  url: http://root:5984\nprojects: [./movies, ./notes]\nserver:\n  port: 9000\n",
		"movies/couchgraph.yaml": "couchdb:\n  database: films\nserver:\n  port: 1111\n  readOnly: true\n",
		"notes/couchgraph.yaml":  "auth:\n  enabled: true\n",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, _, targets, err := load(&common{configPath: filepath.Join(dir, "couchgraph.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("got %d targets", len(targets))
	}
	movies, notes := targets[0], targets[1]
	if movies.name != "movies" || movies.cfg.CouchDB.Database != "films" || !movies.cfg.Server.ReadOnly {
		t.Errorf("movies: name=%q db=%q readOnly=%v", movies.name, movies.cfg.CouchDB.Database, movies.cfg.Server.ReadOnly)
	}
	if movies.cfg.Server.Port != 9000 || cfg.Server.Port != 9000 {
		t.Errorf("projects must share the root port, got %d", movies.cfg.Server.Port)
	}
	if notes.cfg.CouchDB.Database != "notes" || notes.cfg.CouchDB.URL != "http://root:5984" || !notes.cfg.Auth.Enabled || notes.cfg.Server.ReadOnly {
		t.Errorf("notes: db=%q url=%q auth=%v readOnly=%v", notes.cfg.CouchDB.Database, notes.cfg.CouchDB.URL, notes.cfg.Auth.Enabled, notes.cfg.Server.ReadOnly)
	}

	_, _, only, err := load(&common{configPath: filepath.Join(dir, "couchgraph.yaml"), only: "notes"})
	if err != nil || len(only) != 1 || only[0].name != "notes" {
		t.Fatalf("-project notes: %v %+v", err, only)
	}
	if _, _, _, err := load(&common{configPath: filepath.Join(dir, "couchgraph.yaml"), only: "nope"}); err == nil {
		t.Fatal("expected error for unknown project")
	}

	_, _, single, err := load(&common{configPath: filepath.Join(dir, "movies", "couchgraph.yaml")})
	if err != nil || len(single) != 1 || single[0].name != "" || single[0].cfg.CouchDB.Database != "films" {
		t.Fatalf("single project: %v %+v", err, single)
	}
}
