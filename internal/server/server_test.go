package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
	"go.uber.org/zap"

	"github.com/devton/couchgraph/internal/config"
	"github.com/devton/couchgraph/internal/engine"
)

func schemaReturning(t *testing.T, value string) *engine.Engine {
	t.Helper()
	e, err := engine.Load(&ast.Source{Name: "s.graphqls", Input: "type Query { db: String! }"})
	if err != nil {
		t.Fatal(err)
	}
	e.Resolve("Query.db", func(context.Context, engine.Params) (any, error) { return value, nil })
	return e
}

func query(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"query":"{ db }"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Body)
	return rec.Code, string(body)
}

func TestMuxRoutesPerProject(t *testing.T) {
	cfg := &config.Config{Server: config.ServerConfig{PlaygroundEnabled: true}}
	log := zap.NewNop()
	h := Mux(cfg, log, []Route{
		{Name: "movies", Handler: NewDynamicHandler(cfg, log, schemaReturning(t, "movies_db"))},
		{Name: "notes", Handler: NewDynamicHandler(cfg, log, schemaReturning(t, "notes_db"))},
	})

	for path, want := range map[string]string{"/movies/query": "movies_db", "/notes/query": "notes_db"} {
		code, body := query(t, h, path)
		if code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s, want %q", path, code, body, want)
		}
	}
	if code, _ := query(t, h, "/query"); code != http.StatusNotFound {
		t.Errorf("/query in workspace mode: got %d, want 404", code)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/notes/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/notes/query") {
		t.Errorf("/notes/ playground: %d, does not point at /notes/query", rec.Code)
	}
}

func TestDynamicMuxSingleProject(t *testing.T) {
	cfg := &config.Config{}
	log := zap.NewNop()
	h := DynamicMux(cfg, log, NewDynamicHandler(cfg, log, schemaReturning(t, "only_db")))
	if code, body := query(t, h, "/query"); code != http.StatusOK || !strings.Contains(body, "only_db") {
		t.Errorf("/query: %d %s", code, body)
	}
}
