// Package engine orchestrates order execution. It is driven by broker
// messages: every stage execution is one message, results are persisted in a
// transaction, and the next stage message is published only after commit.
//
// Guarantees:
//   - duplicate deliveries are ignored (unique trigger_msg_id per execution)
//   - stale messages are dropped: retry/cancel bump orders.run_seq and every
//     message carries the run_seq it was produced for
//   - in-flight orders always run on the immutable version they started on
package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"pms/internal/broker"
	"pms/internal/domain"
	"pms/internal/executor"
	"pms/internal/logging"
	"pms/internal/mapping"
	"pms/internal/store"
	"pms/internal/telemetry"
)

var (
	ErrInvalid  = errors.New("invalid request")
	ErrState    = errors.New("invalid state")
	ErrNotFound = store.ErrNotFound
	ErrForbid   = errors.New("forbidden")
	// ErrUnprocessable: well-formed but not acceptable (unknown/disabled
	// channel, idempotency key reused with a different request). HTTP 422.
	ErrUnprocessable = errors.New("unprocessable")
)

const defaultMaxSteps = 500

type Engine struct {
	Store  *store.Store
	Broker broker.Broker
	Runner *executor.Runner
	// Log is the base logger; request/message scoped loggers travel in ctx.
	Log *zap.Logger
	// DefaultChannel is used when an initiate request names no channel;
	// ChannelRequired rejects such requests instead.
	DefaultChannel  string
	ChannelRequired bool
	// Telemetry records stage, message and lifecycle metrics (nil = off).
	Telemetry *telemetry.Recorder
	// Webhooks queues signed deliveries for lifecycle events, in the same
	// transaction as the event (nil = no webhooks).
	Webhooks WebhookQueue
	// StallGrace is added to a stage's timeout before a running execution
	// whose message is redelivered is presumed abandoned (default 30s).
	StallGrace time.Duration

	versions sync.Map // published version id -> *domain.WorkflowVersion
}

func New(s *store.Store, b broker.Broker, r *executor.Runner) *Engine {
	return &Engine{Store: s, Broker: b, Runner: r, Log: zap.NewNop(), DefaultChannel: "api"}
}

// logger returns the request/message scoped logger, or the engine logger.
func (e *Engine) logger(ctx context.Context) *zap.Logger { return logging.From(ctx, e.Log) }

func msgFields(m *domain.EngineMessage) []zap.Field {
	f := []zap.Field{zap.String("msg_id", m.ID), zap.String("msg_type", m.Type), zap.String("order_id", m.OrderID),
		zap.String("stage", m.StageKey), zap.Int("run_seq", m.RunSeq), zap.Int("attempt", m.Attempt)}
	if m.Compensation {
		f = append(f, zap.Bool("compensation", true))
	}
	if m.Redeliveries > 0 {
		f = append(f, zap.Int("redeliveries", m.Redeliveries))
	}
	if m.TaskID != "" {
		f = append(f, zap.String("task_id", m.TaskID))
	}
	return f
}

// WebhookQueue stores webhook deliveries for an event inside tx.
type WebhookQueue interface {
	Enqueue(ctx context.Context, tx pgx.Tx, event string, eventID int64, payload any) error
}

// outbox collects broker messages/events. txOut persists them in the same
// transaction as the state change (table outbox); flush publishes them after
// the commit and deletes the rows. Rows flush could not publish are sent by
// the outbox relay (outbox.go), so a committed state change never loses its
// message.
type outbox struct {
	msgs      []outMsg
	events    []outEvent
	ids       []int64 // persisted rows, deleted once published
	committed bool
}
type outMsg struct {
	msg   *domain.EngineMessage
	delay time.Duration
	id    int64
}
type outEvent struct {
	key     string
	payload any
	id      int64
}

func (o *outbox) send(m *domain.EngineMessage, d time.Duration) {
	o.msgs = append(o.msgs, outMsg{msg: m, delay: d})
}
func (o *outbox) event(key string, payload any) {
	o.events = append(o.events, outEvent{key: key, payload: payload})
}

// txOut runs fn in a transaction and, before committing, writes ob's
// messages and events to the outbox table (invariant 2: state before messages).
func (e *Engine) txOut(ctx context.Context, ob *outbox, fn func(tx pgx.Tx) error) error {
	ob.ids, ob.committed = nil, false
	err := e.Store.Tx(ctx, func(tx pgx.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		now := time.Now()
		for i := range ob.msgs {
			m := &ob.msgs[i]
			id, err := e.Store.InsertOutbox(ctx, tx, "message", "", m.msg, now.Add(m.delay))
			if err != nil {
				return fmt.Errorf("outbox: %w", err)
			}
			m.id = id
			ob.ids = append(ob.ids, id)
		}
		for i := range ob.events {
			ev := &ob.events[i]
			id, err := e.Store.InsertOutbox(ctx, tx, "event", ev.key, ev.payload, now)
			if err != nil {
				return fmt.Errorf("outbox: %w", err)
			}
			ev.id = id
			ob.ids = append(ob.ids, id)
		}
		return e.afterOutbox(ctx, tx, ob)
	})
	if err == nil {
		ob.committed = true
	}
	return err
}

// flush publishes a committed outbox (fast path) and deletes what was sent.
// Anything it cannot publish stays in the table for the relay.
func (e *Engine) flush(ctx context.Context, ob *outbox) {
	if !ob.committed {
		return // rolled back: nothing was persisted, nothing may be sent
	}
	log := e.logger(ctx)
	sent := make([]int64, 0, len(ob.ids))
	for _, m := range ob.msgs {
		if err := e.Broker.Publish(ctx, m.msg, m.delay); err != nil {
			log.Warn("publish failed; the outbox relay will retry it", append(msgFields(m.msg), zap.Error(err))...)
			continue
		}
		sent = append(sent, m.id)
		log.Debug("message queued", append(msgFields(m.msg), zap.Duration("delay_ms", m.delay))...)
	}
	for _, ev := range ob.events {
		logLifecycle(log, ev)
		if p, ok := ev.payload.(map[string]any); ok {
			e.Telemetry.Inc(telemetry.MetricEvents, "event", ev.key, "workflow", fmt.Sprint(orBlank(p["workflow_key"])),
				"channel", fmt.Sprint(orBlank(p["channel"])))
		}
		if err := e.Broker.PublishEvent(ctx, ev.key, ev.payload); err != nil {
			log.Debug("event publish failed; the outbox relay will retry it", zap.String("event", ev.key), zap.Error(err))
			continue
		}
		sent = append(sent, ev.id)
	}
	if err := e.Store.DeleteOutbox(context.WithoutCancel(ctx), sent); err != nil {
		log.Warn("outbox cleanup failed; rows will be re-sent (consumers dedupe)", zap.Error(err))
	}
}

// logLifecycle writes one line per committed lifecycle event (order.*,
// stage.*, approval.*). Logged from flush, i.e. only after the commit.
func logLifecycle(log *zap.Logger, ev outEvent) {
	p, _ := ev.payload.(map[string]any)
	fields := []zap.Field{zap.String("event", ev.key)}
	for _, k := range []string{"order_id", "reference", "channel", "workflow_key", "version", "status", "business_status",
		"stage", "outcome", "stage_error", "error", "task_id", "reason", "by"} {
		if v, ok := p[k]; ok && v != nil && v != "" {
			fields = append(fields, zap.Any(k, v))
		}
	}
	switch ev.key {
	case "order.failed", "stage.failed":
		log.Warn(ev.key, fields...)
	default:
		log.Info(ev.key, fields...)
	}
}

func newMsg(typ, orderID, stageKey string, runSeq, attempt int) *domain.EngineMessage {
	return &domain.EngineMessage{ID: uuid.NewString(), Type: typ, OrderID: orderID, StageKey: stageKey, RunSeq: runSeq,
		Attempt: attempt, CreatedAt: time.Now().UTC()}
}

func orderEvent(o *domain.Order, extra map[string]any) map[string]any {
	ev := map[string]any{
		"order_id": o.ID, "reference": o.Reference, "external_ref": o.ExternalRef, "channel": o.Channel, "workflow_key": o.WorkflowKey,
		"version": o.Version, "status": o.Status, "business_status": o.BusinessStatus, "current_stage": o.CurrentStageKey,
		"error": o.Error, "timestamp": time.Now().UTC(),
	}
	maps.Copy(ev, extra)
	return ev
}

// --------------------------------------------------------------- versions

// Version returns a version graph. Published/archived graphs are cached and
// revalidated by their revision number (one cheap query), so a live edit made
// through any server instance is picked up at the next stage.
func (e *Engine) Version(ctx context.Context, id string) (*domain.WorkflowVersion, error) {
	if c, ok := e.versions.Load(id); ok {
		cached := c.(*domain.WorkflowVersion)
		rev, err := e.Store.CurrentRevision(ctx, id)
		if err != nil || rev == cached.Revision {
			return cached, nil // on a lookup error keep using the cached graph
		}
		e.logger(ctx).Info("workflow version changed by a live edit; reloading",
			zap.String("version_id", id), zap.Int("from_revision", cached.Revision), zap.Int("to_revision", rev))
	}
	v, err := e.Store.GetVersion(ctx, nil, id)
	if err != nil {
		return nil, err
	}
	if v.Status != domain.VersionDraft {
		e.versions.Store(id, v)
	}
	return v, nil
}

// --------------------------------------------------------------- initiate

type InitiateRequest struct {
	WorkflowKey    string          `json:"workflow_key"`
	Version        int             `json:"version,omitempty"`
	Payload        json.RawMessage `json:"payload"`
	ExternalRef    string          `json:"external_ref,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Metadata       map[string]any  `json:"metadata,omitempty"`
	// Channel the order comes from (web, mobile, partner...). The API fills
	// it from the X-Channel header when the body has none; empty uses
	// DEFAULT_CHANNEL unless CHANNEL_REQUIRED=true.
	Channel string `json:"channel,omitempty"`
	// AllowDraft lets admins run a draft version (test runs from the builder).
	AllowDraft bool `json:"allow_draft,omitempty"`
	// TraceParent is the caller's W3C traceparent header (API fills it).
	TraceParent string `json:"-"`
}

// Initiate creates an order and queues its start stage. The second return
// value is true when an existing order was returned for an idempotency key.
func (e *Engine) Initiate(ctx context.Context, req InitiateRequest, actor string) (*domain.Order, bool, error) {
	if strings.TrimSpace(req.WorkflowKey) == "" {
		return nil, false, fmt.Errorf("%w: workflow_key is required", ErrInvalid)
	}
	chKey := strings.ToLower(strings.TrimSpace(req.Channel))
	if chKey == "" {
		if e.ChannelRequired {
			return nil, false, fmt.Errorf("%w: channel is required (body field \"channel\" or X-Channel header)", ErrInvalid)
		}
		chKey = firstNonEmpty(e.DefaultChannel, "api")
	}
	fingerprint := initiateFingerprint(req)
	if req.IdempotencyKey != "" {
		if o, err := e.Store.GetOrderByIdempotencyKey(ctx, chKey, req.IdempotencyKey); err == nil {
			return e.idempotentReplay(o, req.IdempotencyKey, fingerprint)
		}
	}
	ch, err := e.Store.GetChannel(ctx, chKey)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, false, fmt.Errorf("%w: unknown channel %q (configure it under Settings → Channels)", ErrUnprocessable, chKey)
	case err != nil:
		return nil, false, err
	case !ch.Enabled:
		return nil, false, fmt.Errorf("%w: channel %q is disabled", ErrUnprocessable, chKey)
	case !ch.Allows(req.WorkflowKey):
		return nil, false, fmt.Errorf("%w: channel %q may not initiate workflow %q (allowed: %s)", ErrUnprocessable, chKey,
			req.WorkflowKey, strings.Join(ch.AllowedWorkflows, ", "))
	}
	v, err := e.Store.ResolveVersion(ctx, req.WorkflowKey, req.Version, req.AllowDraft)
	if err != nil {
		if err == store.ErrNotFound { // bare sentinel: nothing matched (wrapped ones carry their own message)
			if req.Version > 0 {
				return nil, false, fmt.Errorf("%w: workflow %q has no version %d", ErrNotFound, req.WorkflowKey, req.Version)
			}
			return nil, false, fmt.Errorf("%w: no runnable version for workflow %q (publish one first)", ErrNotFound, req.WorkflowKey)
		}
		return nil, false, err
	}
	if v.StartStageKey == "" || v.StageByKey(v.StartStageKey) == nil {
		return nil, false, fmt.Errorf("%w: workflow %q v%d has no valid start stage", ErrInvalid, req.WorkflowKey, v.Version)
	}
	payload := req.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	var payloadTree any
	if err := json.Unmarshal(payload, &payloadTree); err != nil {
		return nil, false, fmt.Errorf("%w: payload must be valid JSON", ErrInvalid)
	}
	for _, f := range v.Settings.RequiredFields {
		if _, ok := mapping.Lookup(payloadTree, f); !ok {
			return nil, false, fmt.Errorf("%w: payload field %q is required", ErrInvalid, f)
		}
	}
	o := &domain.Order{
		Reference:       newReference(),
		WorkflowID:      v.WorkflowID,
		VersionID:       v.ID,
		WorkflowKey:     v.WorkflowKey,
		Version:         v.Version,
		Status:          domain.OrderPending,
		CurrentStageKey: v.StartStageKey,
		Payload:         payload,
		Metadata:        req.Metadata,
		CreatedBy:       actor,
		Channel:         ch.Key,
	}
	if o.Metadata == nil {
		o.Metadata = map[string]any{}
	}
	if _, ok := o.Metadata["trace_id"]; !ok {
		tid := executor.ParseTraceParent(req.TraceParent)
		if tid == "" {
			tid = executor.NewTraceID()
		}
		o.Metadata["trace_id"] = tid
	}
	if req.ExternalRef != "" {
		o.ExternalRef = &req.ExternalRef
	}
	if req.IdempotencyKey != "" {
		o.IdempotencyKey = &req.IdempotencyKey
		o.IdempotencyFingerprint = &fingerprint
	}
	ob := &outbox{}
	err = e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o.Context = map[string]any{"order": payloadTree, "steps": map[string]any{}}
		if err := e.Store.InsertOrder(ctx, tx, o); err != nil {
			return err
		}
		o.Context["meta"] = metaOf(o)
		if err := e.Store.SaveOrder(ctx, tx, o); err != nil {
			return err
		}
		if err := e.Store.AddEvent(ctx, tx, o.ID, "order.initiated", "", fmt.Sprintf("Order initiated on %s v%d", o.WorkflowKey, o.Version), actor, nil); err != nil {
			return err
		}
		ob.send(newMsg(domain.MsgExecuteStage, o.ID, v.StartStageKey, o.RunSeq, 1), 0)
		ob.event("order.initiated", orderEvent(o, nil))
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) && req.IdempotencyKey != "" {
			if existing, gerr := e.Store.GetOrderByIdempotencyKey(ctx, ch.Key, req.IdempotencyKey); gerr == nil {
				return e.idempotentReplay(existing, req.IdempotencyKey, fingerprint)
			}
		}
		return nil, false, err
	}
	e.flush(ctx, ob)
	return o, false, nil
}

// idempotentReplay returns the order created earlier for the same key, or
// ErrUnprocessable when the key was used for a different request.
func (e *Engine) idempotentReplay(o *domain.Order, key, fingerprint string) (*domain.Order, bool, error) {
	if o.IdempotencyFingerprint != nil && *o.IdempotencyFingerprint != fingerprint {
		return nil, false, fmt.Errorf("%w: idempotency_key %q was already used for a different request (order %s); use a new key",
			ErrUnprocessable, key, o.Reference)
	}
	return o, true, nil
}

// initiateFingerprint hashes what makes an initiate request "the same":
// workflow, version, payload (canonical JSON) and external_ref. Metadata is
// excluded on purpose (it often carries per-attempt trace data).
func initiateFingerprint(req InitiateRequest) string {
	var payload any
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &payload)
	}
	canon, _ := json.Marshal(map[string]any{"workflow_key": req.WorkflowKey, "version": req.Version, "payload": payload,
		"external_ref": req.ExternalRef})
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

func metaOf(o *domain.Order) map[string]any {
	m := map[string]any{
		"order_id": o.ID, "reference": o.Reference, "workflow_key": o.WorkflowKey, "version": float64(o.Version),
		"created_at": o.CreatedAt.UTC().Format(time.RFC3339), "created_by": o.CreatedBy, "channel": o.Channel,
	}
	if o.ExternalRef != nil {
		m["external_ref"] = *o.ExternalRef
	}
	if tid, ok := o.Metadata["trace_id"].(string); ok {
		m["trace_id"] = tid
	}
	return m
}

const refAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

func newReference() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = refAlphabet[int(b[i])%len(refAlphabet)]
	}
	return "ORD-" + time.Now().UTC().Format("20060102") + "-" + string(b)
}

// ------------------------------------------------------------- consumer

// HandleMessage is the broker handler.
// Every message gets a scoped logger (msg_id, order_id, stage, run_seq,
// attempt) so all lines of one execution can be grepped together.
func (e *Engine) HandleMessage(ctx context.Context, msg *domain.EngineMessage) error {
	log := e.Log.With(msgFields(msg)...)
	ctx = logging.WithLogger(ctx, log)
	start := time.Now()
	log.Debug("message received", zap.Duration("queue_latency_ms", start.Sub(msg.CreatedAt)))
	var err error
	switch msg.Type {
	case domain.MsgExecuteStage:
		err = e.executeStage(ctx, msg)
	case domain.MsgResumeStage:
		err = e.resumeDelayed(ctx, msg)
	case domain.MsgApprovalTimeout:
		err = e.approvalTimeout(ctx, msg)
	default:
		err = fmt.Errorf("%w: unknown message type %q", broker.ErrPoison, msg.Type)
	}
	result := "ok"
	if err != nil {
		result = "error"
	}
	e.Telemetry.Observe(telemetry.MetricMessages, float64(time.Since(start).Microseconds())/1000, "type", msg.Type, "result", result)
	if err != nil {
		// infrastructure failure: the broker redelivers or dead-letters it
		log.Error("message handling failed", zap.Duration("took_ms", time.Since(start)), zap.Error(err))
	} else {
		log.Debug("message handled", zap.Duration("took_ms", time.Since(start)))
	}
	return err
}

// runtimeContext returns the context used for template resolution: the
// persisted context plus live global variables.
func (e *Engine) runtimeContext(ctx context.Context, o *domain.Order) map[string]any {
	c, _ := e.runtimeContextR(ctx, o)
	return c
}

// runtimeContextR also returns the redactor for this run's secret values.
func (e *Engine) runtimeContextR(ctx context.Context, o *domain.Order) (map[string]any, *redactor) {
	c := make(map[string]any, len(o.Context)+2)
	for k, v := range o.Context {
		c[k] = v
	}
	vars, red := e.varsAndRedactor(ctx)
	if vars != nil {
		c["vars"] = vars
	}
	c["meta"] = metaOf(o)
	if _, ok := c["steps"].(map[string]any); !ok {
		c["steps"] = map[string]any{}
	}
	return c, red
}

func (e *Engine) executeStage(ctx context.Context, msg *domain.EngineMessage) error {
	o, err := e.Store.GetOrder(ctx, nil, msg.OrderID, false)
	if errors.Is(err, store.ErrNotFound) {
		return nil // order deleted: drop
	}
	if err != nil {
		return err // transient: redeliver
	}
	if !e.messageCurrent(o, msg) {
		e.logger(ctx).Debug("dropping stale message", zap.Int("order_run_seq", o.RunSeq), zap.String("order_status", o.Status))
		return nil
	}
	v, err := e.Version(ctx, o.VersionID)
	if err != nil {
		return err
	}
	stage := v.StageByKey(msg.StageKey)
	if stage == nil {
		return e.failOrder(ctx, o.ID, msg.RunSeq, msg.StageKey, fmt.Sprintf("stage %q does not exist in %s v%d", msg.StageKey, v.WorkflowKey, v.Version))
	}
	maxSteps := v.Settings.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultMaxSteps
	}

	// ---- tx1: claim the stage (exec.ClaimToken fences this worker's result)
	exec := &domain.StageExecution{OrderID: o.ID, StageKey: stage.Key, StageName: stage.Name, StageType: stage.Type, VersionRevision: &v.Revision,
		Attempt: max(msg.Attempt, 1), RunSeq: msg.RunSeq, Status: domain.ExecRunning, IsCompensation: msg.Compensation, Actor: "system"}
	exec.ClaimToken = uuid.NewString()
	ob := &outbox{}
	duplicate, reclaimed := false, false
	err = e.txOut(ctx, ob, func(tx pgx.Tx) error {
		lo, err := e.Store.GetOrder(ctx, tx, o.ID, true)
		if err != nil {
			return err
		}
		if !e.messageCurrent(lo, msg) {
			duplicate = true
			return nil
		}
		// A delivery of a message that already claimed an execution: finished
		// (duplicate), still running on a live worker (check again later), or
		// left running by a worker that died (take it over, see recoverClaim).
		// Looked up first: a failed INSERT would abort the transaction.
		prev, err := e.Store.ClaimByTrigger(ctx, tx, msg.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if prev != nil && err == nil {
			take, err := e.recoverClaim(ctx, tx, lo, stage, prev, exec, msg, ob)
			if err != nil || !take {
				duplicate = true
				return err
			}
			reclaimed = true
			o = lo
			return e.Store.SaveOrder(ctx, tx, lo)
		}
		if lo.StepCount >= maxSteps && !msg.Compensation {
			lo.Status, lo.Error, lo.FailedStageKey = domain.OrderFailed, fmt.Sprintf("max steps (%d) exceeded: possible loop", maxSteps), stage.Key
			now := time.Now()
			lo.CompletedAt = &now
			ob.event("order.failed", orderEvent(lo, nil))
			_ = e.Store.AddEvent(ctx, tx, lo.ID, "order.failed", stage.Key, lo.Error, "system", nil)
			duplicate = true
			return e.Store.SaveOrder(ctx, tx, lo)
		}
		if err := e.Store.InsertExecution(ctx, tx, exec, msg.ID); err != nil {
			if errors.Is(err, store.ErrConflict) {
				duplicate = true
				return nil
			}
			return err
		}
		lo.CurrentStageKey = stage.Key
		lo.StepCount++
		if !msg.Compensation {
			lo.Status = domain.OrderRunning
		}
		setStep(lo, stage.Key, map[string]any{"status": domain.ExecRunning, "attempt": float64(exec.Attempt), "started_at": exec.StartedAt.UTC().Format(time.RFC3339Nano)}, true)
		o = lo
		if err := e.Store.AddEvent(ctx, tx, lo.ID, "stage.started", stage.Key, fmt.Sprintf("%s started (attempt %d)", stage.Name, exec.Attempt), "system", nil); err != nil {
			return err
		}
		return e.Store.SaveOrder(ctx, tx, lo)
	})
	if err != nil {
		return err
	}
	e.flush(ctx, ob)
	log := e.logger(ctx).With(zap.String("reference", o.Reference), zap.String("workflow_key", o.WorkflowKey),
		zap.String("stage_type", stage.Type), zap.String("channel", o.Channel), zap.Any("trace_id", o.Metadata["trace_id"]))
	if duplicate {
		log.Debug("duplicate or stale delivery ignored")
		return nil
	}

	// ---- execute (outside any transaction)
	if reclaimed {
		log.Warn("stage taken over: its previous worker stopped while executing; running it again", zap.String("execution_id", exec.ID))
	}
	log.Info("stage started", zap.String("execution_id", exec.ID))
	rctx, red := e.runtimeContextR(ctx, o)
	started := time.Now()
	tid, _ := o.Metadata["trace_id"].(string)
	res, inputs := e.Runner.Run(executor.WithTrace(ctx, tid), stage, rctx, false, nil)
	red.result(res) // secrets never reach stored executions or steps.*
	inputs = red.mapValue(inputs)
	e.Telemetry.Observe(telemetry.MetricStage, float64(time.Since(started).Microseconds())/1000,
		"workflow", o.WorkflowKey, "stage", stage.Key, "type", stage.Type, "result", res.Status)
	resFields := []zap.Field{zap.String("execution_id", exec.ID), zap.String("result", res.Status), zap.String("outcome", res.Outcome),
		zap.Duration("took_ms", time.Since(started))}
	if code, ok := res.Meta["status_code"]; ok {
		resFields = append(resFields, zap.Any("http_status", code))
	}
	if len(res.Missing) > 0 {
		resFields = append(resFields, zap.Strings("missing_variables", res.Missing))
	}
	if res.Status == executor.StatusFailed {
		log.Warn("stage execution failed", append(resFields, zap.String("error", res.Error), zap.Bool("retryable", res.Retryable))...)
	} else {
		log.Info("stage executed", resFields...)
	}

	// ---- tx2: record the result and route
	ob = &outbox{}
	err = e.txOut(ctx, ob, func(tx pgx.Tx) error {
		lo, err := e.Store.GetOrder(ctx, tx, o.ID, true)
		if err != nil {
			return err
		}
		fillExec(exec, res, inputs)
		// fencing: another worker may have taken this execution over (we were
		// presumed dead); then its result counts and ours is dropped
		if cl, err := e.Store.ClaimOf(ctx, tx, exec.ID); err != nil {
			return err
		} else if cl.Status != domain.ExecRunning || cl.Token != exec.ClaimToken {
			log.Warn("result discarded: this execution was taken over by another worker", zap.String("execution_id", exec.ID))
			return nil
		}
		if lo.RunSeq != msg.RunSeq || (lo.Status == domain.OrderCancelled && !msg.Compensation) {
			// cancelled/retried while executing: keep the log, discard routing
			exec.Status = domain.ExecCancelled
			exec.Error = strings.TrimSpace(exec.Error + " (order changed while executing; result discarded)")
			log.Info("result discarded: order was retried/cancelled while the stage ran", zap.Int("order_run_seq", lo.RunSeq))
			return e.Store.FinishExecution(ctx, tx, exec)
		}
		return e.applyResult(ctx, tx, lo, v, stage, exec, res, msg, ob)
	})
	if err != nil {
		return err
	}
	e.flush(ctx, ob)
	return nil
}

// messageCurrent reports whether msg still applies to the order.
func (e *Engine) messageCurrent(o *domain.Order, msg *domain.EngineMessage) bool {
	if o.RunSeq != msg.RunSeq {
		return false
	}
	if msg.Compensation {
		return o.Status == domain.OrderCancelled
	}
	return !domain.IsTerminal(o.Status)
}

func fillExec(exec *domain.StageExecution, res *executor.Result, inputs map[string]any) {
	now := time.Now()
	exec.FinishedAt = &now
	d := now.Sub(exec.StartedAt).Milliseconds()
	exec.DurationMS = &d
	exec.Outcome = res.Outcome
	exec.Error = res.Error
	if len(inputs) > 0 {
		exec.Input = mustRaw(inputs)
	}
	exec.ResolvedRequest = mustRaw(res.Request)
	raw := map[string]any{"body": res.Response}
	if res.Meta != nil {
		raw["meta"] = res.Meta
	}
	if res.Trace != nil {
		raw["trace"] = res.Trace
	}
	if len(res.Missing) > 0 {
		raw["missing_variables"] = res.Missing
	}
	exec.RawResponse = mustRaw(raw)
	exec.Output = mustRaw(res.Output)
}

func mustRaw(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// setStep writes steps.<key> in the order context. merge keeps existing fields.
func setStep(o *domain.Order, key string, fields map[string]any, merge bool) {
	if o.Context == nil {
		o.Context = map[string]any{}
	}
	steps, ok := o.Context["steps"].(map[string]any)
	if !ok {
		steps = map[string]any{}
		o.Context["steps"] = steps
	}
	cur, ok := steps[key].(map[string]any)
	if !ok || !merge {
		cur = map[string]any{}
	}
	for k, v := range fields {
		cur[k] = v
	}
	steps[key] = cur
}

func stepFields(exec *domain.StageExecution, res *executor.Result, inputs json.RawMessage) map[string]any {
	f := map[string]any{
		"status":      exec.Status,
		"outcome":     exec.Outcome,
		"attempt":     float64(exec.Attempt),
		"request":     mapping.Normalize(res.Request),
		"response":    mapping.Normalize(res.Response),
		"output":      mapping.Normalize(res.Output),
		"error":       exec.Error,
		"started_at":  exec.StartedAt.UTC().Format(time.RFC3339Nano),
		"finished_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
	if res.Meta != nil {
		f["meta"] = mapping.Normalize(res.Meta)
	}
	if len(inputs) > 0 {
		var in any
		_ = json.Unmarshal(inputs, &in)
		f["input"] = in
	}
	return f
}

// applyResult persists an execution result and routes the order. Runs in tx.
func (e *Engine) applyResult(ctx context.Context, tx pgx.Tx, o *domain.Order, v *domain.WorkflowVersion, stage *domain.Stage,
	exec *domain.StageExecution, res *executor.Result, msg *domain.EngineMessage, ob *outbox) error {

	if res.Effects != nil {
		if res.Effects.BusinessStatus != nil {
			o.BusinessStatus = *res.Effects.BusinessStatus
		}
		for k, val := range res.Effects.Metadata {
			o.Metadata[k] = val
		}
	}

	switch res.Status {
	case executor.StatusWaitingApproval:
		exec.Status = domain.ExecWaitingApproval
		exec.FinishedAt, exec.DurationMS = nil, nil
		if err := e.Store.FinishExecution(ctx, tx, exec); err != nil {
			return err
		}
		spec := res.Approval
		task := &domain.ApprovalTask{OrderID: o.ID, ExecutionID: &exec.ID, StageKey: stage.Key, StageName: stage.Name, RunSeq: o.RunSeq,
			ApproverRoles: spec.ApproverRoles, Title: spec.Title, Instructions: spec.Instructions, Display: spec.Display, RequireComment: spec.RequireComment}
		if spec.Timeout > 0 {
			due := time.Now().Add(spec.Timeout)
			task.DueAt = &due
		}
		if spec.EscalateAfter > 0 {
			at := time.Now().Add(spec.EscalateAfter)
			task.EscalateAt, task.EscalateRoles = &at, spec.EscalateRoles
		}
		if err := e.Store.InsertTask(ctx, tx, task); err != nil {
			return err
		}
		if spec.Timeout > 0 {
			m := newMsg(domain.MsgApprovalTimeout, o.ID, stage.Key, o.RunSeq, exec.Attempt)
			m.TaskID = task.ID
			ob.send(m, spec.Timeout)
		}
		if !msg.Compensation {
			o.Status = domain.OrderWaitingApproval
		}
		setStep(o, stage.Key, map[string]any{"status": domain.ExecWaitingApproval, "task_id": task.ID, "request": mapping.Normalize(spec)}, true)
		_ = e.Store.AddEvent(ctx, tx, o.ID, "approval.requested", stage.Key, "Waiting for approval: "+spec.Title, "system",
			map[string]any{"task_id": task.ID, "roles": spec.ApproverRoles})
		ob.event("approval.requested", orderEvent(o, map[string]any{"task_id": task.ID, "stage": stage.Key}))
		return e.Store.SaveOrder(ctx, tx, o)

	case executor.StatusWaiting:
		exec.Status = domain.ExecWaiting
		exec.FinishedAt, exec.DurationMS = nil, nil
		if err := e.Store.FinishExecution(ctx, tx, exec); err != nil {
			return err
		}
		if !msg.Compensation {
			o.Status = domain.OrderWaiting
		}
		setStep(o, stage.Key, map[string]any{"status": domain.ExecWaiting, "resume_at": time.Now().Add(res.Wait).UTC().Format(time.RFC3339)}, true)
		m := newMsg(domain.MsgResumeStage, o.ID, stage.Key, o.RunSeq, exec.Attempt)
		m.ExecutionID = exec.ID
		m.Compensation = msg.Compensation
		ob.send(m, res.Wait)
		_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.waiting", stage.Key, fmt.Sprintf("Waiting %s", res.Wait), "system", nil)
		return e.Store.SaveOrder(ctx, tx, o)

	case executor.StatusFailed:
		exec.Status = domain.ExecFailed
		if err := e.Store.FinishExecution(ctx, tx, exec); err != nil {
			return err
		}
		setStep(o, stage.Key, stepFields(exec, res, exec.Input), false)
		policy := stage.RetryPolicy
		wantsRetry := (res.Retryable || policy.RetryAllErrors) && exec.Attempt <= policy.MaxRetries
		if wantsRetry && !stage.CanRetry() {
			wantsRetry = false
			_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.retry_disabled", stage.Key,
				"Stage is configured as not retryable; retry policy ignored", "system", nil)
		}
		if wantsRetry {
			delay := jitter(policy.Delay(exec.Attempt))
			m := newMsg(domain.MsgExecuteStage, o.ID, stage.Key, o.RunSeq, exec.Attempt+1)
			m.Compensation = msg.Compensation
			ob.send(m, delay)
			setStep(o, stage.Key, map[string]any{"status": domain.ExecRetrying}, true)
			_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.retry_scheduled", stage.Key,
				fmt.Sprintf("Attempt %d failed (%s); retry %d/%d in %s", exec.Attempt, res.Error, exec.Attempt, policy.MaxRetries, delay), "system", nil)
			e.logger(ctx).Warn("stage retry scheduled", zap.String("reference", o.Reference), zap.Int("next_attempt", exec.Attempt+1),
				zap.Int("max_retries", policy.MaxRetries), zap.Duration("delay_ms", delay), zap.String("error", res.Error))
			return e.Store.SaveOrder(ctx, tx, o)
		}
		_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.failed", stage.Key, res.Error, "system", nil)
		ob.event("stage.failed", orderEvent(o, map[string]any{"stage": stage.Key, "stage_error": res.Error}))
		return e.route(ctx, tx, o, v, stage.Key, res.Outcome, res.Error, msg.Compensation, ob)

	default: // completed
		exec.Status = domain.ExecCompleted
		if err := e.Store.FinishExecution(ctx, tx, exec); err != nil {
			return err
		}
		setStep(o, stage.Key, stepFields(exec, res, exec.Input), false)
		_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.completed", stage.Key, fmt.Sprintf("%s completed → %s", stage.Name, res.Outcome), "system", nil)
		ob.event("stage.completed", orderEvent(o, map[string]any{"stage": stage.Key, "outcome": res.Outcome}))
		return e.route(ctx, tx, o, v, stage.Key, res.Outcome, res.Error, msg.Compensation, ob)
	}
}

// NextStage selects the transition for an outcome:
// exact trigger -> "*" -> "success" (only for non-negative outcomes).
func NextStage(v *domain.WorkflowVersion, from, outcome string) (string, bool) {
	out := v.Outgoing(from)
	for _, t := range out {
		if t.Trigger == outcome {
			return t.ToStageKey, true
		}
	}
	for _, t := range out {
		if t.Trigger == domain.OutcomeAny {
			return t.ToStageKey, true
		}
	}
	if !isNegative(outcome) {
		for _, t := range out {
			if t.Trigger == domain.OutcomeSuccess || t.Trigger == "" {
				return t.ToStageKey, true
			}
		}
	}
	return "", false
}

func isNegative(outcome string) bool {
	switch outcome {
	case domain.OutcomeFailure, domain.OutcomeRejected, domain.OutcomeTimeout:
		return true
	}
	return false
}

// route moves the order to the next stage or finishes it.
func (e *Engine) route(ctx context.Context, tx pgx.Tx, o *domain.Order, v *domain.WorkflowVersion, from, outcome, errMsg string,
	compensation bool, ob *outbox) error {
	next, ok := NextStage(v, from, outcome)
	now := time.Now()
	switch {
	case ok:
		o.CurrentStageKey = next
		if !compensation {
			o.Status = domain.OrderRunning
		}
		m := newMsg(domain.MsgExecuteStage, o.ID, next, o.RunSeq, 1)
		m.Compensation = compensation
		ob.send(m, 0)
	case compensation:
		_ = e.Store.AddEvent(ctx, tx, o.ID, "compensation.finished", from, "Compensation chain finished ("+outcome+")", "system", nil)
	case isNegative(outcome):
		o.Status = domain.OrderFailed
		o.FailedStageKey = from
		if errMsg == "" {
			errMsg = fmt.Sprintf("stage %s ended with outcome %q and no matching transition", from, outcome)
		}
		o.Error = errMsg
		o.CompletedAt = &now
		_ = e.Store.AddEvent(ctx, tx, o.ID, "order.failed", from, errMsg, "system", nil)
		ob.event("order.failed", orderEvent(o, nil))
	default:
		o.Status = domain.OrderCompleted
		o.Error = ""
		o.CompletedAt = &now
		_ = e.Store.AddEvent(ctx, tx, o.ID, "order.completed", from, "Order completed", "system", nil)
		ob.event("order.completed", orderEvent(o, nil))
	}
	return e.Store.SaveOrder(ctx, tx, o)
}

func (e *Engine) failOrder(ctx context.Context, orderID string, runSeq int, stageKey, msg string) error {
	ob := &outbox{}
	err := e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, orderID, true)
		if err != nil {
			return err
		}
		if o.RunSeq != runSeq || domain.IsTerminal(o.Status) {
			return nil
		}
		now := time.Now()
		o.Status, o.Error, o.FailedStageKey, o.CompletedAt = domain.OrderFailed, msg, stageKey, &now
		_ = e.Store.AddEvent(ctx, tx, o.ID, "order.failed", stageKey, msg, "system", nil)
		ob.event("order.failed", orderEvent(o, nil))
		return e.Store.SaveOrder(ctx, tx, o)
	})
	e.flush(ctx, ob)
	return err
}

// ------------------------------------------------------ waiting stages

// completeWaiting finishes a WAITING / WAITING_APPROVAL execution with an
// outcome and routes the order. Runs inside tx with the order locked.
func (e *Engine) completeWaiting(ctx context.Context, tx pgx.Tx, o *domain.Order, stageKey, executionID, outcome string,
	response map[string]any, actor string, compensation bool, ob *outbox) error {
	v, err := e.Version(ctx, o.VersionID)
	if err != nil {
		return err
	}
	stage := v.StageByKey(stageKey)
	if stage == nil {
		return fmt.Errorf("%w: stage %q not found", ErrState, stageKey)
	}
	var exec *domain.StageExecution
	if executionID != "" {
		exec, err = e.Store.GetExecution(ctx, tx, executionID)
	} else {
		exec, err = e.Store.LatestExecution(ctx, tx, o.ID, stageKey)
	}
	if err != nil {
		return err
	}
	// run output extractors against the decision/response
	rctx := e.runtimeContext(ctx, o)
	out := map[string]any{}
	extractCtx := map[string]any{}
	maps.Copy(extractCtx, rctx)
	extractCtx["response"] = response
	for _, m := range stage.Outputs {
		val, _ := mapping.Extract(response, extractCtx, m.Expression, m.DefaultValue)
		_ = mapping.SetPath(out, m.Name, val)
	}
	var req any
	if len(exec.ResolvedRequest) > 0 {
		_ = json.Unmarshal(exec.ResolvedRequest, &req)
	}
	res := &executor.Result{Status: executor.StatusCompleted, Outcome: outcome, Request: req, Response: response, Output: out}
	fillExec(exec, res, nil)
	exec.Actor = actor
	exec.Status = domain.ExecCompleted
	if err := e.Store.FinishExecution(ctx, tx, exec); err != nil {
		return err
	}
	setStep(o, stageKey, stepFields(exec, res, exec.Input), false)
	_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.completed", stageKey, fmt.Sprintf("%s completed → %s", stage.Name, outcome), actor, nil)
	ob.event("stage.completed", orderEvent(o, map[string]any{"stage": stageKey, "outcome": outcome}))
	errMsg := ""
	if isNegative(outcome) {
		errMsg = fmt.Sprintf("%s: %s by %s", stage.Name, outcome, actor)
		if c, _ := response["comment"].(string); c != "" {
			errMsg += " (" + c + ")"
		}
	}
	return e.route(ctx, tx, o, v, stageKey, outcome, errMsg, compensation, ob)
}

func (e *Engine) resumeDelayed(ctx context.Context, msg *domain.EngineMessage) error {
	ob := &outbox{}
	err := e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, msg.OrderID, true)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}
		if !e.messageCurrent(o, msg) || o.CurrentStageKey != msg.StageKey {
			return nil
		}
		if !msg.Compensation && o.Status != domain.OrderWaiting {
			return nil
		}
		exec, err := e.Store.GetExecution(ctx, tx, msg.ExecutionID)
		if err != nil || exec.Status != domain.ExecWaiting {
			return nil
		}
		resp := map[string]any{"resumed_at": time.Now().UTC().Format(time.RFC3339)}
		if steps, ok := o.Context["steps"].(map[string]any); ok {
			if st, ok := steps[msg.StageKey].(map[string]any); ok {
				if ra, ok := st["resume_at"]; ok {
					resp["scheduled_for"] = ra
				}
			}
		}
		return e.completeWaiting(ctx, tx, o, msg.StageKey, msg.ExecutionID, domain.OutcomeSuccess, resp, "system", msg.Compensation, ob)
	})
	if err != nil {
		return err
	}
	e.flush(ctx, ob)
	return nil
}

func orBlank(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// varsAndRedactor loads global variables and a redactor for the secret ones.
func (e *Engine) varsAndRedactor(ctx context.Context) (map[string]any, *redactor) {
	list, err := e.Store.ListVariables(ctx)
	if err != nil {
		return nil, nil
	}
	m := make(map[string]any, len(list))
	var secrets []string
	for _, v := range list {
		m[v.Key] = v.Value
		if v.IsSecret {
			secrets = append(secrets, v.Value)
		}
	}
	return m, newRedactor(secrets)
}

// jitter spreads retries over ±20% of the backoff so orders that failed
// together (a partner outage) do not all retry in the same instant.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	f := float64(binary.BigEndian.Uint64(b[:])>>11) / float64(1<<53) // [0,1)
	return time.Duration(float64(d) * (0.8 + 0.4*f))
}
