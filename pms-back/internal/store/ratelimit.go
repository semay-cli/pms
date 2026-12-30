package store

import (
	"context"
	"time"
)

// RateHit counts one request for key in the current window and returns the
// count so far (all instances share it).
func (s *Store) RateHit(ctx context.Context, key string, window time.Duration) (int, time.Time, error) {
	start := time.Now().Truncate(window)
	var n int
	err := s.Pool.QueryRow(ctx, `INSERT INTO rate_limits(key, window_start, count) VALUES ($1,$2,1)
		ON CONFLICT (key, window_start) DO UPDATE SET count = rate_limits.count + 1 RETURNING count`, key, start).Scan(&n)
	return n, start.Add(window), err
}

// PurgeRateLimits drops finished windows.
func (s *Store) PurgeRateLimits(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM rate_limits WHERE window_start < now() - interval '10 minutes'`)
	return err
}
