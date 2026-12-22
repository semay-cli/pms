package engine

import (
	"testing"

	"pms/internal/domain"
)

func TestNextStage(t *testing.T) {
	v := &domain.WorkflowVersion{Transitions: []domain.Transition{
		{FromStageKey: "decide", ToStageKey: "reject", Trigger: "reject"},
		{FromStageKey: "decide", ToStageKey: "auto", Trigger: "auto_approve"},
		{FromStageKey: "decide", ToStageKey: "fallback", Trigger: "success"},
		{FromStageKey: "call", ToStageKey: "next", Trigger: "success"},
		{FromStageKey: "call", ToStageKey: "handle_err", Trigger: "failure"},
		{FromStageKey: "approval", ToStageKey: "go", Trigger: "approved"},
		{FromStageKey: "any", ToStageKey: "catch_all", Trigger: "*"},
		{FromStageKey: "only_success", ToStageKey: "next", Trigger: "success"},
	}}
	cases := []struct {
		from, outcome, want string
		ok                  bool
	}{
		{"decide", "reject", "reject", true},
		{"decide", "auto_approve", "auto", true},
		{"decide", "manual_review", "fallback", true}, // non-negative falls back to success
		{"call", "success", "next", true},
		{"call", "failure", "handle_err", true},
		{"approval", "approved", "go", true},
		{"approval", "rejected", "", false}, // negative with no route → order fails
		{"any", "failure", "catch_all", true},
		{"any", "whatever", "catch_all", true},
		{"only_success", "failure", "", false}, // failure never follows a success edge
		{"only_success", "empty", "next", true},
		{"terminal", "success", "", false}, // no outgoing → order completes
	}
	for _, c := range cases {
		got, ok := NextStage(v, c.from, c.outcome)
		if got != c.want || ok != c.ok {
			t.Errorf("NextStage(%s, %s) = (%q, %v), want (%q, %v)", c.from, c.outcome, got, ok, c.want, c.ok)
		}
	}
}
