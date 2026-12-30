package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"pms/internal/domain"
	"pms/internal/store"
)

// SweeperConfig controls the periodic safety net.
type SweeperConfig struct {
	Every time.Duration // how often (default 1m)
	// StuckAfter: an active order unchanged this long is flagged
	// (event order.stalled, gauge orders_stalled). Keep it above the
	// longest retry backoff. 0 = no stall detection.
	StuckAfter time.Duration
}

// RunSweeper is the safety net for timers that live in the broker. One
// instance at a time does the work (advisory lock); the others skip a round.
//   - approvals past due_at whose timeout message was lost are timed out;
//   - approvals due for escalation are offered to their escalation roles;
//   - orders that stopped moving are flagged for operators.
func (e *Engine) RunSweeper(ctx context.Context, cfg SweeperConfig) {
	if cfg.Every <= 0 {
		cfg.Every = time.Minute
	}
	t := time.NewTicker(cfg.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := e.Store.TryLocked(ctx, "pms:sweeper", func() error { return e.sweep(ctx, cfg) }); err != nil && ctx.Err() == nil {
			e.Log.Warn("sweeper failed", zap.Error(err))
		}
	}
}

func (e *Engine) sweep(ctx context.Context, cfg SweeperConfig) error {
	overdue, err := e.Store.OverdueTasks(ctx, time.Minute, 100)
	if err != nil {
		return fmt.Errorf("overdue approvals: %w", err)
	}
	for _, t := range overdue {
		e.Log.Warn("approval past its deadline without a timeout; timing it out now", zap.String("task_id", t.ID), zap.String("order_id", t.OrderID))
		if err := e.approvalTimeout(ctx, &domain.EngineMessage{Type: domain.MsgApprovalTimeout, OrderID: t.OrderID, StageKey: t.StageKey, TaskID: t.ID}); err != nil {
			e.Log.Warn("sweeper: approval timeout failed", zap.String("task_id", t.ID), zap.Error(err))
		}
		e.Telemetry.Inc("sweeper_actions", "action", "approval_timeout")
	}

	due, err := e.Store.EscalationDue(ctx, 100)
	if err != nil {
		return fmt.Errorf("escalations: %w", err)
	}
	for _, t := range due {
		if err := e.escalate(ctx, t); err != nil {
			e.Log.Warn("sweeper: escalation failed", zap.String("task_id", t.ID), zap.Error(err))
		}
	}

	if cfg.StuckAfter > 0 {
		stalled, err := e.Store.NewlyStalledOrders(ctx, cfg.StuckAfter, 100)
		if err != nil {
			return fmt.Errorf("stalled orders: %w", err)
		}
		for _, o := range stalled {
			if err := e.flagStalled(ctx, o, cfg.StuckAfter); err != nil {
				e.Log.Warn("sweeper: flag stalled order failed", zap.String("order_id", o.ID), zap.Error(err))
			}
		}
	}
	return nil
}

func (e *Engine) escalate(ctx context.Context, t store.DueTask) error {
	ob := &outbox{}
	escalated := false
	err := e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, t.OrderID, true) // order first (invariant 6)
		if err != nil {
			return err
		}
		roles, ok, err := e.Store.EscalateTask(ctx, tx, t.ID)
		if err != nil || !ok {
			return err
		}
		escalated = true
		msg := "Approval escalated to " + strings.Join(roles, ", ")
		if err := e.Store.AddEvent(ctx, tx, o.ID, "approval.escalated", t.StageKey, msg, "system", map[string]any{"task_id": t.ID, "roles": roles}); err != nil {
			return err
		}
		ob.event("approval.escalated", orderEvent(o, map[string]any{"task_id": t.ID, "stage": t.StageKey, "roles": roles}))
		return nil
	})
	if err == nil && escalated {
		e.Telemetry.Inc("sweeper_actions", "action", "approval_escalated")
	}
	e.flush(ctx, ob)
	return err
}

func (e *Engine) flagStalled(ctx context.Context, so store.StalledOrder, after time.Duration) error {
	ob := &outbox{}
	err := e.txOut(ctx, ob, func(tx pgx.Tx) error {
		o, err := e.Store.GetOrder(ctx, tx, so.ID, true)
		if err != nil {
			return err
		}
		if (o.Status != domain.OrderRunning && o.Status != domain.OrderPending) || time.Since(o.UpdatedAt) < after {
			return nil // moved meanwhile
		}
		msg := fmt.Sprintf("No progress for %s at stage %q (status %s). Check the stage's target and the broker, then Resume, Retry or Cancel.",
			time.Since(o.UpdatedAt).Round(time.Minute), o.CurrentStageKey, o.Status)
		if err := e.Store.AddEvent(ctx, tx, o.ID, "order.stalled", o.CurrentStageKey, msg, "system", nil); err != nil {
			return err
		}
		ob.event("order.stalled", orderEvent(o, map[string]any{"stage": o.CurrentStageKey}))
		e.Log.Warn("order stalled", zap.String("order_id", o.ID), zap.String("reference", o.Reference), zap.String("stage", o.CurrentStageKey),
			zap.Duration("idle", time.Since(o.UpdatedAt)))
		return nil
	})
	if err == nil {
		e.Telemetry.Inc("sweeper_actions", "action", "order_stalled")
	}
	e.flush(ctx, ob)
	return err
}
