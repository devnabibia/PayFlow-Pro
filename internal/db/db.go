// Package db contains connection, migration and transaction helpers.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Open connects to Postgres, waiting up to DB_WAIT_SECONDS (default 10) for it to accept connections. If the
// server is up but the target database doesn't exist yet, it creates it (this is what
// lets a bare `go run .` work against a fresh local Postgres).
func Open(ctx context.Context, rawURL string) (*sql.DB, error) {
	// DB_SCHEMA isolates this application when sharing a PostgreSQL database.
	// Keep public in the search path for built-in extensions and shared objects.
	if schema := strings.TrimSpace(os.Getenv("DB_SCHEMA")); schema != "" && schema != "public" {
		if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}// Package db contains connection, migration and transaction helpers.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Open connects to Postgres, waiting up to DB_WAIT_SECONDS (default 10) for it to accept connections. If the
// server is up but the target database doesn't exist yet, it creates it (this is what
// lets a bare `go run .` work against a fresh local Postgres).
).MatchString(schema) {
			return nil, fmt.Errorf("invalid DB_SCHEMA %q", schema)
		}
		u, parseErr := url.Parse(rawURL)
		if parseErr != nil {
			return nil, fmt.Errorf("parse DATABASE_URL: %w", parseErr)
		}
		q := u.Query()
		options := strings.TrimSpace(q.Get("options"))
		searchPath := "-csearch_path=" + schema + ",public"
		if options != "" {
			searchPath = options + " " + searchPath
		}
		q.Set("options", searchPath)
		u.RawQuery = q.Encode()
		rawURL = u.String()
	}
	d, err := sql.Open("postgres", rawURL)
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(30)
	d.SetMaxIdleConns(10)
	d.SetConnMaxLifetime(30 * time.Minute)
	wait := 10 * time.Second
	if n, err := strconv.Atoi(os.Getenv("DB_WAIT_SECONDS")); err == nil && n > 0 {
		wait = time.Duration(n) * time.Second
	}
	deadline := time.Now().Add(wait)
	created := false
	for attempt := 1; ; attempt++ {
		err = d.PingContext(ctx)
		if err == nil {
			return d, nil
		}
		if IsCode(err, "3D000") && !created { // database does not exist
			created = true
			if cerr := createDatabase(ctx, rawURL); cerr != nil {
				return nil, fmt.Errorf("database does not exist and could not be created: %w", cerr)
			}
			slog.Info("created missing database")
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("cannot connect to PostgreSQL: %w", err)
		}
		if attempt == 3 {
			slog.Warn("waiting for PostgreSQL...", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

var dbNameRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,63}$`)

// createDatabase connects to the server's maintenance database and creates the
// database named in rawURL.
func createDatabase(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	name := strings.TrimPrefix(u.Path, "/")
	if !dbNameRe.MatchString(name) {
		return fmt.Errorf("refusing to create database with unusual name %q", name)
	}
	u.Path = "/postgres"
	admin, err := sql.Open("postgres", u.String())
	if err != nil {
		return err
	}
	defer admin.Close()
	_, err = admin.ExecContext(ctx, `CREATE DATABASE "`+name+`"`)
	if db := new(pq.Error); errors.As(err, &db) && db.Code == "42P04" { // someone else just created it
		return nil
	}
	return err
}

// Migrate applies embedded SQL migrations in order, guarded by an advisory lock
// so several instances can start at once.
func Migrate(ctx context.Context, d *sql.DB) error {
	conn, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(727274)`); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(727274)`)

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var exists bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)`, name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		sqlBytes, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES ($1)`, name); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// InTx runs fn in a transaction, retrying on deadlock / serialization failure.
// fn must only touch the database through tx so retries are safe.
func InTx(ctx context.Context, d *sql.DB, fn func(tx *sql.Tx) error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = inTxOnce(ctx, d, fn)
		if err == nil || !(IsCode(err, "40001") || IsCode(err, "40P01")) {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
	}
	return err
}

func inTxOnce(ctx context.Context, d *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// IsCode reports whether err is a Postgres error with the given SQLSTATE.
func IsCode(err error, code string) bool {
	var pe *pq.Error
	return errors.As(err, &pe) && string(pe.Code) == code
}

// IsUniqueViolation reports a unique_violation (23505).
func IsUniqueViolation(err error) bool { return IsCode(err, "23505") }
