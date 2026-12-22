package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"pms/internal/domain"
)

// ------------------------------------------------------------------ channels

const channelCols = `id, key, name, description, enabled, allowed_workflows, created_at, updated_at`

func scanChannel(row pgx.Row) (*domain.Channel, error) {
	var c domain.Channel
	if err := row.Scan(&c.ID, &c.Key, &c.Name, &c.Description, &c.Enabled, &c.AllowedWorkflows, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, notFound(err)
	}
	if c.AllowedWorkflows == nil {
		c.AllowedWorkflows = []string{}
	}
	return &c, nil
}

func (s *Store) ListChannels(ctx context.Context) ([]domain.Channel, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+channelCols+` FROM channels ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Channel{}
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// GetChannel loads a channel by key or id.
func (s *Store) GetChannel(ctx context.Context, keyOrID string) (*domain.Channel, error) {
	return scanChannel(s.Pool.QueryRow(ctx, `SELECT `+channelCols+` FROM channels WHERE key=$1 OR id::text=$1`, keyOrID))
}

// UpsertChannel creates or updates a channel by key.
func (s *Store) UpsertChannel(ctx context.Context, c *domain.Channel) (*domain.Channel, error) {
	if c.AllowedWorkflows == nil {
		c.AllowedWorkflows = []string{}
	}
	out, err := scanChannel(s.Pool.QueryRow(ctx, `INSERT INTO channels(key, name, description, enabled, allowed_workflows)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (key) DO UPDATE SET name=EXCLUDED.name, description=EXCLUDED.description, enabled=EXCLUDED.enabled,
			allowed_workflows=EXCLUDED.allowed_workflows, updated_at=now()
		RETURNING `+channelCols, c.Key, c.Name, c.Description, c.Enabled, c.AllowedWorkflows))
	if err != nil {
		return nil, err
	}
	return out, nil
}

// EnsureChannel creates the channel when missing; existing settings are kept.
func (s *Store) EnsureChannel(ctx context.Context, c *domain.Channel) error {
	if c.AllowedWorkflows == nil {
		c.AllowedWorkflows = []string{}
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO channels(key, name, description, enabled, allowed_workflows) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (key) DO NOTHING`, c.Key, c.Name, c.Description, c.Enabled, c.AllowedWorkflows)
	return err
}

// DeleteChannel removes a channel. Orders keep their channel key (history).
func (s *Store) DeleteChannel(ctx context.Context, keyOrID string) error {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM channels WHERE key=$1 OR id::text=$1`, keyOrID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ------------------------------------------------------ idempotency records

// IdempotencyRecord is a stored response for an Idempotency-Key request.
type IdempotencyRecord struct {
	Scope, Key, Method, Path, Fingerprint string
	State                                 string // processing | completed
	StatusCode                            int
	ContentType                           string
	Body                                  []byte
	CreatedAt                             time.Time
	ExpiresAt                             time.Time
}

// ClaimIdempotencyKey inserts a "processing" record. When the key exists it
// returns the existing record and claimed=false. Expired records, and
// processing records older than staleAfter (a crashed request), are taken over.
func (s *Store) ClaimIdempotencyKey(ctx context.Context, r *IdempotencyRecord, ttl, staleAfter time.Duration) (existing *IdempotencyRecord, claimed bool, err error) {
	for range 3 {
		existing, claimed, err = s.claimIdempotencyKey(ctx, r, ttl, staleAfter)
		if err != nil || claimed || existing != nil {
			return existing, claimed, err
		}
	}
	return nil, false, fmt.Errorf("idempotency key %q is contended", r.Key)
}

func (s *Store) claimIdempotencyKey(ctx context.Context, r *IdempotencyRecord, ttl, staleAfter time.Duration) (*IdempotencyRecord, bool, error) {
	tag, err := s.Pool.Exec(ctx, `INSERT INTO idempotency_keys(scope, key, method, path, fingerprint, expires_at)
		VALUES ($1,$2,$3,$4,$5, now()+$6::interval)
		ON CONFLICT (scope, key) DO UPDATE SET method=EXCLUDED.method, path=EXCLUDED.path, fingerprint=EXCLUDED.fingerprint,
			state='processing', status_code=NULL, content_type='', response_body=NULL, created_at=now(), completed_at=NULL,
			expires_at=EXCLUDED.expires_at
		WHERE idempotency_keys.expires_at < now()
		   OR (idempotency_keys.state='processing' AND idempotency_keys.created_at < now()-$7::interval)`,
		r.Scope, r.Key, r.Method, r.Path, r.Fingerprint, fmt.Sprintf("%d seconds", int(ttl.Seconds())),
		fmt.Sprintf("%d seconds", int(staleAfter.Seconds())))
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() == 1 {
		return nil, true, nil
	}
	var e IdempotencyRecord
	var code *int
	err = s.Pool.QueryRow(ctx, `SELECT scope, key, method, path, fingerprint, state, status_code, content_type, response_body, created_at, expires_at
		FROM idempotency_keys WHERE scope=$1 AND key=$2`, r.Scope, r.Key).
		Scan(&e.Scope, &e.Key, &e.Method, &e.Path, &e.Fingerprint, &e.State, &code, &e.ContentType, &e.Body, &e.CreatedAt, &e.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil // released between the two statements: caller retries
	}
	if err != nil {
		return nil, false, err
	}
	if code != nil {
		e.StatusCode = *code
	}
	return &e, false, nil
}

// CompleteIdempotencyKey stores the response of a claimed key.
func (s *Store) CompleteIdempotencyKey(ctx context.Context, scope, key string, status int, contentType string, body []byte) error {
	_, err := s.Pool.Exec(ctx, `UPDATE idempotency_keys SET state='completed', status_code=$3, content_type=$4, response_body=$5,
		completed_at=now() WHERE scope=$1 AND key=$2`, scope, key, status, contentType, body)
	return err
}

// ReleaseIdempotencyKey forgets a claimed key (the request failed with a
// server error and may be retried with the same key).
func (s *Store) ReleaseIdempotencyKey(ctx context.Context, scope, key string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE scope=$1 AND key=$2 AND state='processing'`, scope, key)
	return err
}

// PurgeIdempotencyKeys deletes expired records and returns how many.
func (s *Store) PurgeIdempotencyKeys(ctx context.Context) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE expires_at < now()`)
	return tag.RowsAffected(), err
}
