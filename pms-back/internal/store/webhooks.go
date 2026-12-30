package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Webhook is a subscriber for lifecycle events.
type Webhook struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	Events      []string  `json:"events"`
	Secret      string    `json:"secret,omitempty"` // write-only through the API
	HasSecret   bool      `json:"has_secret"`
	Enabled     bool      `json:"enabled"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Matches reports whether the webhook subscribes to event.
func (w *Webhook) Matches(event string) bool {
	if len(w.Events) == 0 {
		return true
	}
	for _, e := range w.Events {
		e = strings.TrimSpace(e)
		if e == "*" || e == event || (strings.HasSuffix(e, ".*") && strings.HasPrefix(event, strings.TrimSuffix(e, "*"))) {
			return true
		}
	}
	return false
}

const webhookCols = `id, name, url, events, secret, enabled, description, created_at, updated_at`

func (s *Store) scanWebhook(row interface{ Scan(...any) error }) (*Webhook, error) {
	var w Webhook
	if err := row.Scan(&w.ID, &w.Name, &w.URL, &w.Events, &w.Secret, &w.Enabled, &w.Description, &w.CreatedAt, &w.UpdatedAt); err != nil {
		return nil, notFound(err)
	}
	var err error
	if w.Secret, err = s.open(w.Secret); err != nil {
		return nil, fmt.Errorf("webhook %q: %w", w.Name, err)
	}
	w.HasSecret = w.Secret != ""
	return &w, nil
}

// ListWebhooks returns all webhooks, secrets included (callers strip them).
func (s *Store) ListWebhooks(ctx context.Context, enabledOnly bool) ([]Webhook, error) {
	q := `SELECT ` + webhookCols + ` FROM webhooks`
	if enabledOnly {
		q += ` WHERE enabled`
	}
	rows, err := s.Pool.Query(ctx, q+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Webhook{}
	for rows.Next() {
		w, err := s.scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

func (s *Store) GetWebhook(ctx context.Context, id string) (*Webhook, error) {
	return s.scanWebhook(s.Pool.QueryRow(ctx, `SELECT `+webhookCols+` FROM webhooks WHERE id=$1`, id))
}

// SaveWebhook creates or updates; an empty secret on update keeps the old one.
func (s *Store) SaveWebhook(ctx context.Context, w *Webhook) (*Webhook, error) {
	secret, err := s.seal(w.Secret)
	if err != nil {
		return nil, err
	}
	if w.Events == nil {
		w.Events = []string{}
	}
	var id string
	if w.ID == "" {
		err = s.Pool.QueryRow(ctx, `INSERT INTO webhooks(name, url, events, secret, enabled, description) VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
			w.Name, w.URL, w.Events, secret, w.Enabled, w.Description).Scan(&id)
	} else {
		err = s.Pool.QueryRow(ctx, `UPDATE webhooks SET name=$2, url=$3, events=$4, secret=CASE WHEN $5='' THEN secret ELSE $5 END,
			enabled=$6, description=$7, updated_at=now() WHERE id=$1 RETURNING id`, w.ID, w.Name, w.URL, w.Events, secret, w.Enabled, w.Description).Scan(&id)
	}
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: webhook %q already exists", ErrConflict, w.Name)
		}
		return nil, notFound(err)
	}
	return s.GetWebhook(ctx, id)
}

func (s *Store) DeleteWebhook(ctx context.Context, id string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM webhooks WHERE id=$1`, id)
	return err
}

// Delivery is one attempt series of an event to a webhook.
type Delivery struct {
	ID             int64           `json:"id"`
	WebhookID      string          `json:"webhook_id"`
	Event          string          `json:"event"`
	EventID        int64           `json:"event_id"`
	Payload        json.RawMessage `json:"payload"`
	Status         string          `json:"status"`
	Attempts       int             `json:"attempts"`
	NextAttemptAt  time.Time       `json:"next_attempt_at"`
	LastStatusCode *int            `json:"last_status_code,omitempty"`
	LastError      string          `json:"last_error"`
	CreatedAt      time.Time       `json:"created_at"`
	DeliveredAt    *time.Time      `json:"delivered_at,omitempty"`
}

const deliveryCols = `id, webhook_id, event, event_id, payload, status, attempts, next_attempt_at, last_status_code, last_error, created_at, delivered_at`

func scanDelivery(row interface{ Scan(...any) error }) (*Delivery, error) {
	var d Delivery
	err := row.Scan(&d.ID, &d.WebhookID, &d.Event, &d.EventID, &d.Payload, &d.Status, &d.Attempts, &d.NextAttemptAt,
		&d.LastStatusCode, &d.LastError, &d.CreatedAt, &d.DeliveredAt)
	return &d, notFound(err)
}

// InsertDelivery queues an event for a webhook inside the caller's tx.
func (s *Store) InsertDelivery(ctx context.Context, q Querier, webhookID, event string, eventID int64, payload []byte) error {
	_, err := q.Exec(ctx, `INSERT INTO webhook_deliveries(webhook_id, event, event_id, payload) VALUES ($1,$2,$3,$4)
		ON CONFLICT (webhook_id, event_id) DO NOTHING`, webhookID, event, eventID, payload)
	return err
}

// LeaseDeliveries claims due pending deliveries for lease.
func (s *Store) LeaseDeliveries(ctx context.Context, lease time.Duration, limit int) ([]Delivery, error) {
	rows, err := s.Pool.Query(ctx, `
		UPDATE webhook_deliveries d SET next_attempt_at = now() + make_interval(secs => $1), attempts = d.attempts + 1
		FROM (SELECT id FROM webhook_deliveries WHERE status='pending' AND next_attempt_at <= now()
		      ORDER BY next_attempt_at LIMIT $2 FOR UPDATE SKIP LOCKED) c
		WHERE d.id = c.id RETURNING `+prefixCols("d.", deliveryCols), lease.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func prefixCols(p, cols string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = p + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

// FinishDelivery records an attempt. next=nil with ok=false marks it failed for good.
func (s *Store) FinishDelivery(ctx context.Context, id int64, ok bool, code int, errMsg string, next *time.Time) error {
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	var codePtr *int
	if code > 0 {
		codePtr = &code
	}
	switch {
	case ok:
		_, err := s.Pool.Exec(ctx, `UPDATE webhook_deliveries SET status='delivered', delivered_at=now(), last_status_code=$2, last_error='' WHERE id=$1`, id, codePtr)
		return err
	case next != nil:
		_, err := s.Pool.Exec(ctx, `UPDATE webhook_deliveries SET next_attempt_at=$2, last_status_code=$3, last_error=$4 WHERE id=$1`, id, *next, codePtr, errMsg)
		return err
	default:
		_, err := s.Pool.Exec(ctx, `UPDATE webhook_deliveries SET status='failed', last_status_code=$2, last_error=$3 WHERE id=$1`, id, codePtr, errMsg)
		return err
	}
}

func (s *Store) ListDeliveries(ctx context.Context, webhookID, status string, limit int) ([]Delivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+deliveryCols+` FROM webhook_deliveries WHERE webhook_id=$1 AND ($2='' OR status=$2)
		ORDER BY id DESC LIMIT $3`, webhookID, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Delivery{}
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// Redeliver puts a delivery back in the queue now.
func (s *Store) Redeliver(ctx context.Context, id int64) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE webhook_deliveries SET status='pending', next_attempt_at=now(), attempts=0 WHERE id=$1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// PurgeDeliveries deletes finished deliveries older than age.
func (s *Store) PurgeDeliveries(ctx context.Context, age time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM webhook_deliveries WHERE status <> 'pending' AND created_at < now() - make_interval(secs => $1)`, age.Seconds())
	return tag.RowsAffected(), err
}

// WebhookStats: pending and failed counts (metrics).
func (s *Store) WebhookStats(ctx context.Context) (pending, failed int64, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='pending'), count(*) FILTER (WHERE status='failed' AND created_at > now()-interval '24 hours')
		FROM webhook_deliveries`).Scan(&pending, &failed)
	return
}
