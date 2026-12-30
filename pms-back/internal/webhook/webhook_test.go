package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"pms/internal/store"
)

func TestSendSignsAndVerifies(t *testing.T) {
	const secret = "0123456789abcdef-secret"
	var gotSig, gotEvent, gotID string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig, gotEvent, gotID = r.Header.Get("X-PMS-Signature"), r.Header.Get("X-PMS-Event"), r.Header.Get("X-PMS-Event-Id")
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	d := &Dispatcher{}
	code, err := d.Send(context.Background(), &store.Webhook{URL: srv.URL, Secret: secret},
		store.Delivery{ID: 7, Event: "order.completed", EventID: 42, Payload: json.RawMessage(`{"order_id":"o1"}`), CreatedAt: time.Now()})
	if err != nil || code != 204 {
		t.Fatalf("send: %d %v", code, err)
	}
	if gotEvent != "order.completed" || gotID != "42" {
		t.Fatalf("headers: event=%q id=%q", gotEvent, gotID)
	}
	if !Verify(secret, gotSig, body, time.Minute) {
		t.Fatalf("signature does not verify: %s", gotSig)
	}
	if Verify("other-secret-000000", gotSig, body, time.Minute) || Verify(secret, gotSig, append(body, ' '), time.Minute) {
		t.Fatal("wrong secret or modified body must not verify")
	}
	var env map[string]any
	_ = json.Unmarshal(body, &env)
	if env["event"] != "order.completed" || env["data"].(map[string]any)["order_id"] != "o1" {
		t.Fatalf("envelope: %s", body)
	}
}

func TestMatchesAndBackoff(t *testing.T) {
	w := store.Webhook{Events: []string{"order.*", "approval.requested"}}
	for ev, want := range map[string]bool{"order.completed": true, "approval.requested": true, "approval.escalated": false, "stage.failed": false} {
		if w.Matches(ev) != want {
			t.Errorf("%s: want %v", ev, want)
		}
	}
	if !(&store.Webhook{}).Matches("anything") {
		t.Error("no events = all")
	}
	if Backoff(1) != 30*time.Second || Backoff(3) != 2*time.Minute || Backoff(20) != time.Hour {
		t.Errorf("backoff: %v %v %v", Backoff(1), Backoff(3), Backoff(20))
	}
}
