package engine

import (
	"encoding/json"
	"fmt"
	"regexp"

	"pms/internal/domain"
	"pms/internal/executor"
)

type Issue struct {
	Level    string `json:"level"` // error | warning
	StageKey string `json:"stage_key,omitempty"`
	Message  string `json:"message"`
}

var keyRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)

// Validate checks a version graph before publishing. Errors block publishing;
// warnings are informational.
func (e *Engine) Validate(v *domain.WorkflowVersion) []Issue {
	issues := []Issue{}
	add := func(level, stage, format string, args ...any) {
		issues = append(issues, Issue{Level: level, StageKey: stage, Message: fmt.Sprintf(format, args...)})
	}
	if len(v.Stages) == 0 {
		add("error", "", "workflow has no stages")
		return issues
	}
	keys := map[string]*domain.Stage{}
	for i := range v.Stages {
		s := &v.Stages[i]
		if !keyRe.MatchString(s.Key) {
			add("error", s.Key, "stage key %q must start with a letter and contain only letters, digits and _", s.Key)
		}
		if _, dup := keys[s.Key]; dup {
			add("error", s.Key, "duplicate stage key %q", s.Key)
		}
		keys[s.Key] = s
		if _, ok := e.Runner.Registry.Get(s.Type); !ok {
			add("error", s.Key, "unknown stage type %q", s.Type)
		}
		e.validateConfig(s, add)
		if !s.CanRetry() && s.RetryPolicy.MaxRetries > 0 {
			add("warning", s.Key, "stage is not retryable: its retry policy (max_retries=%d) is ignored", s.RetryPolicy.MaxRetries)
		}
	}
	if v.StartStageKey == "" {
		add("error", "", "no start stage selected")
	} else if keys[v.StartStageKey] == nil {
		add("error", "", "start stage %q does not exist", v.StartStageKey)
	}
	if c := v.Settings.CompensationStageKey; c != "" && keys[c] == nil {
		add("error", "", "compensation stage %q does not exist", c)
	}
	for _, t := range v.Transitions {
		if keys[t.FromStageKey] == nil {
			add("error", t.FromStageKey, "transition from unknown stage %q", t.FromStageKey)
		}
		if keys[t.ToStageKey] == nil {
			add("error", t.FromStageKey, "transition to unknown stage %q", t.ToStageKey)
		}
	}
	// decision branches without an edge
	for i := range v.Stages {
		s := &v.Stages[i]
		if s.Type != domain.StageDecision {
			continue
		}
		var cfg executor.DecisionConfig
		_ = json.Unmarshal(s.Config, &cfg)
		branches := []string{}
		for _, b := range cfg.Branches {
			branches = append(branches, b.Name)
		}
		branches = append(branches, firstNonEmpty(cfg.DefaultBranch, "default"))
		for _, b := range branches {
			if _, ok := NextStage(v, s.Key, b); !ok {
				add("warning", s.Key, "branch %q has no outgoing transition (order will complete there)", b)
			}
		}
	}
	// reachability
	if keys[v.StartStageKey] != nil {
		seen := map[string]bool{}
		var walk func(string)
		walk = func(k string) {
			if seen[k] {
				return
			}
			seen[k] = true
			for _, t := range v.Outgoing(k) {
				walk(t.ToStageKey)
			}
		}
		walk(v.StartStageKey)
		if c := v.Settings.CompensationStageKey; c != "" {
			walk(c)
		}
		for k := range keys {
			if !seen[k] {
				add("warning", k, "stage %q is not reachable from the start stage", k)
			}
		}
	}
	return issues
}

func (e *Engine) validateConfig(s *domain.Stage, add func(level, stage, format string, args ...any)) {
	switch s.Type {
	case domain.StageREST:
		var c executor.RESTConfig
		if err := json.Unmarshal(s.Config, &c); err != nil {
			add("error", s.Key, "invalid config: %v", err)
		} else if c.URL == "" {
			add("error", s.Key, "URL is required")
		}
	case domain.StageSOAP:
		var c executor.SOAPConfig
		if err := json.Unmarshal(s.Config, &c); err != nil {
			add("error", s.Key, "invalid config: %v", err)
		} else {
			if c.Endpoint == "" {
				add("error", s.Key, "endpoint is required")
			}
			if c.Envelope == "" {
				add("error", s.Key, "envelope template is required")
			}
		}
	case domain.StageDatabase:
		var c executor.DatabaseConfig
		if err := json.Unmarshal(s.Config, &c); err != nil {
			add("error", s.Key, "invalid config: %v", err)
		} else {
			if c.Connection == "" {
				add("error", s.Key, "connection is required")
			}
			if c.SQL == "" {
				add("error", s.Key, "SQL is required")
			}
		}
	case domain.StageDecision:
		var c executor.DecisionConfig
		if err := json.Unmarshal(s.Config, &c); err != nil {
			add("error", s.Key, "invalid config: %v", err)
		} else {
			seen := map[string]bool{}
			for _, b := range c.Branches {
				if b.Name == "" {
					add("error", s.Key, "every branch needs a name")
				}
				if seen[b.Name] {
					add("error", s.Key, "duplicate branch %q", b.Name)
				}
				seen[b.Name] = true
			}
		}
	case domain.StageApproval:
		var c executor.ApprovalConfig
		if err := json.Unmarshal(s.Config, &c); err != nil {
			add("error", s.Key, "invalid config: %v", err)
		} else {
			if c.EscalateAfterSeconds > 0 && len(c.EscalateRoles) == 0 {
				add("error", s.Key, "escalation needs at least one escalation role")
			}
			if c.EscalateAfterSeconds < 0 || c.TimeoutSeconds < 0 {
				add("error", s.Key, "timeouts must not be negative")
			}
			if c.EscalateAfterSeconds > 0 && c.TimeoutSeconds > 0 && c.EscalateAfterSeconds >= c.TimeoutSeconds {
				add("warning", s.Key, "escalation (%ds) happens at or after the timeout (%ds), so it never takes effect", c.EscalateAfterSeconds, c.TimeoutSeconds)
			}
		}
	}
}
