// Package webhook delivers lifecycle events to subscribed HTTP endpoints.
//
// Deliveries are written in the same transaction as the event (Enqueue, via
// the engine's outbox), then sent by Dispatcher.Run on any instance. Each
// request is signed:
//
//	X-PMS-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>.<body>")>
//
// Receivers should check the signature, reject old timestamps (replay), and
// dedupe on X-PMS-Event-Id (an event may be delivered more than once).
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"pms/internal/store"
)

const (
	maxAttempts = 10
	baseBackoff = 30 * time.Second
	maxBackoff  = time.Hour
	lease       = 2 * time.Minute
	callTimeout = 15 * time.Second
)

// Dispatcher queues and sends webhook deliveries.
type Dispatcher struct {
	Store  *store.Store
	Client *http.Client // the guarded outbound client
	Log    *zap.Logger
	// OnResult is told about every attempt (metrics).
	OnResult func(event string, ok bool)

	mu       sync.Mutex
	cached   []store.Webhook
	cachedAt time.Time
}

// enabled returns enabled webhooks, cached for 10s per instance.
func (d *Dispatcher) enabled(ctx context.Context) ([]store.Webhook, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.cachedAt) < 10*time.Second {
		return d.cached, nil
	}
	hooks, err := d.Store.ListWebhooks(ctx, true)
	if err != nil {
		return nil, err
	}
	d.cached, d.cachedAt = hooks, time.Now()
	return hooks, nil
}

// Invalidate drops the cache after a webhook was changed through the API.
func (d *Dispatcher) Invalidate() {
	d.mu.Lock()
	d.cachedAt = time.Time{}
	d.mu.Unlock()
}

// Enqueue implements engine.WebhookQueue (runs inside the event's tx).
func (d *Dispatcher) Enqueue(ctx context.Context, tx pgx.Tx, event string, eventID int64, payload any) error {
	hooks, err := d.enabled(ctx)
	if err != nil || len(hooks) == 0 {
		return err
	}
	var body []byte
	for i := range hooks {
		if !hooks[i].Matches(event) {
			continue
		}
		if body == nil {
			if body, err = json.Marshal(payload); err != nil {
				return err
			}
		}
		if err := d.Store.InsertDelivery(ctx, tx, hooks[i].ID, event, eventID, body); err != nil {
			return fmt.Errorf("webhook delivery: %w", err)
		}
	}
	return nil
}

// Run sends due deliveries until ctx ends.
func (d *Dispatcher) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for ctx.Err() == nil {
			batch, err := d.Store.LeaseDeliveries(ctx, lease, 50)
			if err != nil {
				if ctx.Err() == nil {
					d.Log.Warn("webhook: lease failed", zap.Error(err))
				}
				break
			}
			if len(batch) == 0 {
				break
			}
			var wg sync.WaitGroup
			sem := make(chan struct{}, 8)
			for _, del := range batch {
				wg.Add(1)
				sem <- struct{}{}
				go func(del store.Delivery) {
					defer wg.Done()
					defer func() { <-sem }()
					d.deliver(context.WithoutCancel(ctx), del)
				}(del)
			}
			wg.Wait()
		}
	}
}

func (d *Dispatcher) deliver(ctx context.Context, del store.Delivery) {
	hook, err := d.Store.GetWebhook(ctx, del.WebhookID)
	if err != nil {
		_ = d.Store.FinishDelivery(ctx, del.ID, false, 0, "webhook not found: "+err.Error(), nil)
		return
	}
	code, err := d.Send(ctx, hook, del)
	ok := err == nil && code >= 200 && code < 300
	if d.OnResult != nil {
		d.OnResult(del.Event, ok)
	}
	if ok {
		_ = d.Store.FinishDelivery(ctx, del.ID, true, code, "", nil)
		return
	}
	msg := fmt.Sprintf("HTTP %d", code)
	if err != nil {
		msg = err.Error()
	}
	if !hook.Enabled || del.Attempts >= maxAttempts {
		d.Log.Warn("webhook delivery failed for good", zap.String("webhook", hook.Name), zap.String("event", del.Event),
			zap.Int64("delivery_id", del.ID), zap.Int("attempts", del.Attempts), zap.String("error", msg))
		_ = d.Store.FinishDelivery(ctx, del.ID, false, code, msg, nil)
		return
	}
	next := time.Now().Add(Backoff(del.Attempts))
	_ = d.Store.FinishDelivery(ctx, del.ID, false, code, msg, &next)
}

// Backoff is the wait after the n-th failed attempt (30s, 1m, 2m … 1h).
func Backoff(n int) time.Duration {
	d := time.Duration(float64(baseBackoff) * math.Pow(2, float64(max(n-1, 0))))
	return min(d, maxBackoff)
}

// Send POSTs one delivery and returns the HTTP status.
func (d *Dispatcher) Send(ctx context.Context, hook *store.Webhook, del store.Delivery) (int, error) {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	body, _ := json.Marshal(map[string]any{
		"id": del.EventID, "event": del.Event, "delivery_id": del.ID, "created_at": del.CreatedAt.UTC().Format(time.RFC3339Nano),
		"data": json.RawMessage(del.Payload),
	})
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, hook.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "pms-webhooks/1")
	req.Header.Set("X-PMS-Event", del.Event)
	req.Header.Set("X-PMS-Event-Id", strconv.FormatInt(del.EventID, 10))
	req.Header.Set("X-PMS-Delivery", strconv.FormatInt(del.ID, 10))
	if hook.Secret != "" {
		req.Header.Set("X-PMS-Signature", "t="+ts+",v1="+Sign(hook.Secret, ts, body))
	}
	client := d.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

// Sign computes the v1 signature: hex HMAC-SHA256(secret, "<ts>.<body>").
func Sign(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Verify checks a signature header (for receivers and tests).
func Verify(secret, header string, body []byte, maxAge time.Duration) bool {
	var ts, sig string
	for _, part := range bytes.Split([]byte(header), []byte(",")) {
		k, v, _ := bytes.Cut(bytes.TrimSpace(part), []byte("="))
		switch string(k) {
		case "t":
			ts = string(v)
		case "v1":
			sig = string(v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || (maxAge > 0 && time.Since(time.Unix(sec, 0)) > maxAge) {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(Sign(secret, ts, body)))
}
