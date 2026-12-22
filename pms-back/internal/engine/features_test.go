package engine

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"pms/internal/domain"
	"pms/internal/executor"
)

func TestStageFlagsDefaultToTrue(t *testing.T) {
	var s domain.Stage
	if err := json.Unmarshal([]byte(`{"key":"a","type":"rest"}`), &s); err != nil {
		t.Fatal(err)
	}
	if !s.CanSkip() || !s.CanRetry() {
		t.Fatalf("definitions without flags must stay skippable/retryable")
	}
	_ = json.Unmarshal([]byte(`{"key":"a","type":"rest","skippable":false,"retryable":false}`), &s)
	if s.CanSkip() || s.CanRetry() {
		t.Fatalf("explicit false flags not honoured")
	}
}

func TestChannelAllows(t *testing.T) {
	any := domain.Channel{Key: "web"}
	if !any.Allows("x") {
		t.Fatal("empty allow list must allow every workflow")
	}
	some := domain.Channel{Key: "partner", AllowedWorkflows: []string{"order_fulfillment"}}
	if !some.Allows("order_fulfillment") || some.Allows("inventory_restock") {
		t.Fatal("allow list not applied")
	}
}

func TestInitiateFingerprint(t *testing.T) {
	a := InitiateRequest{WorkflowKey: "wf", Payload: json.RawMessage(`{"b":1,"a":{"y":2,"x":1}}`), Metadata: map[string]any{"run": 1}}
	b := InitiateRequest{WorkflowKey: "wf", Payload: json.RawMessage(`{ "a":{"x":1,"y":2}, "b":1 }`), Metadata: map[string]any{"run": 2}}
	if initiateFingerprint(a) != initiateFingerprint(b) {
		t.Fatal("key order / whitespace / metadata must not change the fingerprint")
	}
	c := b
	c.Payload = json.RawMessage(`{"a":{"x":1,"y":2},"b":2}`)
	if initiateFingerprint(c) == initiateFingerprint(b) {
		t.Fatal("different payload must change the fingerprint")
	}
	d := b
	d.ExternalRef = "ERP-1"
	if initiateFingerprint(d) == initiateFingerprint(b) {
		t.Fatal("external_ref is part of the request identity")
	}
}

func TestValidateWarnsIgnoredRetryPolicy(t *testing.T) {
	e := New(nil, nil, &executor.Runner{Registry: executor.NewDefaultRegistry(&executor.Deps{HTTP: http.DefaultClient})})
	v := &domain.WorkflowVersion{StartStageKey: "a", Stages: []domain.Stage{{Key: "a", Name: "A", Type: "automatic",
		Config: json.RawMessage(`{"action":"noop"}`), Retryable: domain.BoolPtr(false), RetryPolicy: domain.RetryPolicy{MaxRetries: 3}}}}
	found := false
	for _, is := range e.Validate(v) {
		if is.Level == "warning" && strings.Contains(is.Message, "not retryable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a warning about the ignored retry policy, got %+v", e.Validate(v))
	}
}
