package engine

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"pms/internal/domain"
	"pms/internal/store"
)

const (
	outboxMinAge = 10 * time.Second // leave fresh rows to the fast path (flush)
	outboxLease  = 30 * time.Second
	outboxBatch  = 200
)

// afterOutbox runs inside txOut's transaction after the outbox rows are
// written: durable side effects of lifecycle events (webhook deliveries).
func (e *Engine) afterOutbox(ctx context.Context, tx pgx.Tx, ob *outbox) error {
	if e.Webhooks == nil || len(ob.events) == 0 {
		return nil
	}
	for _, ev := range ob.events {
		if err := e.Webhooks.Enqueue(ctx, tx, ev.key, ev.id, ev.payload); err != nil {
			return err
		}
	}
	return nil
}

// RunOutboxRelay republishes outbox rows that the fast path did not send
// (the process died after commit, or the broker was unreachable). Any number
// of instances may run it: rows are leased with FOR UPDATE SKIP LOCKED.
func (e *Engine) RunOutboxRelay(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for ctx.Err() == nil {
			n, err := e.relayOnce(ctx)
			if err != nil {
				if ctx.Err() == nil {
					e.Log.Warn("outbox relay failed", zap.Error(err))
				}
				break
			}
			if n < outboxBatch {
				break
			}
		}
	}
}

func (e *Engine) relayOnce(ctx context.Context) (int, error) {
	rows, err := e.Store.LeaseOutbox(ctx, outboxMinAge, outboxLease, outboxBatch)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	sent := make([]int64, 0, len(rows))
	for _, r := range rows {
		if err := e.relayRow(ctx, r); err != nil {
			_ = e.Store.OutboxFailed(ctx, r.ID, err.Error())
			e.Log.Warn("outbox relay: publish failed, will retry", zap.Int64("outbox_id", r.ID), zap.String("kind", r.Kind),
				zap.Int("attempts", r.Attempts), zap.Error(err))
			continue
		}
		sent = append(sent, r.ID)
	}
	if len(sent) > 0 {
		e.Log.Info("outbox relay: re-sent messages the fast path missed", zap.Int("count", len(sent)))
		e.Telemetry.Inc("outbox_relayed", "kind", "all")
	}
	return len(rows), e.Store.DeleteOutbox(ctx, sent)
}

func (e *Engine) relayRow(ctx context.Context, r store.OutboxRow) error {
	if r.Kind == "event" {
		var p map[string]any
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			return nil // undecodable: drop it rather than retry forever
		}
		return e.Broker.PublishEvent(ctx, r.RoutingKey, p)
	}
	var m domain.EngineMessage
	if err := json.Unmarshal(r.Payload, &m); err != nil {
		return nil
	}
	return e.Broker.Publish(ctx, &m, max(time.Until(r.AvailableAt), 0))
}
