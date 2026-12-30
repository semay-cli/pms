package store

import (
	"context"
	"time"
)

// TryLocked runs fn only if no other instance holds the advisory lock name
// (session-level, on a dedicated connection). Returns false when skipped.
func (s *Store) TryLocked(ctx context.Context, name string, fn func() error) (bool, error) {
	conn, err := s.lockPool().Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, name).Scan(&got); err != nil || !got {
		return false, err
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, name); err != nil {
			conn.Conn().Close(uctx)
		}
	}()
	return true, fn()
}

// StalledOrder is an active order that has not changed for a long time.
type StalledOrder struct{ ID, Reference, Status, StageKey string }

// NewlyStalledOrders lists PENDING/RUNNING orders unchanged for longer than
// after, not yet flagged since their last change, and with no message still
// waiting in the outbox.
func (s *Store) NewlyStalledOrders(ctx context.Context, after time.Duration, limit int) ([]StalledOrder, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT o.id, o.reference, o.status, o.current_stage_key FROM orders o
		WHERE o.status IN ('PENDING','RUNNING') AND o.updated_at < now() - make_interval(secs => $1)
		  AND NOT EXISTS (SELECT 1 FROM order_events e WHERE e.order_id=o.id AND e.type='order.stalled' AND e.created_at >= o.updated_at)
		  AND NOT EXISTS (SELECT 1 FROM outbox b WHERE b.kind='message' AND b.payload->>'order_id' = o.id::text)
		ORDER BY o.updated_at LIMIT $2`, after.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StalledOrder
	for rows.Next() {
		var o StalledOrder
		if err := rows.Scan(&o.ID, &o.Reference, &o.Status, &o.StageKey); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// CountStalled counts PENDING/RUNNING orders unchanged for longer than after.
func (s *Store) CountStalled(ctx context.Context, after time.Duration) (int64, error) {
	var n int64
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM orders WHERE status IN ('PENDING','RUNNING')
		AND updated_at < now() - make_interval(secs => $1)`, after.Seconds()).Scan(&n)
	return n, err
}

// PurgeFinishedOrders deletes finished orders completed before now-age, in
// batches (executions, events and approvals go with them by cascade).
func (s *Store) PurgeFinishedOrders(ctx context.Context, age time.Duration, batch int) (int64, error) {
	var total int64
	for ctx.Err() == nil {
		tag, err := s.Pool.Exec(ctx, `DELETE FROM orders WHERE id IN (
			SELECT id FROM orders WHERE completed_at IS NOT NULL AND completed_at < now() - make_interval(secs => $1)
			  AND status IN ('COMPLETED','FAILED','CANCELLED') LIMIT $2)`, age.Seconds(), batch)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < int64(batch) {
			break
		}
	}
	return total, nil
}
