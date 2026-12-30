package broker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"pms/internal/domain"
)

// Memory is an in-process broker with the same semantics as RabbitMQ
// (delays, redelivery, DLQ). Messages are lost on restart.
type Memory struct {
	ch     chan *domain.EngineMessage
	mu     sync.Mutex
	dlq    []DeadLetter
	events []map[string]any
	closed bool
	log    *zap.Logger
}

func NewMemory(log *zap.Logger) *Memory {
	if log == nil {
		log = zap.NewNop()
	}
	return &Memory{ch: make(chan *domain.EngineMessage, 10000), log: log.Named("broker")}
}

func (m *Memory) Publish(_ context.Context, msg *domain.EngineMessage, delay time.Duration) error {
	cp := *msg
	if delay > 0 {
		time.AfterFunc(delay, func() { m.enqueue(&cp) })
		return nil
	}
	m.enqueue(&cp)
	return nil
}

func (m *Memory) enqueue(msg *domain.EngineMessage) {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if !closed {
		m.ch <- msg
	}
}

func (m *Memory) PublishEvent(_ context.Context, key string, payload any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, map[string]any{"key": key, "payload": payload})
	if len(m.events) > 1000 {
		m.events = m.events[len(m.events)-1000:]
	}
	return nil
}

func (m *Memory) Consume(ctx context.Context, handler Handler, concurrency int) error {
	if concurrency <= 0 {
		concurrency = 1
	}
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case msg := <-m.ch:
					m.handle(ctx, handler, msg)
				}
			}
		}()
	}
	wg.Wait()
	return nil
}

func (m *Memory) handle(ctx context.Context, handler Handler, msg *domain.EngineMessage) {
	ctx = context.WithoutCancel(ctx) // let an executing stage finish on shutdown (see Rabbit.dispatch)
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("%w: handler panic: %v", ErrPoison, p)
			}
		}()
		return handler(ctx, msg)
	}()
	if err == nil {
		return
	}
	if errors.Is(err, ErrPoison) || msg.Redeliveries >= MaxRedeliveries {
		m.mu.Lock()
		m.dlq = append(m.dlq, DeadLetter{Message: *msg, Reason: err.Error()})
		m.mu.Unlock()
		m.log.Error("message dead-lettered", msgLogFields(msg, err)...)
		return
	}
	msg.Redeliveries++
	m.log.Warn("transient handler error, redelivering", msgLogFields(msg, err)...)
	_ = m.Publish(ctx, msg, time.Duration(msg.Redeliveries)*2*time.Second)
}

func (m *Memory) Stats(context.Context) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]any{"broker": "memory", "work_queue": len(m.ch), "dlq": len(m.dlq)}, nil
}

func (m *Memory) ReplayDLQ(ctx context.Context, max int) (int, error) {
	m.mu.Lock()
	items := m.dlq
	if max > 0 && len(items) > max {
		items = items[:max]
	}
	m.dlq = m.dlq[len(items):]
	m.mu.Unlock()
	for _, d := range items {
		msg := d.Message
		msg.Redeliveries = 0
		_ = m.Publish(ctx, &msg, 0)
	}
	return len(items), nil
}

func (m *Memory) PeekDLQ(_ context.Context, max int) ([]DeadLetter, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if max <= 0 || max > len(m.dlq) {
		max = len(m.dlq)
	}
	out := make([]DeadLetter, max)
	copy(out, m.dlq[:max])
	return out, nil
}

func (m *Memory) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}
