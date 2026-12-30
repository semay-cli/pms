// Package db owns the PostgreSQL connection pool and the embedded, ordered
// SQL migrations for the engine schema.
package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

var identRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Connect opens a pool whose search_path is pinned to schema.
// Connect opens a pool. maxConns caps it unless the DSN sets pool_max_conns
// (instances × maxConns must stay below the server's max_connections; behind
// PgBouncer it caps client connections to the proxy).
func Connect(ctx context.Context, dsn, schema string, maxConns int) (*pgxpool.Pool, error) {
	if !identRe.MatchString(schema) {
		return nil, fmt.Errorf("invalid DB_SCHEMA %q", schema)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	if !strings.Contains(dsn, "pool_max_conns") {
		cfg.MaxConns = int32(max(maxConns, 2))
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// WithLock runs fn while holding a session-level Postgres advisory lock named
// name. Instances that start together queue up on it, so startup work such as
// migrations and seeding runs once at a time across the whole deployment.
func WithLock(ctx context.Context, pool *pgxpool.Pool, name string, fn func() error) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("advisory lock %s: %w", name, err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, name); err != nil {
		return fmt.Errorf("advisory lock %s: %w", name, err)
	}
	defer func() {
		// a fresh context: the lock must be released even if ctx was cancelled
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, name); err != nil {
			conn.Conn().Close(uctx) // closing the session drops the lock
		}
	}()
	return fn()
}

// Migrate creates the schema (if needed) and applies pending migrations in
// lexical order, each inside its own transaction. It holds an advisory lock,
// so instances starting at the same time do not race on the same migration.
func Migrate(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	return WithLock(ctx, pool, "pms:migrate:"+schema, func() error { return migrate(ctx, pool, schema) })
}

func migrate(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	if _, err := pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{schema}.Sanitize()); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)`, name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		sqlBytes, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		zap.L().Info("applied migration", zap.String("version", name))
	}
	return nil
}
