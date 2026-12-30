package executor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"pms/internal/domain"
	"pms/internal/mapping"
	"pms/internal/rules"
)

// ------------------------------------------------------------------ Decision

type Branch struct {
	Name      string          `json:"name"`
	Label     string          `json:"label"`
	Condition rules.Condition `json:"condition"`
}

type DecisionConfig struct {
	Branches      []Branch `json:"branches"`
	DefaultBranch string   `json:"default_branch"`
}

type DecisionExecutor struct{}

func (e *DecisionExecutor) Type() string { return domain.StageDecision }
func (e *DecisionExecutor) Describe() TypeInfo {
	return TypeInfo{Type: domain.StageDecision, Label: "Logical Decision", Description: "Route to a branch using a no-code rule builder",
		Outcomes: []string{"<branch name>", "default"}}
}

func (e *DecisionExecutor) Execute(_ context.Context, req *Request) *Result {
	var cfg DecisionConfig
	if err := decodeConfig(req.Stage, &cfg); err != nil {
		return failed(err, false)
	}
	def := cfg.DefaultBranch
	if def == "" {
		def = "default"
	}
	type branchTrace struct {
		Branch  string        `json:"branch"`
		Matched bool          `json:"matched"`
		Rules   []rules.Trace `json:"rules"`
	}
	var traces []branchTrace
	chosen := ""
	for _, b := range cfg.Branches {
		ok, t := rules.Evaluate(b.Condition, req.Ctx)
		traces = append(traces, branchTrace{Branch: b.Name, Matched: ok, Rules: t})
		if ok {
			chosen = b.Name
			break
		}
	}
	matched := chosen != ""
	if !matched {
		chosen = def
	}
	return &Result{
		Status:   StatusCompleted,
		Outcome:  chosen,
		Request:  map[string]any{"branches": len(cfg.Branches), "default_branch": def},
		Response: map[string]any{"branch": chosen, "matched": matched},
		Trace:    traces,
	}
}

// ------------------------------------------------------------------ Approval

type ApprovalConfig struct {
	Title          string       `json:"title"`
	Instructions   string       `json:"instructions"`
	ApproverRoles  []string     `json:"approver_roles"`
	DisplayFields  []mapping.KV `json:"display_fields"` // key = label, value = expression
	RequireComment bool         `json:"require_comment"`
	TimeoutSeconds int          `json:"timeout_seconds"`
	// reject | approve | fail | timeout (follows the "timeout" transition)
	TimeoutAction string `json:"timeout_action"`
	// Escalation: after EscalateAfterSeconds still pending, the task is also
	// offered to EscalateRoles (e.g. a manager role). 0 = never.
	EscalateAfterSeconds int      `json:"escalate_after_seconds,omitempty"`
	EscalateRoles        []string `json:"escalate_roles,omitempty"`
}

type ApprovalExecutor struct{}

func (e *ApprovalExecutor) Type() string { return domain.StageApproval }
func (e *ApprovalExecutor) Describe() TypeInfo {
	return TypeInfo{Type: domain.StageApproval, Label: "Waiting for Approval", Description: "Pause until an authorized user approves or rejects",
		Outcomes: []string{domain.OutcomeApproved, domain.OutcomeRejected, domain.OutcomeTimeout}}
}

func (e *ApprovalExecutor) Execute(_ context.Context, req *Request) *Result {
	var cfg ApprovalConfig
	if err := decodeConfig(req.Stage, &cfg); err != nil {
		return failed(err, false)
	}
	r := mapping.NewResolver(req.Ctx)
	spec := &ApprovalSpec{
		Title:          r.String(firstNonEmpty(cfg.Title, req.Stage.Name), mapping.EscapeNone),
		Instructions:   r.String(cfg.Instructions, mapping.EscapeNone),
		ApproverRoles:  cfg.ApproverRoles,
		RequireComment: cfg.RequireComment,
		TimeoutAction:  firstNonEmpty(cfg.TimeoutAction, "reject"),
	}
	if len(spec.ApproverRoles) == 0 {
		spec.ApproverRoles = []string{domain.RoleApprover}
	}
	for _, f := range cfg.DisplayFields {
		if !f.IsEnabled() {
			continue
		}
		spec.Display = append(spec.Display, domain.DisplayField{Label: f.Key, Value: r.ResolveSource(f.Value)})
	}
	if cfg.TimeoutSeconds > 0 {
		spec.Timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	if cfg.EscalateAfterSeconds > 0 && len(cfg.EscalateRoles) > 0 {
		spec.EscalateAfter = time.Duration(cfg.EscalateAfterSeconds) * time.Second
		spec.EscalateRoles = cfg.EscalateRoles
	}
	res := &Result{Status: StatusWaitingApproval, Request: spec, Approval: spec, Missing: r.Missing}
	if req.MockResponse != nil {
		// test mode: simulate a decision
		res.Status = StatusCompleted
		res.Response = req.MockResponse
		res.Outcome = domain.OutcomeApproved
		if m, ok := req.MockResponse.(map[string]any); ok {
			if d, ok := m["decision"].(string); ok && d != "" {
				res.Outcome = d
			}
		}
	}
	return res
}

// ----------------------------------------------------------------- Automatic

type AutomaticConfig struct {
	// noop | map | set_status | webhook | delay | log | fail
	Action         string       `json:"action"`
	Mappings       []mapping.KV `json:"mappings"`
	BusinessStatus string       `json:"business_status"`
	Metadata       []mapping.KV `json:"metadata"`
	DelaySeconds   string       `json:"delay_seconds"` // template allowed
	Message        string       `json:"message"`
	Webhook        RESTConfig   `json:"webhook"`
}

type AutomaticExecutor struct{ rest *RESTExecutor }

func (e *AutomaticExecutor) Type() string { return domain.StageAutomatic }
func (e *AutomaticExecutor) Describe() TypeInfo {
	return TypeInfo{Type: domain.StageAutomatic, Label: "Automatic / System", Description: "Field mapping, status update, webhook, delay, log or fail",
		Outcomes: []string{domain.OutcomeSuccess, domain.OutcomeFailure}}
}

func (e *AutomaticExecutor) Execute(ctx context.Context, req *Request) *Result {
	var cfg AutomaticConfig
	if err := decodeConfig(req.Stage, &cfg); err != nil {
		return failed(err, false)
	}
	r := mapping.NewResolver(req.Ctx)
	action := strings.ToLower(firstNonEmpty(cfg.Action, "noop"))
	res := &Result{Status: StatusCompleted, Outcome: domain.OutcomeSuccess}
	switch action {
	case "noop", "start", "end":
		res.Response = map[string]any{"action": action}
	case "map":
		obj, err := r.BuildObject(cfg.Mappings)
		if err != nil {
			return failed(err, false)
		}
		res.Request = map[string]any{"mappings": len(cfg.Mappings)}
		res.Response = obj
		res.Output = cloneMap(obj) // mapped fields are directly available as output.*
	case "set_status":
		eff := &Effects{}
		if cfg.BusinessStatus != "" {
			s := r.String(cfg.BusinessStatus, mapping.EscapeNone)
			eff.BusinessStatus = &s
		}
		if len(cfg.Metadata) > 0 {
			md, err := r.BuildObject(cfg.Metadata)
			if err != nil {
				return failed(err, false)
			}
			eff.Metadata = md
		}
		res.Effects = eff
		res.Request = eff
		res.Response = map[string]any{"business_status": eff.BusinessStatus, "metadata": eff.Metadata}
	case "log":
		msg := r.String(cfg.Message, mapping.EscapeNone)
		res.Response = map[string]any{"message": msg}
	case "fail":
		msg := firstNonEmpty(r.String(cfg.Message, mapping.EscapeNone), "workflow failed by "+req.Stage.Key)
		res.Status, res.Outcome, res.Error = StatusFailed, domain.OutcomeFailure, msg
		res.Response = map[string]any{"message": msg}
	case "delay":
		secStr := strings.TrimSpace(mapping.Stringify(r.ResolveSource(cfg.DelaySeconds)))
		sec, err := strconv.ParseFloat(secStr, 64)
		if err != nil || sec < 0 {
			return failed(fmt.Errorf("invalid delay_seconds %q", secStr), false)
		}
		res.Request = map[string]any{"delay_seconds": sec}
		res.Response = map[string]any{"delayed_seconds": sec}
		if !req.DryRun && req.MockResponse == nil && sec > 0 {
			res.Status = StatusWaiting
			res.Wait = time.Duration(sec * float64(time.Second))
		}
	case "webhook":
		if e.rest == nil {
			return failed(errors.New("webhook executor unavailable"), false)
		}
		rh, err := buildREST(r, &cfg.Webhook)
		res.Request = maskHTTP(rh)
		if err != nil {
			return failed(err, false)
		}
		if rh.Method == "GET" && cfg.Webhook.Method == "" {
			rh.Method = "POST"
		}
		out := e.rest.do(ctx, req, rh, &cfg.Webhook, &Result{Request: maskHTTP(rh)})
		out.Missing = append(out.Missing, r.Missing...)
		return out
	default:
		return failed(fmt.Errorf("unknown automatic action %q", action), false)
	}
	res.Missing = r.Missing
	return res
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
