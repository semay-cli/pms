// Package store is the PostgreSQL persistence layer (repositories) for
// workflow definitions, runtime orders, executions, approvals, audit events,
// connections and variables. Every function accepting a Querier can run
// inside or outside a transaction.
package store

import (
	"context"
	"crypto/cipher"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

// Querier is implemented by *pgxpool.Pool and pgx.Tx.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type Store struct {
	Pool *pgxpool.Pool
	// Read is an optional replica pool for list/search/stats queries
	// (DATABASE_READ_URL). nil = Pool.
	Read *pgxpool.Pool
	aead cipher.AEAD // SECRETS_KEY; nil = secrets stored in plain text
	// Locks is a direct (non-pooled-proxy) pool for session advisory locks
	// (DATABASE_DIRECT_URL). nil = Pool.
	Locks *pgxpool.Pool
}

func (s *Store) lockPool() *pgxpool.Pool {
	if s.Locks != nil {
		return s.Locks
	}
	return s.Pool
}

// reader returns the pool for read-only listing queries.
func (s *Store) reader() *pgxpool.Pool {
	if s.Read != nil {
		return s.Read
	}
	return s.Pool
}

func New(pool *pgxpool.Pool) *Store { return &Store{Pool: pool} }

// Tx runs fn inside a transaction.
func (s *Store) Tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// jsonb marshals v for a JSONB column (nil -> NULL).
func jsonb(v any) any {
	if v == nil {
		return nil
	}
	if raw, ok := v.(json.RawMessage); ok {
		if len(raw) == 0 {
			return nil
		}
		return []byte(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

func jsonbOr(v any, def string) any {
	if b := jsonb(v); b != nil {
		return b
	}
	return []byte(def)
}
