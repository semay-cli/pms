package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"pms/internal/domain"
	"pms/internal/executor"
	"pms/internal/mapping"
)

// --------------------------------------------------------------- approvals

type DecisionRequest struct {
	Decision string `json:"decision"` // approve | reject
	Comment  string `json:"comment"`
}

// Decide approves or rejects a pending approval task.
func (e *Engine) Decide(ctx context.Context, taskID string, req DecisionRequest, p *domain.Principal) (*domain.ApprovalTask, error) {
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	var outcome, status string
	switch decision {
	case "approve", "approved":
		outcome, status = domain.OutcomeApproved, "approved"
	case "reject", "rejected":
		outcome, status = domain.OutcomeRejected, "rejected"
	default:
		return nil, fmt.Errorf("%w: decision must be approve or reject", ErrInvalid)
	}
	t, err := e.Store.GetTask(ctx, nil, taskID, false)
	if err != nil {
		return nil, err
	}
	if !p.HasRole(t.ApproverRoles...) && len(t.ApproverRoles) > 0 {
		return nil, fmt.Errorf("%w: requires one of roles %v", ErrForbid, t.ApproverRoles)
	}
	if t.RequireComment && strings.TrimSpace(req.Comment) == "" {
		return nil, fmt.Errorf("%w: a comment is required for this approval", ErrInvalid)
	}
	actor := p.Display()
	ob := &outbox{}
	err = e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, t.OrderID, true) // lock order first (same order as cancel)
		if err != nil {
			return err
		}
		lt, err := e.Store.GetTask(ctx, tx, taskID, true)
		if err != nil {
			return err
		}
		if lt.Status != "pending" {
			return fmt.Errorf("%w: task is already %s", ErrState, lt.Status)
		}
		if o.RunSeq != lt.RunSeq || o.Status != domain.OrderWaitingApproval || o.CurrentStageKey != lt.StageKey {
			return fmt.Errorf("%w: order is no longer waiting on this approval", ErrState)
		}
		if err := e.Store.DecideTask(ctx, tx, taskID, status, req.Comment, actor); err != nil {
			return err
		}
		resp := map[string]any{"decision": status, "approved": status == "approved", "comment": req.Comment,
			"decided_by": actor, "decided_at": time.Now().UTC().Format(time.RFC3339)}
		execID := ""
		if lt.ExecutionID != nil {
			execID = *lt.ExecutionID
		}
		_ = e.Store.AddEvent(ctx, tx, o.ID, "approval."+status, lt.StageKey, fmt.Sprintf("%s by %s", status, actor), actor,
			map[string]any{"comment": req.Comment})
		return e.completeWaiting(ctx, tx, o, lt.StageKey, execID, outcome, resp, actor, false, ob)
	})
	if err != nil {
		return nil, err
	}
	e.flush(ctx, ob)
	return e.Store.GetTask(ctx, nil, taskID, false)
}

func (e *Engine) approvalTimeout(ctx context.Context, msg *domain.EngineMessage) error {
	t, err := e.Store.GetTask(ctx, nil, msg.TaskID, false)
	if err != nil || t.Status != "pending" {
		return nil
	}
	o, err := e.Store.GetOrder(ctx, nil, msg.OrderID, false)
	if err != nil {
		return nil
	}
	v, err := e.Version(ctx, o.VersionID)
	if err != nil {
		return err
	}
	stage := v.StageByKey(t.StageKey)
	action := "reject"
	if stage != nil {
		var cfg executor.ApprovalConfig
		_ = json.Unmarshal(stage.Config, &cfg)
		if cfg.TimeoutAction != "" {
			action = cfg.TimeoutAction
		}
	}
	ob := &outbox{}
	err = e.txOut(ctx, ob, func(tx pgx.Tx) error {
		lo, err := e.Store.GetOrder(ctx, tx, msg.OrderID, true)
		if err != nil {
			return err
		}
		lt, err := e.Store.GetTask(ctx, tx, msg.TaskID, true)
		if err != nil {
			return err
		}
		if lt.Status != "pending" || lo.RunSeq != lt.RunSeq || lo.Status != domain.OrderWaitingApproval {
			return nil
		}
		execID := ""
		if lt.ExecutionID != nil {
			execID = *lt.ExecutionID
		}
		const actor = "system:timeout"
		resp := map[string]any{"decision": "expired", "approved": false, "comment": "approval timed out", "decided_by": actor,
			"decided_at": time.Now().UTC().Format(time.RFC3339), "timeout_action": action}
		_ = e.Store.AddEvent(ctx, tx, lo.ID, "approval.timeout", lt.StageKey, "Approval timed out; action="+action, actor, nil)
		switch action {
		case "approve":
			resp["decision"], resp["approved"] = "approved", true
			if err := e.Store.DecideTask(ctx, tx, lt.ID, "approved", "auto-approved on timeout", actor); err != nil {
				return err
			}
			return e.completeWaiting(ctx, tx, lo, lt.StageKey, execID, domain.OutcomeApproved, resp, actor, false, ob)
		case "timeout":
			if err := e.Store.DecideTask(ctx, tx, lt.ID, "expired", "timed out", actor); err != nil {
				return err
			}
			return e.completeWaiting(ctx, tx, lo, lt.StageKey, execID, domain.OutcomeTimeout, resp, actor, false, ob)
		case "fail":
			if err := e.Store.DecideTask(ctx, tx, lt.ID, "expired", "timed out", actor); err != nil {
				return err
			}
			if err := e.Store.CancelOpenExecutions(ctx, tx, lo.ID, domain.ExecFailed); err != nil {
				return err
			}
			now := time.Now()
			lo.Status, lo.FailedStageKey, lo.Error, lo.CompletedAt = domain.OrderFailed, lt.StageKey, "approval timed out", &now
			ob.event("order.failed", orderEvent(lo, nil))
			return e.Store.SaveOrder(ctx, tx, lo)
		default: // reject
			if err := e.Store.DecideTask(ctx, tx, lt.ID, "rejected", "auto-rejected on timeout", actor); err != nil {
				return err
			}
			resp["decision"] = "rejected"
			return e.completeWaiting(ctx, tx, lo, lt.StageKey, execID, domain.OutcomeRejected, resp, actor, false, ob)
		}
	})
	if err != nil {
		return err
	}
	e.flush(ctx, ob)
	return nil
}

// ---------------------------------------------------- retry / cancel / skip

type RetryRequest struct {
	// Stage to restart from; defaults to the failed (or current) stage.
	StageKey string `json:"stage_key,omitempty"`
	// Deep-merged into the order payload (and context.order) before retrying.
	PayloadOverrides map[string]any `json:"payload_overrides,omitempty"`
	// Allow retrying RUNNING/WAITING orders that look stalled.
	Force bool `json:"force,omitempty"`
}

func (e *Engine) Retry(ctx context.Context, orderID string, req RetryRequest, actor string) (*domain.Order, error) {
	ob := &outbox{}
	var out *domain.Order
	err := e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, orderID, true)
		if err != nil {
			return err
		}
		switch o.Status {
		case domain.OrderFailed, domain.OrderCancelled:
		case domain.OrderCompleted:
			if req.StageKey == "" {
				return fmt.Errorf("%w: completed orders can only be re-run from an explicit stage_key", ErrState)
			}
		default:
			if !req.Force {
				return fmt.Errorf("%w: order is %s; pass force=true to restart a stalled order", ErrState, o.Status)
			}
		}
		v, err := e.Version(ctx, o.VersionID)
		if err != nil {
			return err
		}
		stageKey := firstNonEmpty(req.StageKey, o.FailedStageKey, o.CurrentStageKey, v.StartStageKey)
		st := v.StageByKey(stageKey)
		if st == nil {
			return fmt.Errorf("%w: stage %q does not exist", ErrInvalid, stageKey)
		}
		if !st.CanRetry() {
			return fmt.Errorf("%w: stage %q is configured as not retryable; skip it (if skippable), cancel the order, or retry from another stage_key",
				ErrState, stageKey)
		}
		if len(req.PayloadOverrides) > 0 {
			var payload map[string]any
			_ = json.Unmarshal(o.Payload, &payload)
			if payload == nil {
				payload = map[string]any{}
			}
			deepMerge(payload, mapping.Normalize(req.PayloadOverrides).(map[string]any))
			o.Payload = mustRaw(payload)
			o.Context["order"] = payload
		}
		if err := e.Store.CancelPendingTasks(ctx, tx, o.ID); err != nil {
			return err
		}
		if err := e.Store.CancelOpenExecutions(ctx, tx, o.ID, domain.ExecCancelled); err != nil {
			return err
		}
		o.RunSeq++
		o.Status = domain.OrderRunning
		o.CurrentStageKey = stageKey
		o.FailedStageKey, o.Error, o.CancelReason, o.CancelledBy = "", "", "", ""
		o.CompletedAt = nil
		o.StepCount = 0
		if err := e.Store.AddEvent(ctx, tx, o.ID, "order.retried", stageKey, "Retry from "+stageKey, actor,
			map[string]any{"payload_overrides": req.PayloadOverrides}); err != nil {
			return err
		}
		if err := e.Store.SaveOrder(ctx, tx, o); err != nil {
			return err
		}
		ob.send(newMsg(domain.MsgExecuteStage, o.ID, stageKey, o.RunSeq, 1), 0)
		ob.event("order.retried", orderEvent(o, map[string]any{"stage": stageKey, "by": actor}))
		out = o
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.flush(ctx, ob)
	return out, nil
}

type CancelRequest struct {
	Reason string `json:"reason"`
	// Run the workflow's configured compensation stage chain.
	Compensate bool `json:"compensate"`
}

func (e *Engine) Cancel(ctx context.Context, orderID string, req CancelRequest, actor string) (*domain.Order, error) {
	ob := &outbox{}
	var out *domain.Order
	err := e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, orderID, true)
		if err != nil {
			return err
		}
		if domain.IsTerminal(o.Status) {
			return fmt.Errorf("%w: order is already %s", ErrState, o.Status)
		}
		v, err := e.Version(ctx, o.VersionID)
		if err != nil {
			return err
		}
		if err := e.Store.CancelPendingTasks(ctx, tx, o.ID); err != nil {
			return err
		}
		if err := e.Store.CancelOpenExecutions(ctx, tx, o.ID, domain.ExecCancelled); err != nil {
			return err
		}
		now := time.Now()
		o.RunSeq++ // invalidates every queued message for this order
		o.Status = domain.OrderCancelled
		o.CancelReason = req.Reason
		o.CancelledBy = actor
		o.CompletedAt = &now
		if err := e.Store.AddEvent(ctx, tx, o.ID, "order.cancelled", o.CurrentStageKey, firstNonEmpty(req.Reason, "cancelled"), actor, nil); err != nil {
			return err
		}
		comp := v.Settings.CompensationStageKey
		if req.Compensate && comp != "" && v.StageByKey(comp) != nil {
			m := newMsg(domain.MsgExecuteStage, o.ID, comp, o.RunSeq, 1)
			m.Compensation = true
			ob.send(m, 0)
			_ = e.Store.AddEvent(ctx, tx, o.ID, "compensation.started", comp, "Running compensation stage "+comp, actor, nil)
		}
		if err := e.Store.SaveOrder(ctx, tx, o); err != nil {
			return err
		}
		ob.event("order.cancelled", orderEvent(o, map[string]any{"reason": req.Reason, "by": actor}))
		out = o
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.flush(ctx, ob)
	return out, nil
}

type SkipRequest struct {
	StageKey string         `json:"stage_key,omitempty"`
	Outcome  string         `json:"outcome,omitempty"`
	Output   map[string]any `json:"output,omitempty"`
	Reason   string         `json:"reason,omitempty"`
}

// Skip marks a failed (or waiting) stage as skipped and continues routing with
// the given outcome (default success) and optional manual output.
func (e *Engine) Skip(ctx context.Context, orderID string, req SkipRequest, actor string) (*domain.Order, error) {
	ob := &outbox{}
	var out *domain.Order
	err := e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, orderID, true)
		if err != nil {
			return err
		}
		if o.Status == domain.OrderCompleted || o.Status == domain.OrderCancelled {
			return fmt.Errorf("%w: order is %s", ErrState, o.Status)
		}
		v, err := e.Version(ctx, o.VersionID)
		if err != nil {
			return err
		}
		stageKey := firstNonEmpty(req.StageKey, o.FailedStageKey, o.CurrentStageKey)
		stage := v.StageByKey(stageKey)
		if stage == nil {
			return fmt.Errorf("%w: stage %q not found", ErrInvalid, stageKey)
		}
		if !stage.CanSkip() {
			return fmt.Errorf("%w: stage %q is configured as not skippable", ErrState, stageKey)
		}
		if err := e.Store.CancelPendingTasks(ctx, tx, o.ID); err != nil {
			return err
		}
		if err := e.Store.CancelOpenExecutions(ctx, tx, o.ID, domain.ExecSkipped); err != nil {
			return err
		}
		outcome := firstNonEmpty(req.Outcome, domain.OutcomeSuccess)
		output := req.Output
		if output == nil {
			output = map[string]any{}
		}
		exec := &domain.StageExecution{OrderID: o.ID, StageKey: stage.Key, StageName: stage.Name, StageType: stage.Type, Attempt: 1,
			RunSeq: o.RunSeq + 1, Status: domain.ExecSkipped, Actor: actor, VersionRevision: &v.Revision}
		if err := e.Store.InsertExecution(ctx, tx, exec, ""); err != nil {
			return err
		}
		now := time.Now()
		d := int64(0)
		exec.FinishedAt, exec.DurationMS, exec.Outcome = &now, &d, outcome
		exec.Output = mustRaw(output)
		exec.Error = firstNonEmpty(req.Reason, "skipped manually")
		if err := e.Store.FinishExecution(ctx, tx, exec); err != nil {
			return err
		}
		o.RunSeq++
		o.FailedStageKey, o.Error, o.CompletedAt = "", "", nil
		setStep(o, stage.Key, map[string]any{"status": domain.ExecSkipped, "outcome": outcome, "output": mapping.Normalize(output),
			"response": map[string]any{}, "skipped_by": actor}, false)
		_ = e.Store.AddEvent(ctx, tx, o.ID, "stage.skipped", stage.Key, firstNonEmpty(req.Reason, "Skipped")+" → "+outcome, actor, nil)
		ob.event("stage.skipped", orderEvent(o, map[string]any{"stage": stage.Key, "outcome": outcome, "by": actor, "reason": req.Reason}))
		out = o
		return e.route(ctx, tx, o, v, stage.Key, outcome, "", false, ob)
	})
	if err != nil {
		return nil, err
	}
	e.flush(ctx, ob)
	return out, nil
}

// Resume re-queues the current stage of a stalled RUNNING/WAITING order.
func (e *Engine) Resume(ctx context.Context, orderID, actor string) (*domain.Order, error) {
	o, err := e.Store.GetOrder(ctx, nil, orderID, false)
	if err != nil {
		return nil, err
	}
	if o.Status == domain.OrderWaitingApproval {
		return nil, fmt.Errorf("%w: order is waiting for an approval decision", ErrState)
	}
	return e.Retry(ctx, orderID, RetryRequest{StageKey: o.CurrentStageKey, Force: true}, actor)
}

func deepMerge(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				deepMerge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ------------------------------------------------------------ test mode

type TestRequest struct {
	Stage domain.Stage `json:"stage"`
	// Context to resolve against. Missing "order" defaults to the version's
	// sample payload when VersionID is set.
	Context   map[string]any `json:"context"`
	VersionID string         `json:"version_id,omitempty"`
	// resolve (dry run, no side effects) | execute (live call)
	Mode         string `json:"mode"`
	MockResponse any    `json:"mock_response,omitempty"`
	// Store the live response as the stage sample (feeds the variable picker).
	SaveSample bool `json:"save_sample,omitempty"`
}

type TestResult struct {
	*executor.Result
	Input     map[string]any `json:"input"`
	NextStage string         `json:"next_stage,omitempty"`
	Context   map[string]any `json:"context"`
}

func (e *Engine) TestStage(ctx context.Context, req TestRequest) (*TestResult, error) {
	if _, ok := e.Runner.Registry.Get(req.Stage.Type); !ok {
		return nil, fmt.Errorf("%w: unknown stage type %q", ErrInvalid, req.Stage.Type)
	}
	c := map[string]any{}
	for k, v := range req.Context {
		c[k] = v
	}
	var v *domain.WorkflowVersion
	if req.VersionID != "" {
		var err error
		v, err = e.Store.GetVersion(ctx, nil, req.VersionID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	if _, ok := c["order"]; !ok && v != nil && len(v.Settings.SamplePayload) > 0 {
		var sp any
		_ = json.Unmarshal(v.Settings.SamplePayload, &sp)
		c["order"] = sp
	}
	if _, ok := c["steps"]; !ok {
		c["steps"] = map[string]any{}
	}
	if _, ok := c["meta"]; !ok {
		c["meta"] = map[string]any{"order_id": "00000000-0000-0000-0000-000000000000", "reference": "ORD-TEST", "workflow_key": "test", "version": 0}
	}
	vars, red := e.varsAndRedactor(ctx)
	if vars != nil {
		c["vars"] = vars
	}
	dry := req.Mode != "execute"
	res, inputs := e.Runner.Run(ctx, &req.Stage, c, dry && req.MockResponse == nil, req.MockResponse)
	// the live-test panel shows what would be sent, with secret values hidden
	red.result(res)
	out := &TestResult{Result: res, Input: red.mapValue(inputs), Context: red.mapValue(c)}
	if v != nil && res.Status == executor.StatusCompleted {
		out.NextStage, _ = NextStage(v, req.Stage.Key, res.Outcome)
	}
	if req.SaveSample && v != nil && res.Response != nil && (req.Mode == "execute" || req.MockResponse != nil) {
		_ = e.Store.SaveSampleResponse(ctx, v.ID, req.Stage.Key, res.Response)
	}
	return out, nil
}
