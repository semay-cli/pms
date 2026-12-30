package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"go.uber.org/zap"

	"pms/internal/domain"
)

// Topology (prefix defaults to "pms"):
//
//	exchange  pms.engine  (topic)   <- engine messages, routing key engine.<type>
//	queue     pms.work              bound "engine.#", DLX -> pms.dlx
//	exchange  pms.dlx     (fanout)  -> queue pms.dlq
//	queue     pms.delay.<ms>        TTL=<ms>, DLX -> pms.engine (key engine.delayed)
//	exchange  pms.events  (topic)   order.<status>, stage.<status> for integrators
type Rabbit struct {
	url    string
	prefix string
	log    *zap.Logger

	mu       sync.Mutex
	conn     *amqp.Connection
	pubCh    *amqp.Channel
	confirms chan amqp.Confirmation
	closed   bool
}

func (r *Rabbit) name(s string) string { return r.prefix + "." + s }

// NewRabbit connects (retrying for up to ~60s) and declares the topology.
func NewRabbit(ctx context.Context, url, prefix string, log *zap.Logger) (*Rabbit, error) {
	if log == nil {
		log = zap.NewNop()
	}
	r := &Rabbit{url: url, prefix: prefix, log: log.Named("broker")}
	var err error
	for i := range 30 {
		if err = r.connect(); err == nil {
			return r, nil
		}
		r.log.Warn("rabbitmq not ready, retrying", zap.Int("try", i+1), zap.Error(err))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("connect rabbitmq: %w", err)
}

func (r *Rabbit) connect() error {
	conn, err := amqp.Dial(r.url)
	if err != nil {
		return err
	}
	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		return err
	}
	if err := r.declare(ch); err != nil {
		conn.Close()
		return err
	}
	if err := ch.Confirm(false); err != nil {
		conn.Close()
		return err
	}
	r.conn, r.pubCh = conn, ch
	r.confirms = ch.NotifyPublish(make(chan amqp.Confirmation, 1))
	go r.watch(conn)
	r.log.Info("rabbitmq connected", zap.String("prefix", r.prefix))
	return nil
}

// watch reconnects when the connection drops.
func (r *Rabbit) watch(conn *amqp.Connection) {
	errCh := conn.NotifyClose(make(chan *amqp.Error, 1))
	e := <-errCh
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.log.Error("rabbitmq connection lost, reconnecting", zap.Any("reason", e))
	for !r.closed {
		if err := r.connect(); err == nil {
			return
		}
		r.mu.Unlock()
		time.Sleep(3 * time.Second)
		r.mu.Lock()
	}
}

func (r *Rabbit) declare(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare(r.name("engine"), "topic", true, false, false, false, nil); err != nil {
		return err
	}
	if err := ch.ExchangeDeclare(r.name("dlx"), "fanout", true, false, false, false, nil); err != nil {
		return err
	}
	if err := ch.ExchangeDeclare(r.name("events"), "topic", true, false, false, false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare(r.name("dlq"), true, false, false, false, nil); err != nil {
		return err
	}
	if err := ch.QueueBind(r.name("dlq"), "", r.name("dlx"), false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare(r.name("work"), true, false, false, false, amqp.Table{
		"x-dead-letter-exchange": r.name("dlx"),
	}); err != nil {
		return err
	}
	return ch.QueueBind(r.name("work"), "engine.#", r.name("engine"), false, nil)
}

func (r *Rabbit) publishRaw(ctx context.Context, exchange, key string, body []byte, headers amqp.Table) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pubCh == nil || r.pubCh.IsClosed() {
		return errors.New("rabbitmq channel not available")
	}
	err := r.pubCh.PublishWithContext(ctx, exchange, key, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Body:         body,
		Headers:      headers,
		Timestamp:    time.Now(),
	})
	if err != nil {
		return err
	}
	select {
	case c := <-r.confirms:
		if !c.Ack {
			return errors.New("rabbitmq nacked publish")
		}
		return nil
	case <-time.After(10 * time.Second):
		return errors.New("rabbitmq publish confirm timeout")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Rabbit) Publish(ctx context.Context, msg *domain.EngineMessage, delay time.Duration) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	delay = delayBucket(delay)
	if delay <= 0 {
		return r.publishRaw(ctx, r.name("engine"), routingKey(msg), body, nil)
	}
	ms := delay.Milliseconds()
	q := r.name("delay." + strconv.FormatInt(ms, 10))
	r.mu.Lock()
	if r.pubCh == nil {
		r.mu.Unlock()
		return errors.New("rabbitmq channel not available")
	}
	_, err = r.pubCh.QueueDeclare(q, true, false, false, false, amqp.Table{
		"x-message-ttl":             ms,
		"x-dead-letter-exchange":    r.name("engine"),
		"x-dead-letter-routing-key": "engine.delayed",
		"x-expires":                 ms + int64(10*time.Minute/time.Millisecond),
	})
	r.mu.Unlock()
	if err != nil {
		return fmt.Errorf("declare delay queue: %w", err)
	}
	return r.publishRaw(ctx, "", q, body, nil)
}

func (r *Rabbit) PublishEvent(ctx context.Context, key string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return r.publishRaw(ctx, r.name("events"), key, body, nil)
}

func (r *Rabbit) Consume(ctx context.Context, handler Handler, concurrency int) error {
	if concurrency <= 0 {
		concurrency = 1
	}
	for ctx.Err() == nil {
		err := r.consumeOnce(ctx, handler, concurrency)
		if ctx.Err() != nil {
			return nil
		}
		r.log.Warn("consumer stopped, restarting", zap.Error(err))
		time.Sleep(2 * time.Second)
	}
	return nil
}

func (r *Rabbit) consumeOnce(ctx context.Context, handler Handler, concurrency int) error {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil || conn.IsClosed() {
		return errors.New("no connection")
	}
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := ch.Qos(concurrency, 0, false); err != nil {
		return err
	}
	deliveries, err := ch.Consume(r.name("work"), "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return nil
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("delivery channel closed")
			}
			sem <- struct{}{}
			wg.Add(1)
			go func(d amqp.Delivery) {
				defer wg.Done()
				defer func() { <-sem }()
				r.dispatch(ctx, handler, d)
			}(d)
		}
	}
}

func (r *Rabbit) dispatch(ctx context.Context, handler Handler, d amqp.Delivery) {
	// A shutdown (ctx cancelled) stops new deliveries but must not abort a
	// stage that is executing: cancelling it would record a business failure.
	// The process waits for in-flight messages (SHUTDOWN_TIMEOUT); anything
	// still unacked when it exits is requeued by RabbitMQ.
	ctx = context.WithoutCancel(ctx)
	var msg domain.EngineMessage
	if err := json.Unmarshal(d.Body, &msg); err != nil {
		r.log.Error("undecodable message dead-lettered", zap.Error(err), zap.ByteString("body", truncate(d.Body, 512)))
		_ = d.Nack(false, false)
		return
	}
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("%w: handler panic: %v", ErrPoison, p)
			}
		}()
		return handler(ctx, &msg)
	}()
	if err == nil {
		_ = d.Ack(false)
		return
	}
	if errors.Is(err, ErrPoison) || msg.Redeliveries >= MaxRedeliveries {
		r.log.Error("message dead-lettered", msgLogFields(&msg, err)...)
		_ = d.Nack(false, false) // -> DLX -> DLQ
		return
	}
	msg.Redeliveries++
	r.log.Warn("transient handler error, redelivering", append(msgLogFields(&msg, err), zap.Duration("delay_ms", time.Duration(msg.Redeliveries)*2*time.Second))...)
	if perr := r.Publish(ctx, &msg, time.Duration(msg.Redeliveries)*2*time.Second); perr != nil {
		_ = d.Nack(false, true) // could not republish: let RabbitMQ requeue
		return
	}
	_ = d.Ack(false)
}

func (r *Rabbit) Stats(context.Context) (map[string]any, error) {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil || conn.IsClosed() {
		return map[string]any{"broker": "rabbitmq", "connected": false}, nil
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, err
	}
	defer ch.Close()
	out := map[string]any{"broker": "rabbitmq", "connected": true}
	for _, q := range []string{"work", "dlq"} {
		info, err := ch.QueueDeclarePassive(r.name(q), true, false, false, false, queueArgs(r, q))
		if err != nil {
			return out, err
		}
		out[q+"_queue"] = map[string]any{"name": info.Name, "messages": info.Messages, "consumers": info.Consumers}
	}
	return out, nil
}

func queueArgs(r *Rabbit, q string) amqp.Table {
	if q == "work" {
		return amqp.Table{"x-dead-letter-exchange": r.name("dlx")}
	}
	return nil
}

func (r *Rabbit) ReplayDLQ(ctx context.Context, max int) (int, error) {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		return 0, errors.New("no connection")
	}
	ch, err := conn.Channel()
	if err != nil {
		return 0, err
	}
	defer ch.Close()
	n := 0
	for max <= 0 || n < max {
		d, ok, err := ch.Get(r.name("dlq"), false)
		if err != nil {
			return n, err
		}
		if !ok {
			break
		}
		var msg domain.EngineMessage
		if err := json.Unmarshal(d.Body, &msg); err != nil {
			_ = d.Ack(false) // drop garbage
			continue
		}
		msg.Redeliveries = 0
		if err := r.Publish(ctx, &msg, 0); err != nil {
			_ = d.Nack(false, true)
			return n, err
		}
		_ = d.Ack(false)
		n++
	}
	return n, nil
}

func (r *Rabbit) PeekDLQ(_ context.Context, max int) ([]DeadLetter, error) {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		return nil, errors.New("no connection")
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, err
	}
	// closing the channel requeues every un-acked message we fetched
	defer ch.Close()
	if max <= 0 {
		max = 50
	}
	out := []DeadLetter{}
	for len(out) < max {
		d, ok, err := ch.Get(r.name("dlq"), false)
		if err != nil || !ok {
			break
		}
		var msg domain.EngineMessage
		_ = json.Unmarshal(d.Body, &msg)
		reason := ""
		if deaths, ok := d.Headers["x-death"].([]any); ok && len(deaths) > 0 {
			if t, ok := deaths[0].(amqp.Table); ok {
				reason = fmt.Sprint(t["reason"])
			}
		}
		out = append(out, DeadLetter{Message: msg, Reason: reason})
	}
	return out, nil
}

func (r *Rabbit) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.conn != nil {
		return r.conn.Close()
	}
	return nil
}

func truncate(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

func msgLogFields(m *domain.EngineMessage, err error) []zap.Field {
	return []zap.Field{zap.String("msg_id", m.ID), zap.String("msg_type", m.Type), zap.String("order_id", m.OrderID),
		zap.String("stage", m.StageKey), zap.Int("run_seq", m.RunSeq), zap.Int("redeliveries", m.Redeliveries), zap.Error(err)}
}
