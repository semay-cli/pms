package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pms/internal/domain"
)

func TestOutboundBlocksPrivateAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()

	blocked := &http.Client{Transport: NewOutbound(true, nil, 0, 0, 0)}
	if _, err := blocked.Get(srv.URL); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("loopback must be refused, got %v", err)
	}
	allowed := &http.Client{Transport: NewOutbound(true, []string{"127.0.0.0/8"}, 0, 0, 0)}
	if resp, err := allowed.Get(srv.URL); err != nil || resp.StatusCode != 200 {
		t.Fatalf("allow-listed CIDR must pass: %v", err)
	}
	open := &http.Client{Transport: NewOutbound(false, nil, 0, 0, 0)}
	if _, err := open.Get(srv.URL); err != nil {
		t.Fatalf("BlockPrivate=false must allow loopback: %v", err)
	}
	// metadata is refused even when private addresses are allowed
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://169.254.169.254/latest/meta-data/", nil)
	if _, err := open.Do(req); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("metadata endpoint must be refused, got %v", err)
	}
}

func TestOutboundCircuitBreaker(t *testing.T) {
	var calls atomic.Int32
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if healthy.Load() {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(503)
	}))
	defer srv.Close()
	ob := NewOutbound(false, nil, 0, 3, 200*time.Millisecond)
	var opened, closed atomic.Int32
	ob.OnStateChange = func(_ string, open bool) {
		if open {
			opened.Add(1)
		} else {
			closed.Add(1)
		}
	}
	c := &http.Client{Transport: ob}
	for range 3 {
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if _, err := c.Get(srv.URL); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("4th call must fail fast, got %v", err)
	}
	if calls.Load() != 3 || opened.Load() != 1 {
		t.Fatalf("calls=%d opened=%d", calls.Load(), opened.Load())
	}
	time.Sleep(250 * time.Millisecond)
	healthy.Store(true)
	resp, err := c.Get(srv.URL) // half-open probe succeeds
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("probe: %v", err)
	}
	resp.Body.Close()
	if closed.Load() != 1 || len(ob.BreakerStates()) != 0 {
		t.Fatalf("breaker should be closed: closed=%d open=%v", closed.Load(), ob.BreakerStates())
	}
}

func TestOutboundBulkhead(t *testing.T) {
	var inFlight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		inFlight.Add(-1)
	}))
	defer srv.Close()
	c := &http.Client{Transport: NewOutbound(false, nil, 2, 0, 0)}
	done := make(chan struct{})
	for range 6 {
		go func() {
			if resp, err := c.Get(srv.URL); err == nil {
				resp.Body.Close()
			}
			done <- struct{}{}
		}()
	}
	for range 6 {
		<-done
	}
	if peak.Load() > 2 {
		t.Fatalf("at most 2 concurrent calls per host, saw %d", peak.Load())
	}
}

func TestMaskURL(t *testing.T) {
	got := maskURL("https://user:pw@api.test/v1?api_key=abcdefghijklmnop&page=2&access_token=xyz")
	for _, leak := range []string{"abcdefghijklmnop", "xyz", ":pw@"} {
		if strings.Contains(got, leak) {
			t.Errorf("leaked %q in %s", leak, got)
		}
	}
	if !strings.Contains(got, "page=2") {
		t.Errorf("ordinary params must stay: %s", got)
	}
}

func TestGuardInternalSQL(t *testing.T) {
	e := &DatabaseExecutor{deps: &Deps{EngineDB: &EngineDB{Host: "localhost", Port: 5432, Database: "pms", Schema: "pms"}}}
	same := &domain.Connection{Name: "lookup", Driver: "postgres", DSN: "host=localhost port=5432 dbname=pms search_path=mock_lookup"}
	if err := e.guardInternal(same, "SELECT * FROM customers WHERE id = {{order.id}}"); err != nil {
		t.Errorf("own schema in the same database must pass: %v", err)
	}
	for _, sql := range []string{"SELECT * FROM pms.orders", `select * from "pms" . variables`, "SET search_path TO pms", "select set_config('search_path','pms',false)"} {
		if err := e.guardInternal(same, sql); err == nil {
			t.Errorf("must refuse %q", sql)
		}
	}
	viaPath := &domain.Connection{Name: "x", Driver: "postgres", DSN: "host=localhost port=5432 dbname=pms search_path=pms"}
	if err := e.guardInternal(viaPath, "SELECT 1"); err == nil {
		t.Error("search_path including the engine schema must be refused")
	}
	other := &domain.Connection{Name: "erp", Driver: "postgres", DSN: "host=erp.internal port=5432 dbname=erp"}
	if err := e.guardInternal(other, "SELECT * FROM pms.anything"); err != nil {
		t.Errorf("other databases are not guarded: %v", err)
	}
	e.deps.AllowInternal = true
	if err := e.guardInternal(same, "SELECT * FROM pms.orders"); err != nil {
		t.Errorf("ALLOW_INTERNAL_SQL=true must allow: %v", err)
	}
}
