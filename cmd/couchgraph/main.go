// Command couchgraph is the standalone CouchGraph CLI: it serves a GraphQL API
// over CouchDB from a couchgraph.yaml project (SDL + directives + design docs),
// without writing Go code. See docs/rfc-001-dynamic-schema-engine.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/vektah/gqlparser/v2/ast"
	"go.uber.org/zap"

	"github.com/devton/couchgraph/internal/config"
	"github.com/devton/couchgraph/internal/couch"
	"github.com/devton/couchgraph/internal/engine"
	"github.com/devton/couchgraph/internal/project"
	"github.com/devton/couchgraph/internal/server"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

const usage = `couchgraph - GraphQL over CouchDB, config-driven

Usage:
  couchgraph <command> [flags]

Commands:
  init [dir]   Scaffold a new project (couchgraph.yaml, schema/, couchdb/design/)
  serve        Start the GraphQL server for a project
  validate     Check schema, directives and referenced views without connecting
  sync         Push design documents and Mango indexes to CouchDB
  version      Print the version

Flags (serve, validate, sync):
  -c, -config   Path to the project file (default "couchgraph.yaml")
  -p, -project  Only this project of a workspace
  -port         Override the server port (serve only)
  -w, -watch    Watch files and reload schema dynamically (serve only)

Workspaces:
  A couchgraph.yaml with a "projects" list serves several projects, each with
  its own database, schema, design docs and indexes, at /<name>/query:

    projects:
      - ./movies        # directory holding a couchgraph.yaml (or a file path)
      - ./notes

  Root couchdb/server/auth settings are defaults for every project; a project's
  database defaults to its name (the directory name, or "name:" in its file).

Environment variables (COUCHDB_URL, COUCHDB_USER, COUCHDB_PASSWORD, PORT, ...)
and a .env file in the working directory are honoured; values set in
couchgraph.yaml take precedence and may reference them as ${VAR:-default}.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]

	var err error
	switch cmd {
	case "init":
		err = runInit(args)
	case "serve":
		err = runServe(args)
	case "validate":
		err = runValidate(args)
	case "sync":
		err = runSync(args)
	case "version", "-v", "--version":
		fmt.Println("couchgraph", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type common struct {
	configPath string
	only       string
	port       int
	watch      bool
}

func parseFlags(name string, args []string) (*common, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	c := &common{}
	fs.StringVar(&c.configPath, "c", project.DefaultFile, "project file")
	fs.StringVar(&c.configPath, "config", project.DefaultFile, "project file")
	fs.StringVar(&c.only, "p", "", "only this project of a workspace")
	fs.StringVar(&c.only, "project", "", "only this project of a workspace")
	if name == "serve" {
		fs.IntVar(&c.port, "port", 0, "server port")
		fs.BoolVar(&c.watch, "w", false, "watch files and reload schema dynamically")
		fs.BoolVar(&c.watch, "watch", false, "watch files and reload schema dynamically")
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return c, nil
}

// target is one GraphQL API served by the CLI: a project with its effective
// configuration. name is empty in single-project mode (mounted at /query).
type target struct {
	name string
	cfg  *config.Config
	p    *project.Project
}

// label prefixes CLI output lines with the project name in workspace mode.
func (t target) label() string {
	if t.name == "" {
		return ""
	}
	return "[" + t.name + "] "
}

// load reads the env config and overlays the project file. A workspace file
// (one listing "projects") expands into one target per project; each inherits
// the root settings and defaults its database to the project name.
func load(c *common) (*config.Config, *project.Project, []target, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, nil, err
	}
	root, err := project.Load(c.configPath)
	if err != nil {
		return nil, nil, nil, err
	}
	root.Apply(cfg)
	if c.port > 0 {
		cfg.Server.Port = c.port
	}
	if !root.IsWorkspace() {
		if c.only != "" {
			return nil, nil, nil, fmt.Errorf("-project %q: %s is not a workspace (it has no \"projects\" list)", c.only, c.configPath)
		}
		return cfg, root, []target{{cfg: cfg, p: root}}, nil
	}

	children, err := root.Children()
	if err != nil {
		return nil, nil, nil, err
	}
	var targets []target
	for _, child := range children {
		if c.only != "" && child.Name != c.only {
			continue
		}
		childCfg := *cfg
		childCfg.CouchDB.Database = child.Name
		child.Apply(&childCfg)
		// One HTTP server for the whole workspace.
		childCfg.Server.Port = cfg.Server.Port
		childCfg.Server.PlaygroundEnabled = cfg.Server.PlaygroundEnabled
		targets = append(targets, target{name: child.Name, cfg: &childCfg, p: child})
	}
	if c.only != "" && len(targets) == 0 {
		return nil, nil, nil, fmt.Errorf("-project %q: no such project in %s", c.only, c.configPath)
	}
	return cfg, root, targets, nil
}

func build(p *project.Project, store couch.Store) (*engine.Engine, error) {
	sources, err := p.SchemaSources()
	if err != nil {
		return nil, err
	}
	return engine.Build(engine.Options{
		Store:   store,
		Core:    p.CoreEnabled(),
		Sources: sources,
		Dir:     p.Dir,
	})
}

// connector shares one CouchDB connection per server (URL + credentials)
// across the projects of a workspace and hands out per-database repositories.
type connector struct {
	log     *zap.Logger
	clients map[string]*couch.Client
	used    map[string]string // server + database → project using it
}

func newConnector(log *zap.Logger) *connector {
	return &connector{log: log, clients: map[string]*couch.Client{}, used: map[string]string{}}
}

func (k *connector) repo(ctx context.Context, t target) (*couch.Repository, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cc := t.cfg.CouchDB
	key := cc.URL + "\x00" + cc.User + "\x00" + cc.Password
	client, ok := k.clients[key]
	if !ok {
		k.log.Info("connecting to CouchDB", zap.String("url", cc.URL), zap.String("user", cc.User))
		conn := cc
		conn.Database = "" // databases are opened per project below
		var err error
		if client, err = couch.New(ctx, &conn); err != nil {
			return nil, fmt.Errorf("connect to CouchDB at %s: %w", cc.URL, err)
		}
		k.clients[key] = client
	}
	if prev, dup := k.used[key+"\x00"+cc.Database]; dup {
		k.log.Warn("projects share the same database", zap.String("database", cc.Database), zap.String("project", t.name), zap.String("also_used_by", prev))
	}
	k.used[key+"\x00"+cc.Database] = t.name
	repo, err := client.Repository(ctx, cc.Database)
	if err != nil {
		return nil, err
	}
	k.log.Info("using CouchDB database", zap.String("project", t.name), zap.String("url", cc.URL), zap.String("database", cc.Database))
	return repo, nil
}

// mounted is a target being served.
type mounted struct {
	target
	repo *couch.Repository
	dh   *server.DynamicHandler
}

// ── serve ──────────────────────────────────────────────────────────────────

func runServe(args []string) error {
	c, err := parseFlags("serve", args)
	if err != nil {
		return err
	}
	cfg, root, targets, err := load(c)
	if err != nil {
		return err
	}
	log, err := server.NewLogger(cfg)
	if err != nil {
		return err
	}
	defer log.Sync() //nolint:errcheck

	conn := newConnector(log)
	served := make([]*mounted, 0, len(targets))
	routes := make([]server.Route, 0, len(targets))
	for _, t := range targets {
		repo, err := conn.repo(context.Background(), t)
		if err != nil {
			return err
		}
		if t.p.SyncOnStart() {
			if err := syncProject(context.Background(), t.p, repo, func(file, id string, changed bool) {
				log.Info("design doc", zap.String("project", t.name), zap.String("id", id), zap.String("file", file), zap.Bool("updated", changed))
			}, func(name string, changed bool) {
				log.Info("mango index", zap.String("project", t.name), zap.String("name", name), zap.Bool("created", changed))
			}); err != nil {
				return fmt.Errorf("%s%w", t.label(), err)
			}
		}

		eng, err := build(t.p, repo)
		if err != nil {
			return fmt.Errorf("%s%w", t.label(), err)
		}
		log.Info("schema loaded", zap.String("project", t.name), zap.String("dir", t.p.Dir), zap.Bool("core_api", t.p.CoreEnabled()))

		m := &mounted{target: t, repo: repo, dh: server.NewDynamicHandler(t.cfg, log, eng)}
		served = append(served, m)
		routes = append(routes, server.Route{Name: t.name, Handler: m.dh})
	}

	if c.watch {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go watchProject(ctx, c, root, served, log)
	}

	return server.Run(cfg, log, server.Mux(cfg, log, routes))
}

func watchProject(ctx context.Context, c *common, root *project.Project, served []*mounted, log *zap.Logger) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Error("failed to initialize file watcher", zap.Error(err))
		return
	}
	defer watcher.Close()

	roots := []string{root.Dir}
	for _, m := range served {
		roots = append(roots, m.p.Dir)
	}
	dirs := map[string]bool{}
	for _, r := range roots {
		_ = filepath.WalkDir(r, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				base := filepath.Base(path)
				if path != r && (strings.HasPrefix(base, ".") || base == "node_modules" || base == "scratch") {
					return filepath.SkipDir
				}
				dirs[path] = true
			}
			return nil
		})
	}

	for dir := range dirs {
		if err := watcher.Add(dir); err != nil {
			log.Warn("watch: could not watch directory", zap.String("dir", dir), zap.Error(err))
		}
	}

	log.Info("file watcher started (hot reload enabled)", zap.Int("watched_dirs", len(dirs)))

	var (
		mu    sync.Mutex
		timer *time.Timer
	)

	reload := func() {
		log.Info("change detected, reloading project...")
		_, _, targets, err := load(c)
		if err != nil {
			log.Error("watch: reload project config failed", zap.Error(err))
			return
		}
		byName := make(map[string]target, len(targets))
		for _, t := range targets {
			byName[t.name] = t
		}
		if len(byName) != len(served) {
			log.Warn("watch: the list of projects changed; restart the server to mount or unmount endpoints")
		}
		for _, m := range served {
			t, ok := byName[m.name]
			if !ok {
				continue
			}
			if t.cfg.CouchDB != m.cfg.CouchDB {
				log.Warn("watch: couchdb settings changed; restart the server to apply them", zap.String("project", m.name))
			}
			if t.p.SyncOnStart() {
				if err := syncProject(context.Background(), t.p, m.repo, func(file, id string, changed bool) {
					if changed {
						log.Info("design doc updated", zap.String("project", m.name), zap.String("id", id), zap.String("file", file))
					}
				}, func(name string, changed bool) {
					if changed {
						log.Info("mango index created", zap.String("project", m.name), zap.String("name", name))
					}
				}); err != nil {
					log.Warn("watch: sync failed", zap.String("project", m.name), zap.Error(err))
				}
			}
			newEng, err := build(t.p, m.repo)
			if err != nil {
				log.Error("watch: schema build failed (keeping previous schema active)", zap.String("project", m.name), zap.Error(err))
				continue
			}
			m.dh.Update(newEng)
			log.Info("schema reloaded successfully", zap.String("project", m.name), zap.String("dir", t.p.Dir))
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			ext := filepath.Ext(event.Name)
			base := filepath.Base(event.Name)
			if ext == ".graphqls" || ext == ".json" || ext == ".yaml" || ext == ".yml" || base == project.DefaultFile {
				mu.Lock()
				if timer != nil {
					timer.Stop()
				}
				timer = time.AfterFunc(150*time.Millisecond, reload)
				mu.Unlock()
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Warn("watch: error", zap.Error(err))
		}
	}
}

// ── validate ───────────────────────────────────────────────────────────────

func runValidate(args []string) error {
	c, err := parseFlags("validate", args)
	if err != nil {
		return err
	}
	_, _, targets, err := load(c)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if err := validateProject(t); err != nil {
			return fmt.Errorf("%s%w", t.label(), err)
		}
	}
	return nil
}

func validateProject(t target) error {
	p := t.p
	eng, err := build(p, nil) // resolvers are compiled, never invoked
	if err != nil {
		return err
	}
	docs, err := p.LoadDesignDocs()
	if err != nil {
		return err
	}

	views := map[string]bool{}
	for _, d := range docs {
		id, _ := d.Doc["_id"].(string)
		if vs, ok := d.Doc["views"].(map[string]any); ok {
			for name := range vs {
				views[strings.TrimPrefix(id, "_design/")+"/"+name] = true
			}
		}
	}

	schema := eng.Schema()
	var warnings []string
	fields, directives := 0, 0
	for _, def := range sortedTypes(schema) {
		for _, fd := range def.Fields {
			fields++
			for _, d := range fd.Directives {
				var view string
				switch d.Name {
				case "view":
					view, _ = d.ArgumentMap(nil)["name"].(string)
				case "hasMany":
					view, _ = d.ArgumentMap(nil)["view"].(string)
				case "field", "get", "find", "belongsTo", "create", "update", "delete":
				default:
					continue
				}
				directives++
				if view != "" && !views[strings.TrimPrefix(view, "_design/")] {
					warnings = append(warnings, fmt.Sprintf("%s.%s: view %q is not defined in local design docs (it must exist in CouchDB)", def.Name, fd.Name, view))
				}
			}
		}
	}

	fmt.Printf("%sok: %d types, %d fields, %d directive bindings, %d design docs, %d indexes\n", t.label(), len(sortedTypes(schema)), fields, directives, len(docs), len(p.Indexes))
	for _, w := range warnings {
		fmt.Printf("%swarning: %s\n", t.label(), w)
	}
	return nil
}

func sortedTypes(s *ast.Schema) []*ast.Definition {
	var out []*ast.Definition
	for name, def := range s.Types {
		if def.Kind == ast.Object && !def.BuiltIn && !strings.HasPrefix(name, "__") {
			out = append(out, def)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ── sync ───────────────────────────────────────────────────────────────────

func runSync(args []string) error {
	c, err := parseFlags("sync", args)
	if err != nil {
		return err
	}
	cfg, _, targets, err := load(c)
	if err != nil {
		return err
	}
	log, err := server.NewLogger(cfg)
	if err != nil {
		return err
	}
	conn := newConnector(log)
	for _, t := range targets {
		repo, err := conn.repo(context.Background(), t)
		if err != nil {
			return err
		}
		if err := syncProject(context.Background(), t.p, repo, func(file, id string, changed bool) {
			state := "unchanged"
			if changed {
				state = "updated"
			}
			fmt.Printf("%s%-10s %s (%s)\n", t.label(), state, id, file)
		}, func(name string, changed bool) {
			state := "unchanged"
			if changed {
				state = "created"
			}
			fmt.Printf("%s%-10s index %s\n", t.label(), state, name)
		}); err != nil {
			return fmt.Errorf("%s%w", t.label(), err)
		}
	}
	return nil
}

func syncProject(ctx context.Context, p *project.Project, store couch.Store, reportDoc func(file, id string, changed bool), reportIdx func(name string, changed bool)) error {
	if err := syncDesignDocs(ctx, p, store, reportDoc); err != nil {
		return err
	}
	return syncIndexes(ctx, p, store, reportIdx)
}

func syncDesignDocs(ctx context.Context, p *project.Project, store couch.Store, report func(file, id string, changed bool)) error {
	docs, err := p.LoadDesignDocs()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, d := range docs {
		changed, err := couch.SyncDesignDoc(ctx, store, d.Doc)
		if err != nil {
			return fmt.Errorf("sync %s: %w", d.File, err)
		}
		id, _ := d.Doc["_id"].(string)
		report(d.File, id, changed)
	}
	return nil
}

func syncIndexes(ctx context.Context, p *project.Project, store couch.Store, report func(name string, changed bool)) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, idx := range p.Indexes {
		changed, err := store.SyncIndex(ctx, idx)
		if err != nil {
			return fmt.Errorf("sync index %s: %w", idx.Name, err)
		}
		report(idx.Name, changed)
	}
	return nil
}

// ── init ───────────────────────────────────────────────────────────────────

func runInit(args []string) error {
	dir := "."
	if len(args) > 0 {
		dir = args[0]
	}
	files := map[string]string{
		project.DefaultFile:         initConfig,
		"schema/notes.graphqls":     initSchema,
		"couchdb/design/notes.json": initDesign,
	}
	for name := range files {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("%s already exists", filepath.Join(dir, name))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(files[name]), 0o644); err != nil {
			return err
		}
		fmt.Println("created", path)
	}
	fmt.Printf("\nNext:\n  cd %s\n  couchgraph validate\n  couchgraph serve\n", dir)
	return nil
}

const initConfig = `couchdb:
  url: ${COUCHDB_URL:-http://localhost:5984}
  user: ${COUCHDB_USER:-admin}
  password: ${COUCHDB_PASSWORD:-password}
  database: notes

schema:
  core: true            # also expose the generic API (document, findDocs, queryView, ...)
  paths:
    - schema/**/*.graphqls

designDocs:
  paths:
    - couchdb/design/*.json
  sync: on-start        # on-start | manual (couchgraph sync)

server:
  port: 8080
  playground: true
  readOnly: false
`

const initSchema = `"""A note document: { "type": "note", "title": "...", "tags": [...], "created_at": "..." }"""
type Note @collection(type: "note") {
  id: ID!
  title: String!
  body: String
  tags: [String!]!
  createdAt: String     # read from created_at automatically
}

extend type Query {
  note(id: ID!): Note @get
  notes(tag: String, limit: Int = 50): [Note!]!
    @find(selector: "{\"tags\": {\"$elemMatch\": {\"$eq\": \"$tag\"}}}")
  notesByTag(tag: String!): [Note!]! @view(name: "notes/by_tag", key: "$tag", includeDocs: true)
}
`

const initDesign = `{
  "views": {
    "by_tag": {
      "map": "function (doc) { if (doc.type === 'note' && Array.isArray(doc.tags)) { doc.tags.forEach(function (t) { emit(t, null); }); } }"
    }
  }
}
`
