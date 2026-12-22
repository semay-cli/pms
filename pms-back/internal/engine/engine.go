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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"pms/internal/broker"
	"pms/internal/domain"
	"pms/internal/executor"
	"pms/internal/mapping"
	"pms/internal/store"
)

var (
	ErrInvalid  = errors.New("invalid request")
	ErrState    = errors.New("invalid state")
	ErrNotFound = store.ErrNotFound
	ErrForbid   = errors.New("forbidden")
)

const defaultMaxSteps = 500

type Engine struct {
	Store  *store.Store
	Broker broker.Broker
	Runner *executor.Runner

	versions sync.Map // published version id -> *domain.WorkflowVersion
}

func New(s *store.Store, b broker.Broker, r *executor.Runner) *Engine {
	return &Engine{Store: s, Broker: b, Runner: r}
}

// outbox collects broker messages/events to publish after a commit.
type outbox struct {
	msgs   []outMsg
	events []outEvent
}
type outMsg struct {
	msg   *domain.EngineMessage
	delay time.Duration
}
type outEvent struct {
	key     string
	payload any
}

func (o *outbox) send(m *domain.EngineMessage, d time.Duration) {
	o.msgs = append(o.msgs, outMsg{m, d})
}
func (o *outbox) event(key string, payload any) { o.events = append(o.events, outEvent{key, payload}) }

func (e *Engine) flush(ctx context.Context, ob *outbox) {
	for _, m := range ob.msgs {
		var err error
		for i := 0; i < 3; i++ {
			if err = e.Broker.Publish(ctx, m.msg, m.delay); err == nil {
				break
			}
			time.Sleep(time.Duration(i+1) * 300 * time.Millisecond)
		}
		if err != nil {
			slog.Error("publish failed; order may be stalled (use Resume/Retry)", "order", m.msg.OrderID, "stage", m.msg.StageKey, "err", err)
			_ = e.Store.AddEvent(ctx, nil, m.msg.OrderID, "broker.publish_failed", m.msg.StageKey, err.Error(), "system", nil)
		}
	}
	for _, ev := range ob.events {
		if err := e.Broker.PublishEvent(ctx, ev.key, ev.payload); err != nil {
			slog.Debug("event publish failed", "key", ev.key, "err", err)
		}
	}
}

func newMsg(typ, orderID, stageKey string, runSeq, attempt int) *domain.EngineMessage {
	return &domain.EngineMessage{ID: uuid.NewString(), Type: typ, OrderID: orderID, StageKey: stageKey, RunSeq: runSeq,
		Attempt: attempt, CreatedAt: time.Now().UTC()}
}

func orderEvent(o *domain.Order, extra map[string]any) map[string]any {
	ev := map[string]any{
		"order_id": o.ID, "reference": o.Reference, "external_ref": o.ExternalRef, "workflow_key": o.WorkflowKey,
		"version": o.Version, "status": o.Status, "business_status": o.BusinessStatus, "current_stage": o.CurrentStageKey,
		"error": o.Error, "timestamp": time.Now().UTC(),
	}
	for k, v := range extra {
		ev[k] = v
	}
	return ev
}

// --------------------------------------------------------------- versions

// Version returns a version graph; published/archived ones are cached forever
// (they are immutable).
func (e *Engine) Version(ctx context.Context, id string) (*domain.WorkflowVersion, error) {
	if v, ok := e.versions.Load(id); ok {
		return v.(*domain.WorkflowVersion), nil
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
	// AllowDraft lets admins run a draft version (test runs from the builder).
	AllowDraft bool `json:"allow_draft,omitempty"`
}

// Initiate creates an order and queues its start stage. The second return
// value is true when an existing order was returned for an idempotency key.
func (e *Engine) Initiate(ctx context.Context, req InitiateRequest, actor string) (*domain.Order, bool, error) {
	if strings.TrimSpace(req.WorkflowKey) == "" {
		return nil, false, fmt.Errorf("%w: workflow_key is required", ErrInvalid)
	}
	if req.IdempotencyKey != "" {
		if o, err := e.Store.GetOrderByIdempotencyKey(ctx, req.IdempotencyKey); err == nil {
			return o, true, nil
		}
	}
	v, err := e.Store.ResolveVersion(ctx, req.WorkflowKey, req.Version, req.AllowDraft)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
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
	}
	if o.Metadata == nil {
		o.Metadata = map[string]any{}
	}
	if req.ExternalRef != "" {
		o.ExternalRef = &req.ExternalRef
	}
	if req.IdempotencyKey != "" {
		o.IdempotencyKey = &req.IdempotencyKey
	}
	ob := &outbox{}
	err = e.Store.Tx(ctx, func(tx pgx.Tx) error {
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
			if existing, gerr := e.Store.GetOrderByIdempotencyKey(ctx, req.IdempotencyKey); gerr == nil {
				return existing, true, nil
			}
		}
		return nil, false, err
	}
	e.flush(ctx, ob)
	return o, false, nil
}

func metaOf(o *domain.Order) map[string]any {
	m := map[string]any{
		"order_id": o.ID, "reference": o.Reference, "workflow_key": o.WorkflowKey, "version": float64(o.Version),
		"created_at": o.CreatedAt.UTC().Format(time.RFC3339), "created_by": o.CreatedBy,
	}
	if o.ExternalRef != nil {
		m["external_ref"] = *o.ExternalRef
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
func (e *Engine) HandleMessage(ctx context.Context, msg *domain.EngineMessage) error {
	switch msg.Type {
	case domain.MsgExecuteStage:
		return e.executeStage(ctx, msg)
	case domain.MsgResumeStage:
		return e.resumeDelayed(ctx, msg)
	case domain.MsgApprovalTimeout:
		return e.approvalTimeout(ctx, msg)
	default:
		return fmt.Errorf("%w: unknown message type %q", broker.ErrPoison, msg.Type)
	}
}

// runtimeContext returns the context used for template resolution: the
// persisted context plus live global variables.
func (e *Engine) runtimeContext(ctx context.Context, o *domain.Order) map[string]any {
	c := make(map[string]any, len(o.Context)+2)
	for k, v := range o.Context {
		c[k] = v
	}
	if vars, err := e.Store.VariablesMap(ctx); err == nil {
		c["vars"] = vars
	}
	c["meta"] = metaOf(o)
	if _, ok := c["steps"].(map[string]any); !ok {
		c["steps"] = map[string]any{}
	}
	return c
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
		slog.Debug("dropping stale message", "order", o.ID, "stage", msg.StageKey, "msg_seq", msg.RunSeq, "order_seq", o.RunSeq)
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

	// ---- tx1: claim the stage
	exec := &domain.StageExecution{OrderID: o.ID, StageKey: stage.Key, StageName: stage.Name, StageType: stage.Type,
		Attempt: max(msg.Attempt, 1), RunSeq: msg.RunSeq, Status: domain.ExecRunning, IsCompensation: msg.Compensation, Actor: "system"}
	ob := &outbox{}
	duplicate := false
	err = e.Store.Tx(ctx, func(tx pgx.Tx) error {
		lo, err := e.Store.GetOrder(ctx, tx, o.ID, true)
		if err != nil {
			return err
		}
		if !e.messageCurrent(lo, msg) {
			duplicate = true
			return nil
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
	if duplicate {
		return nil
	}

	// ---- execute (outside any transaction)
	rctx := e.runtimeContext(ctx, o)
	res, inputs := e.Runner.Run(ctx, stage, rctx, false, nil)

	// ---- tx2: record the result and route
	ob = &outbox{}
	err = e.Store.Tx(ctx, func(tx pgx.Tx) error {
		lo, err := e.Store.GetOrder(ctx, tx, o.ID, true)
		if err != nil {
			return err
		}
		fillExec(exec, res, inputs)
		if lo.RunSeq != msg.RunSeq || (lo.Status == domain.OrderCancelled && !msg.Compensation) {
			// cancelled/retried while executing: keep the log, discard routing
			exec.Status = domain.ExecCancelled
			exec.Error = strings.TrimSpace(exec.Error + " (order changed while executing; result discarded)")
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
		if (res.Retryable || policy.RetryAllErrors) && exec.Attempt <= policy.MaxRetries {
			delay := policy.Delay(exec.Attempt)
			m := newMsg(domain.MsgExecuteStage, o.ID, stage.Key, o.RunSeq, exec.Attempt+1)
			m.Compensation = msg.Compensation
			ob.send(m, delay)
			setStep(o, stage.Key, map[string]any{"status": domain.ExecRetrying}, true)
			_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.retry_scheduled", stage.Key,
				fmt.Sprintf("Attempt %d failed (%s); retry %d/%d in %s", exec.Attempt, res.Error, exec.Attempt, policy.MaxRetries, delay), "system", nil)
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
	err := e.Store.Tx(ctx, func(tx pgx.Tx) error {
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
	for k, val := range rctx {
		extractCtx[k] = val
	}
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
	err := e.Store.Tx(ctx, func(tx pgx.Tx) error {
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
