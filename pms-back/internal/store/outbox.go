package store

import (
	"context"
	"encoding/json"
	"time"
)

// OutboxRow is one pending broker message or lifecycle event.
type OutboxRow struct {
	ID          int64
	Kind        string // message | event
	RoutingKey  string
	Payload     json.RawMessage
	AvailableAt time.Time
	CreatedAt   time.Time
	Attempts    int
}

// InsertOutbox stores a message/event inside the caller's transaction.
func (s *Store) InsertOutbox(ctx context.Context, q Querier, kind, routingKey string, payload any, availableAt time.Time) (int64, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO outbox(kind, routing_key, payload, available_at) VALUES ($1,$2,$3,$4) RETURNING id`,
		kind, routingKey, b, availableAt).Scan(&id)
	return id, err
}

// DeleteOutbox removes published rows.
func (s *Store) DeleteOutbox(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `DELETE FROM outbox WHERE id = ANY($1)`, ids)
	return err
}

// LeaseOutbox claims up to limit rows older than minAge that nobody holds,
// for lease. Rows are published outside any transaction and deleted after;
// a relay that dies leaves them to be leased again when the lease ends.
func (s *Store) LeaseOutbox(ctx context.Context, minAge, lease time.Duration, limit int) ([]OutboxRow, error) {
	rows, err := s.Pool.Query(ctx, `
		UPDATE outbox o SET leased_until = now() + make_interval(secs => $2), attempts = o.attempts + 1
		FROM (SELECT id FROM outbox
		      WHERE created_at < now() - make_interval(secs => $1) AND (leased_until IS NULL OR leased_until < now())
		      ORDER BY id LIMIT $3 FOR UPDATE SKIP LOCKED) c
		WHERE o.id = c.id
		RETURNING o.id, o.kind, o.routing_key, o.payload, o.available_at, o.created_at, o.attempts`,
		minAge.Seconds(), lease.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		if err := rows.Scan(&r.ID, &r.Kind, &r.RoutingKey, &r.Payload, &r.AvailableAt, &r.CreatedAt, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OutboxFailed records a failed publish; the row is retried after its lease.
func (s *Store) OutboxFailed(ctx context.Context, id int64, msg string) error {
	if len(msg) > 500 {
		msg = msg[:500]
	}
	_, err := s.Pool.Exec(ctx, `UPDATE outbox SET last_error=$2 WHERE id=$1`, id, msg)
	return err
}

// OutboxStats reports the backlog (for health and monitoring).
func (s *Store) OutboxStats(ctx context.Context) (pending int64, oldest *time.Time, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT count(*), min(created_at) FROM outbox`).Scan(&pending, &oldest)
	return
}
