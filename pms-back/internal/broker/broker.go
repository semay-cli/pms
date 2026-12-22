// Package broker abstracts the message transport that drives the engine.
// The RabbitMQ implementation provides durable work queues, TTL based delay
// queues (retries/backoff, delay stages, approval timeouts), a dead-letter
// queue and a lifecycle events exchange. The in-memory implementation is used
// for tests and single-process demos (BROKER=memory).
package broker

import (
	"context"
	"errors"
	"time"

	"pms/internal/domain"
)

// ErrPoison marks a message that can never succeed; it goes straight to the DLQ.
var ErrPoison = errors.New("poison message")

// MaxRedeliveries for transient handler failures before dead-lettering.
const MaxRedeliveries = 5

// Handler processes one engine message. Returning nil acks it, an error
// wrapping ErrPoison dead-letters it, any other error re-queues it with a
// delay up to MaxRedeliveries times.
type Handler func(ctx context.Context, msg *domain.EngineMessage) error

type Broker interface {
	// Publish sends an engine message, optionally delayed.
	Publish(ctx context.Context, msg *domain.EngineMessage, delay time.Duration) error
	// PublishEvent emits an order/stage lifecycle event for external systems.
	PublishEvent(ctx context.Context, routingKey string, payload any) error
	// Consume blocks, dispatching messages to handler until ctx is cancelled.
	Consume(ctx context.Context, handler Handler, concurrency int) error
	// Stats returns queue depths for the admin UI.
	Stats(ctx context.Context) (map[string]any, error)
	// ReplayDLQ moves up to max dead-lettered messages back to the work queue.
	ReplayDLQ(ctx context.Context, max int) (int, error)
	// PeekDLQ returns up to max dead-lettered messages without removing them.
	PeekDLQ(ctx context.Context, max int) ([]DeadLetter, error)
	Close() error
}

type DeadLetter struct {
	Message domain.EngineMessage `json:"message"`
	Reason  string               `json:"reason"`
}

func routingKey(msg *domain.EngineMessage) string { return "engine." + msg.Type }

// delayBucket rounds delays to limit the number of delay queues.
func delayBucket(d time.Duration) time.Duration {
	switch {
	case d <= 0:
		return 0
	case d < time.Second:
		return d.Round(100 * time.Millisecond)
	case d < time.Minute:
		return d.Round(time.Second)
	default:
		return d.Round(10 * time.Second)
	}
}
