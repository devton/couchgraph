// Package couch provides a CouchDB client and repository built on top of Kivik.
package couch

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	kivik "github.com/go-kivik/kivik/v4"
	"github.com/go-kivik/kivik/v4/couchdb"

	"github.com/devton/couchgraph/internal/config"
)

// Client wraps a Kivik client (one CouchDB server connection) and exposes the
// configured database. Repositories for other databases on the same server are
// obtained with Repository.
type Client struct {
	kv  *kivik.Client
	db  *kivik.DB
	cfg *config.CouchDBConfig
}

// New creates and validates a connection to CouchDB using the provided config.
func New(ctx context.Context, cfg *config.CouchDBConfig) (*Client, error) {
	targetURL := cfg.URL
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		targetURL = "http://" + targetURL
	}

	var opts []kivik.Option
	if cfg.User != "" && cfg.Password != "" {
		// Use explicit HTTP Basic Authentication on every request (exact same behavior as curl)
		opts = append(opts, couchdb.BasicAuth(cfg.User, cfg.Password))
	}

	kv, err := kivik.New("couch", targetURL, opts...)
	if err != nil {
		return nil, fmt.Errorf("couch: failed to create kivik client: %w", err)
	}

	// Verify connectivity and authentication by querying the CouchDB root endpoint (GET /).
	version, err := kv.Version(ctx)
	if err != nil {
		return nil, fmt.Errorf("couch: connection failed (%s): %w", cfg.URL, err)
	}
	_ = version // connection verified

	c := &Client{kv: kv, cfg: cfg}

	// Ensure system databases (_users, _replicator, _global_changes) and the
	// target database (when one is configured) exist.
	// A database member that is not a server admin (a managed CouchDB's app user) may not look at them: that is
	// not an error, the server's admin keeps them.
	for _, dbName := range []string{"_users", "_replicator", "_global_changes"} {
		if err := c.ensureDB(ctx, dbName); err != nil && !notAdmin(err) {
			return nil, err
		}
	}
	if cfg.Database != "" {
		if err := c.ensureDB(ctx, cfg.Database); err != nil {
			return nil, err
		}
		c.db = kv.DB(cfg.Database)
	}
	return c, nil
}

func (c *Client) ensureDB(ctx context.Context, name string) error {
	exists, err := c.kv.DBExists(ctx, name)
	if err != nil {
		return fmt.Errorf("couch: cannot check database existence (%s): %w", name, err)
	}
	if !exists {
		if err := c.kv.CreateDB(ctx, name); err != nil && kivik.HTTPStatus(err) != http.StatusPreconditionFailed {
			return fmt.Errorf("couch: cannot create database %q: %w", name, err)
		}
	}
	return nil
}

// Repository returns a repository bound to the named database on this
// connection, creating the database if it does not exist yet.
func (c *Client) Repository(ctx context.Context, name string) (*Repository, error) {
	if name == "" {
		return nil, fmt.Errorf("couch: database name must not be empty")
	}
	if err := c.ensureDB(ctx, name); err != nil {
		return nil, err
	}
	return &Repository{client: c, db: c.kv.DB(name)}, nil
}

// DB returns the Kivik handle of the configured database (nil when the client
// was created without one).
func (c *Client) DB() *kivik.DB { return c.db }

// Kivik returns the raw Kivik client for advanced operations.
func (c *Client) Kivik() *kivik.Client { return c.kv }

// HTTPClient returns a plain *http.Client for raw CouchDB HTTP calls
// (e.g. _bulk_get) that Kivik does not yet expose via its high-level API.
func (c *Client) HTTPClient() *http.Client {
	return &http.Client{}
}

// notAdmin reports whether err is CouchDB refusing a server-admin-only request (401 or 403).
func notAdmin(err error) bool {
	st := kivik.HTTPStatus(err)
	return st == http.StatusUnauthorized || st == http.StatusForbidden
}
