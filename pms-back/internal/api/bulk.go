package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"pms/internal/engine"
	"pms/internal/logging"
	"pms/internal/store"
)

// BulkRequest applies one operation to many orders, chosen by ids or filter.
type BulkRequest struct {
	Action   string   `json:"action"` // retry | resume | skip | cancel
	OrderIDs []string `json:"order_ids,omitempty"`
	Filter   struct {
		Status        string `json:"status,omitempty"`
		WorkflowKey   string `json:"workflow_key,omitempty"`
		Channel       string `json:"channel,omitempty"`
		FailedStage   string `json:"failed_stage_key,omitempty"`
		StalledMinute int    `json:"stalled_minutes,omitempty"`
	} `json:"filter"`
	Max    int    `json:"max,omitempty"` // default 100, at most 500
	DryRun bool   `json:"dry_run,omitempty"`
	Reason string `json:"reason,omitempty"`
	// action-specific
	Retry engine.RetryRequest `json:"retry"`
	Skip  engine.SkipRequest  `json:"skip"`
	// Cancel: run compensation
	Compensate bool `json:"compensate,omitempty"`
}

type bulkItem struct {
	OrderID string `json:"order_id"`
	Status  string `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
}

const bulkMax = 500

func (s *Server) bulkOrders(c *fiber.Ctx) error {
	var req BulkRequest
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return bad("invalid JSON body: " + err.Error())
	}
	req.Action = strings.ToLower(strings.TrimSpace(req.Action))
	switch req.Action {
	case "retry", "resume", "skip", "cancel":
	default:
		return bad("action must be retry, resume, skip or cancel")
	}
	if req.Max <= 0 {
		req.Max = 100
	}
	req.Max = min(req.Max, bulkMax)
	f := req.Filter
	ids := req.OrderIDs
	if len(ids) == 0 {
		if f.Status == "" && f.WorkflowKey == "" && f.FailedStage == "" && f.StalledMinute == 0 && f.Channel == "" {
			return bad("give order_ids or at least one filter (status, workflow_key, failed_stage_key, channel, stalled_minutes)")
		}
		var err error
		ids, err = s.Store.OrderIDs(c.Context(), store.OrderFilter{Status: f.Status, WorkflowKey: f.WorkflowKey, Channel: f.Channel,
			FailedStage: f.FailedStage, Stalled: time.Duration(f.StalledMinute) * time.Minute}, req.Max)
		if err != nil {
			return err
		}
	}
	if len(ids) > req.Max {
		ids = ids[:req.Max]
	}
	if req.DryRun {
		return c.JSON(fiber.Map{"action": req.Action, "dry_run": true, "matched": len(ids), "order_ids": ids})
	}
	who := actor(c)
	results := make([]bulkItem, 0, len(ids))
	ok := 0
	for _, id := range ids {
		if c.Context().Err() != nil {
			break
		}
		var st string
		var err error
		switch req.Action {
		case "retry":
			o, e := s.Engine.Retry(c.Context(), id, req.Retry, who)
			err = e
			if o != nil {
				st = o.Status
			}
		case "resume":
			o, e := s.Engine.Resume(c.Context(), id, who)
			err = e
			if o != nil {
				st = o.Status
			}
		case "skip":
			sk := req.Skip
			if sk.Reason == "" {
				sk.Reason = req.Reason
			}
			o, e := s.Engine.Skip(c.Context(), id, sk, who)
			err = e
			if o != nil {
				st = o.Status
			}
		case "cancel":
			o, e := s.Engine.Cancel(c.Context(), id, engine.CancelRequest{Reason: req.Reason, Compensate: req.Compensate}, who)
			err = e
			if o != nil {
				st = o.Status
			}
		}
		it := bulkItem{OrderID: id, Status: st}
		if err != nil {
			it.Error = err.Error()
		} else {
			ok++
		}
		results = append(results, it)
	}
	logging.From(c.Context(), s.Log).Info("bulk order action", zap.String("action", req.Action), zap.Int("matched", len(ids)),
		zap.Int("succeeded", ok), zap.Int("failed", len(results)-ok))
	return c.JSON(fiber.Map{"action": req.Action, "matched": len(ids), "succeeded": ok, "failed": len(results) - ok, "results": results,
		"summary": fmt.Sprintf("%s: %d of %d orders", req.Action, ok, len(ids))})
}
