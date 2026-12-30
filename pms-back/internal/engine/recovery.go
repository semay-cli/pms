package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"pms/internal/domain"
	"pms/internal/store"
)

// defaultStallGrace is added to a stage's timeout before a running
// execution whose message came back is presumed abandoned.
const defaultStallGrace = 30 * time.Second

// stallAfter is how long an execution may legitimately run: the executor's
// timeout (the runner adds 2s) plus a grace period.
func (e *Engine) stallAfter(stage *domain.Stage) time.Duration {
	t := 30 * time.Second
	if e.Runner != nil && e.Runner.Deps != nil && e.Runner.Deps.DefaultTimeout > 0 {
		t = e.Runner.Deps.DefaultTimeout
	}
	if stage.TimeoutMS > 0 {
		t = time.Duration(stage.TimeoutMS) * time.Millisecond
	}
	grace := e.StallGrace
	if grace <= 0 {
		grace = defaultStallGrace
	}
	return t + 2*time.Second + grace
}

// recoverClaim handles a message whose execution row already exists. It runs
// in tx1 with the order row locked (lock order: order, then execution).
//
//   - finished execution: a real duplicate, ignore it;
//   - running for less than stallAfter: its worker may still be busy, so the
//     message is sent again for when that worker must be done;
//   - running for longer: the worker died between claim and record (crash,
//     kill, lost connection, rolling deploy). A retryable stage is taken over
//     with a new claim token (the dead worker's result, should it ever
//     arrive, is discarded by the token check). A stage that is not
//     retryable must not run twice: the order fails with an explanation.
//
// It returns true when this worker now owns the execution.
func (e *Engine) recoverClaim(ctx context.Context, tx pgx.Tx, lo *domain.Order, stage *domain.Stage, prev *store.ExecutionClaim,
	exec *domain.StageExecution, msg *domain.EngineMessage, ob *outbox) (bool, error) {
	if prev.Status != domain.ExecRunning {
		return false, nil
	}
	log := e.logger(ctx).With(zap.String("execution_id", prev.ID))
	age, limit := time.Since(prev.StartedAt), e.stallAfter(stage)
	if age < limit {
		again := *msg
		ob.send(&again, limit-age+time.Second)
		log.Info("stage is still running on another worker; checking again later", zap.Duration("in_ms", limit-age+time.Second))
		return false, nil
	}
	now := time.Now()
	if !stage.CanRetry() {
		reason := fmt.Sprintf("the worker running stage %q stopped before recording its result, so the outcome is unknown; "+
			"the stage is not retryable, so it is not run again. Check the target system, then skip or cancel the order", stage.Key)
		d := now.Sub(prev.StartedAt).Milliseconds()
		if err := e.Store.FinishExecution(ctx, tx, &domain.StageExecution{ID: prev.ID, Status: domain.ExecFailed, Outcome: domain.OutcomeFailure,
			Error: reason, FinishedAt: &now, DurationMS: &d, Actor: "system"}); err != nil {
			return false, err
		}
		lo.Status, lo.Error, lo.FailedStageKey, lo.CompletedAt = domain.OrderFailed, reason, stage.Key, &now
		setStep(lo, stage.Key, map[string]any{"status": domain.ExecFailed, "error": reason}, true)
		_ = e.Store.AddEvent(ctx, tx, lo.ID, "order.failed", stage.Key, reason, "system", nil)
		ob.event("order.failed", orderEvent(lo, nil))
		log.Warn("abandoned execution of a non-retryable stage: order failed instead of running it twice")
		return false, e.Store.SaveOrder(ctx, tx, lo)
	}
	started, err := e.Store.Reclaim(ctx, tx, prev.ID, exec.ClaimToken)
	if err != nil {
		return false, err
	}
	exec.ID, exec.StartedAt = prev.ID, started
	lo.CurrentStageKey = stage.Key
	setStep(lo, stage.Key, map[string]any{"status": domain.ExecRunning, "attempt": float64(exec.Attempt), "started_at": started.UTC().Format(time.RFC3339Nano)}, true)
	note := fmt.Sprintf("%s taken over after its worker stopped (running it again, attempt %d)", stage.Name, exec.Attempt)
	if err := e.Store.AddEvent(ctx, tx, lo.ID, "stage.recovered", stage.Key, note, "system", nil); err != nil {
		return false, err
	}
	ob.event("stage.recovered", orderEvent(lo, map[string]any{"stage": stage.Key, "execution_id": prev.ID}))
	return true, nil
}
