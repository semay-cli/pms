package store

import (
	"context"
	"time"
)

// Failed sign-in attempts live in the database so that every API instance
// behind a load balancer enforces the same limits.

// LoginBlockedFor returns how long the longest active lock on keys lasts, or 0.
func (s *Store) LoginBlockedFor(ctx context.Context, keys ...string) (time.Duration, error) {
	var until *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT max(locked_until) FROM login_attempts WHERE key = ANY($1) AND locked_until > now()`, keys).Scan(&until)
	if err != nil || until == nil {
		return 0, err
	}
	return time.Until(*until), nil
}

// LoginFailed counts a failure for key. A window that has expired starts
// over; reaching limit inside the window locks the key for lock.
func (s *Store) LoginFailed(ctx context.Context, key string, limit int, window, lock time.Duration) error {
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO login_attempts AS a (key, failures, first_at, locked_until)
		VALUES ($1, 1, now(), CASE WHEN $2 <= 1 THEN now() + make_interval(secs => $4) END)
		ON CONFLICT (key) DO UPDATE SET
			failures = CASE WHEN a.first_at < now() - make_interval(secs => $3) THEN 1 ELSE a.failures + 1 END,
			first_at = CASE WHEN a.first_at < now() - make_interval(secs => $3) THEN now() ELSE a.first_at END,
			locked_until = CASE
				WHEN (CASE WHEN a.first_at < now() - make_interval(secs => $3) THEN 1 ELSE a.failures + 1 END) >= $2 THEN now() + make_interval(secs => $4)
				ELSE a.locked_until END`,
		key, limit, window.Seconds(), lock.Seconds())
	return err
}

// LoginReset forgets the failures of key (after a successful sign-in).
func (s *Store) LoginReset(ctx context.Context, key string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM login_attempts WHERE key=$1`, key)
	return err
}

// PurgeLoginAttempts deletes rows whose window and lock are both over.
func (s *Store) PurgeLoginAttempts(ctx context.Context, window time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM login_attempts WHERE first_at < now() - make_interval(secs => $1)
		AND (locked_until IS NULL OR locked_until < now())`, window.Seconds())
	return tag.RowsAffected(), err
}
