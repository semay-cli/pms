// Command fixtures drives fake users ("personas") through fake end-to-end
// flows ("scenarios") against a running PMS server, using only the public
// HTTP API — exactly like a real client, UI user or approver would.
//
//	go run ./cmd/fixtures personas              # who is who
//	go run ./cmd/fixtures list [-tag happy]     # available scenarios
//	go run ./cmd/fixtures seed                  # demo workflows + one order per scenario (once)
//	go run ./cmd/fixtures run [-tag happy] [names…]  # fresh orders, assert results, exit 1 on failure
//
// Data lives in data/personas.json and data/scenarios.json (embedded; use
// -personas / -scenarios to point at edited copies without rebuilding).
// Works with KEYCLOAK_ENABLED=false (X-Dev-User/X-Dev-Roles headers) and
// with Keycloak (password / client_credentials grants per persona).
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

//go:embed data/*.json
var dataFS embed.FS

// ------------------------------------------------------------------ data

type Persona struct {
	Username     string   `json:"username"`
	Name         string   `json:"name"`
	Roles        []string `json:"roles"`
	Password     string   `json:"password,omitempty"`
	ClientID     string   `json:"client_id,omitempty"`
	ClientSecret string   `json:"client_secret,omitempty"`
	Description  string   `json:"description"`
}

type Step struct {
	When string          `json:"when"` // order status to wait for
	Do   string          `json:"do"`   // approve | reject | cancel | retry | skip | resume
	As   string          `json:"as"`   // persona username
	Body json.RawMessage `json:"body,omitempty"`
	// ExpectError: the action must be refused with this HTTP status (e.g.
	// 409 when skipping a stage configured as not skippable).
	ExpectError int `json:"expect_error,omitempty"`
	// Repeat sends the action twice with the same Idempotency-Key and checks
	// that the second answer is a replay (header Idempotent-Replayed).
	Repeat bool `json:"repeat,omitempty"`
}

// oneOrMany accepts "X" or ["X","Y"].
type oneOrMany []string

func (o *oneOrMany) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*o = oneOrMany{s}
		return nil
	}
	var l []string
	if err := json.Unmarshal(b, &l); err != nil {
		return err
	}
	*o = l
	return nil
}

type Expect struct {
	Status         string    `json:"status"`
	BusinessStatus oneOrMany `json:"business_status,omitempty"`
	Path           []string  `json:"path,omitempty"`
	// Rejected: initiate itself must fail with this HTTP status (e.g. 422 for
	// a disabled channel); ErrorContains must appear in the error body.
	Rejected      int    `json:"rejected,omitempty"`
	ErrorContains string `json:"error_contains,omitempty"`
}

// Replay re-sends initiate with the same idempotency key right after the
// first call. Without a payload it must return the same order (HTTP 200,
// idempotent_replay); with a different payload it must fail with Status.
type Replay struct {
	Payload json.RawMessage `json:"payload,omitempty"`
	Status  int             `json:"status,omitempty"`
}

type Scenario struct {
	Name     string          `json:"name"`
	Workflow string          `json:"workflow"`
	Title    string          `json:"title"`
	Tags     []string        `json:"tags"`
	Actor    string          `json:"actor"`
	Channel  string          `json:"channel,omitempty"` // order channel (empty = server default)
	Payload  json.RawMessage `json:"payload"`
	Replay   *Replay         `json:"replay,omitempty"`
	Steps    []Step          `json:"steps,omitempty"`
	Expect   Expect          `json:"expect"`
	Timeout  int             `json:"timeout_s,omitempty"`
}

func loadJSON(override, embedded string, v any) error {
	var (
		b   []byte
		err error
	)
	if override != "" {
		b, err = os.ReadFile(override)
	} else {
		b, err = dataFS.ReadFile(embedded)
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", embedded, err)
	}
	return nil
}

// ------------------------------------------------------------------ main

type app struct {
	api, ui, mockREST, mockKey string
	personas                   map[string]Persona
	order                      []string // persona order for display
	scenarios                  []Scenario
	auth                       *authenticator
	verbose                    bool
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func usage() {
	fmt.Fprint(os.Stderr, `fixtures — fake users and flows for testing PMS end to end

usage: fixtures <command> [flags] [scenario names…]

commands:
  personas   list the fake users (roles, what they do, Keycloak passwords)
  list       list scenarios                     (-tag happy)
  seed       install demo workflows (POST /admin/seed) and create one order per
             scenario with stable keys — safe to re-run, nothing is duplicated
  run        run scenarios with fresh orders and assert the outcome; exit 1 on
             any failure (default: all except tag "inbox"; -tag, names)

common flags (env): -api (PMS_API_URL) -ui (PMS_UI_URL) -mock-rest (MOCK_REST_URL)
                    -personas FILE -scenarios FILE -v
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	a := &app{}
	fs.StringVar(&a.api, "api", env("PMS_API_URL", "http://localhost:8080"), "PMS backend base URL")
	fs.StringVar(&a.ui, "ui", env("PMS_UI_URL", "http://localhost:5173"), "PMS UI base URL (for links)")
	fs.StringVar(&a.mockREST, "mock-rest", env("MOCK_REST_URL", "http://localhost:9001"), "mock REST base URL (restock)")
	fs.StringVar(&a.mockKey, "mock-key", env("MOCK_API_KEY", "demo-key-123"), "mock REST API key")
	personasFile := fs.String("personas", "", "personas JSON (default: embedded data/personas.json)")
	scenariosFile := fs.String("scenarios", "", "scenarios JSON (default: embedded data/scenarios.json)")
	tag := fs.String("tag", "", "only scenarios with this tag")
	parallel := fs.Int("p", 4, "scenarios run in parallel")
	restock := fs.Bool("restock", true, "reset mock warehouse stock before seed/run")
	fs.BoolVar(&a.verbose, "v", false, "log every HTTP call")
	_ = fs.Parse(os.Args[2:])
	a.api = strings.TrimRight(a.api, "/")
	a.ui = strings.TrimRight(a.ui, "/")

	var pf struct {
		Personas []Persona `json:"personas"`
	}
	var sf struct {
		Scenarios []Scenario `json:"scenarios"`
	}
	if err := loadJSON(*personasFile, "data/personas.json", &pf); err != nil {
		fatal(err)
	}
	if err := loadJSON(*scenariosFile, "data/scenarios.json", &sf); err != nil {
		fatal(err)
	}
	a.personas = map[string]Persona{}
	for _, p := range pf.Personas {
		a.personas[p.Username] = p
		a.order = append(a.order, p.Username)
	}
	a.scenarios = sf.Scenarios
	if err := a.validate(); err != nil {
		fatal(err)
	}

	ctx := context.Background()
	switch cmd {
	case "personas":
		a.printPersonas()
	case "list":
		a.printScenarios(a.selectScenarios(*tag, fs.Args(), true))
	case "seed", "run":
		if err := a.connect(ctx); err != nil {
			fatal(err)
		}
		if *restock {
			if err := a.restock(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "warning: could not restock mock warehouse: %v\n", err)
			}
		}
		// install missing demo workflows/channels (idempotent; edits are kept)
		if err := a.seedWorkflows(ctx); err != nil {
			fatal(err)
		}
		list := a.selectScenarios(*tag, fs.Args(), cmd == "seed")
		if len(list) == 0 {
			fatal(errors.New("no scenario matches"))
		}
		if !a.runAll(ctx, list, cmd == "seed", *parallel) {
			os.Exit(1)
		}
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func (a *app) validate() error {
	seen := map[string]bool{}
	for _, s := range a.scenarios {
		if s.Name == "" || seen[s.Name] {
			return fmt.Errorf("scenario name %q empty or duplicated", s.Name)
		}
		seen[s.Name] = true
		if _, ok := a.personas[s.Actor]; !ok {
			return fmt.Errorf("scenario %s: unknown actor %q", s.Name, s.Actor)
		}
		for _, st := range s.Steps {
			if _, ok := a.personas[st.As]; !ok {
				return fmt.Errorf("scenario %s: unknown persona %q", s.Name, st.As)
			}
		}
	}
	return nil
}

func (a *app) selectScenarios(tag string, names []string, includeInbox bool) []Scenario {
	var out []Scenario
	for _, s := range a.scenarios {
		switch {
		case len(names) > 0:
			if !slices.Contains(names, s.Name) {
				continue
			}
		case tag != "":
			if !slices.Contains(s.Tags, tag) {
				continue
			}
		case !includeInbox && slices.Contains(s.Tags, "inbox"):
			continue
		}
		out = append(out, s)
	}
	return out
}

func (a *app) printPersonas() {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "USERNAME\tROLES\tKEYCLOAK LOGIN\tWHAT THEY DO")
	for _, u := range a.order {
		p := a.personas[u]
		login := p.Password
		if p.ClientID != "" {
			login = "client " + p.ClientID
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.Username, strings.Join(p.Roles, ","), login, p.Description)
	}
	_ = w.Flush()
	fmt.Println("\nAuth disabled: impersonate with  -H 'X-Dev-User: <username>' -H 'X-Dev-Roles: <roles>'")
}

func (a *app) printScenarios(list []Scenario) {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tWORKFLOW\tTAGS\tEXPECT\tWHAT HAPPENS")
	for _, s := range list {
		exp := s.Expect.Status
		if len(s.Expect.BusinessStatus) > 0 {
			exp += "/" + strings.Join(s.Expect.BusinessStatus, "|")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.Name, s.Workflow, strings.Join(s.Tags, ","), exp, s.Title)
	}
	_ = w.Flush()
}

// ------------------------------------------------------------------ HTTP

type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

func (a *app) call(ctx context.Context, as, method, path string, body any, out any) error {
	_, err := a.callH(ctx, as, method, path, body, out, nil)
	return err
}

// callH is call with extra request headers; it returns the response headers.
func (a *app) callH(ctx context.Context, as, method, path string, body any, out any, headers map[string]string) (http.Header, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.api+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if as != "" {
		if err := a.auth.apply(ctx, req, a.personas[as]); err != nil {
			return nil, fmt.Errorf("auth as %s: %w", as, err)
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if a.verbose {
		fmt.Fprintf(os.Stderr, "  %-12s %s %s → %d\n", as, method, path, res.StatusCode)
	}
	if res.StatusCode >= 300 {
		return res.Header, &apiError{Status: res.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	if out != nil {
		return res.Header, json.Unmarshal(b, out)
	}
	return res.Header, nil
}

func (a *app) connect(ctx context.Context) error {
	var cfg struct {
		KeycloakEnabled bool `json:"keycloak_enabled"`
		Keycloak        struct {
			URL      string `json:"url"`
			Realm    string `json:"realm"`
			ClientID string `json:"client_id"`
		} `json:"keycloak"`
	}
	if err := a.call(ctx, "", "GET", "/api/v1/config", nil, &cfg); err != nil {
		return fmt.Errorf("PMS backend not reachable at %s (is ./scripts/dev.sh running?): %w", a.api, err)
	}
	a.auth = &authenticator{enabled: cfg.KeycloakEnabled, tokens: map[string]token{}}
	if cfg.KeycloakEnabled {
		a.auth.tokenURL = fmt.Sprintf("%s/realms/%s/protocol/openid-connect/token", strings.TrimRight(cfg.Keycloak.URL, "/"), cfg.Keycloak.Realm)
		// personas log in through an integration client, not the admin UI
		// client (pms-ui only admits UI_ALLOWED_ROLES)
		a.auth.uiClient = firstNonEmptyEnv("FIXTURES_USER_CLIENT", "pms-portal")
		fmt.Println("auth: Keycloak — logging in as each persona")
	} else {
		fmt.Println("auth: disabled — impersonating personas with X-Dev-User / X-Dev-Roles")
	}
	return nil
}

func (a *app) restock(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(a.mockREST, "/")+"/api/admin/restock", nil)
	req.Header.Set("X-API-Key", a.mockKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		return &apiError{Status: res.StatusCode, Body: string(b)}
	}
	fmt.Println("mock warehouse restocked to baseline")
	return nil
}

func (a *app) seedWorkflows(ctx context.Context) error {
	var out struct {
		Workflows []string `json:"workflows"`
	}
	if err := a.call(ctx, "wendy.admin", "POST", "/api/v1/admin/seed", nil, &out); err != nil {
		return fmt.Errorf("seed workflows: %w", err)
	}
	fmt.Printf("demo workflows ready: %s\n", strings.Join(out.Workflows, ", "))
	return nil
}

// ------------------------------------------------------------------ auth

type token struct {
	value string
	exp   time.Time
}

type authenticator struct {
	enabled  bool
	tokenURL string
	uiClient string
	mu       sync.Mutex
	tokens   map[string]token
}

func (au *authenticator) apply(ctx context.Context, req *http.Request, p Persona) error {
	if !au.enabled {
		req.Header.Set("X-Dev-User", p.Username)
		req.Header.Set("X-Dev-Roles", strings.Join(p.Roles, ","))
		return nil
	}
	au.mu.Lock()
	defer au.mu.Unlock()
	if t, ok := au.tokens[p.Username]; ok && time.Now().Before(t.exp) {
		req.Header.Set("Authorization", "Bearer "+t.value)
		return nil
	}
	form := url.Values{}
	if p.ClientID != "" {
		form.Set("grant_type", "client_credentials")
		form.Set("client_id", p.ClientID)
		form.Set("client_secret", p.ClientSecret)
	} else {
		form.Set("grant_type", "password")
		form.Set("client_id", au.uiClient)
		form.Set("username", p.Username)
		form.Set("password", p.Password)
	}
	treq, _ := http.NewRequestWithContext(ctx, "POST", au.tokenURL, strings.NewReader(form.Encode()))
	treq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(treq)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error_description"`
	}
	_ = json.NewDecoder(res.Body).Decode(&tr)
	if tr.AccessToken == "" {
		return fmt.Errorf("keycloak login failed (%d %s) — is the user in the realm? see docs/FIXTURES.md", res.StatusCode, tr.Error)
	}
	t := token{value: tr.AccessToken, exp: time.Now().Add(time.Duration(tr.ExpiresIn-10) * time.Second)}
	au.tokens[p.Username] = t
	req.Header.Set("Authorization", "Bearer "+t.value)
	return nil
}

// ------------------------------------------------------------------ run

type order struct {
	ID             string `json:"id"`
	Reference      string `json:"reference"`
	Status         string `json:"status"`
	BusinessStatus string `json:"business_status"`
	RunSeq         int    `json:"run_seq"`
}

type orderDetail struct {
	Order   order `json:"order"`
	History []struct {
		StageKey string `json:"stage_key"`
	} `json:"history"`
}

type result struct {
	s        Scenario
	o        order
	replayed bool
	path     []string
	err      error
	took     time.Duration
}

var terminal = []string{"COMPLETED", "FAILED", "CANCELLED"}

func (a *app) runAll(ctx context.Context, list []Scenario, seed bool, parallel int) bool {
	runID := time.Now().Format("20060102-150405")
	if seed {
		fmt.Printf("seeding %d scenario orders (stable keys seed-<name>; existing ones are left alone)\n\n", len(list))
	} else {
		fmt.Printf("running %d scenarios (run %s)\n\n", len(list), runID)
	}
	results := make([]result, len(list))
	sem := make(chan struct{}, max(parallel, 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, s := range list {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			key := "test-" + s.Name + "-" + runID
			if seed {
				key = "seed-" + s.Name
			}
			start := time.Now()
			r := a.runOne(ctx, s, key, runID)
			r.took = time.Since(start)
			results[i] = r
			mu.Lock()
			fmt.Printf("  %s %-32s %s\n", mark(r), s.Name, short(r))
			mu.Unlock()
		})
	}
	wg.Wait()

	pass := 0
	fmt.Println()
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "RESULT\tSCENARIO\tORDER\tSTATUS\tTIME\tLINK")
	for _, r := range results {
		if r.err == nil {
			pass++
		}
		st := r.o.Status
		if r.o.BusinessStatus != "" {
			st += "/" + r.o.BusinessStatus
		}
		link := ""
		if r.o.ID != "" {
			link = a.ui + "/orders/" + r.o.ID
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", mark(r), r.s.Name, r.o.Reference, st, r.took.Round(100*time.Millisecond), link)
	}
	_ = w.Flush()
	for _, r := range results {
		if r.err != nil {
			fmt.Printf("\n✗ %s — %s\n    %v\n", r.s.Name, r.s.Title, r.err)
			if len(r.path) > 0 {
				fmt.Printf("    path: %s\n", strings.Join(r.path, " > "))
			}
		}
	}
	fmt.Printf("\n%d/%d passed\n", pass, len(results))
	return pass == len(results)
}

func mark(r result) string {
	switch {
	case r.err != nil:
		return "FAIL"
	case r.replayed:
		return "kept"
	default:
		return "ok  "
	}
}

func short(r result) string {
	if r.err != nil {
		return r.err.Error()
	}
	s := r.o.Reference + " " + r.o.Status
	if r.o.BusinessStatus != "" {
		s += "/" + r.o.BusinessStatus
	}
	if r.replayed {
		s += " (already seeded)"
	}
	return s
}

func (a *app) runOne(ctx context.Context, s Scenario, key, runID string) (r result) {
	r.s = s
	timeout := time.Duration(max(s.Timeout, 90)) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var init struct {
		ID        string `json:"order_id"`
		Reference string `json:"reference"`
		Status    string `json:"status"`
		Replayed  bool   `json:"idempotent_replay"`
	}
	body := map[string]any{"workflow_key": s.Workflow, "payload": s.Payload, "idempotency_key": key, "external_ref": key,
		"metadata": map[string]any{"fixture": s.Name, "fixture_run": runID, "scenario": s.Title}}
	if s.Channel != "" {
		body["channel"] = s.Channel
	}
	err := a.call(ctx, s.Actor, "POST", "/api/v1/orders/initiate", body, &init)
	if want := s.Expect.Rejected; want != 0 {
		var ae *apiError
		switch {
		case err == nil:
			r.err = fmt.Errorf("initiate was accepted (order %s), want HTTP %d", init.Reference, want)
		case !errors.As(err, &ae) || ae.Status != want:
			r.err = fmt.Errorf("initiate failed with %v, want HTTP %d", err, want)
		case s.Expect.ErrorContains != "" && !strings.Contains(ae.Body, s.Expect.ErrorContains):
			r.err = fmt.Errorf("error %q does not mention %q", ae.Body, s.Expect.ErrorContains)
		default:
			r.o = order{Reference: "—", Status: fmt.Sprintf("rejected %d", ae.Status)}
		}
		return r
	}
	if err != nil {
		r.err = fmt.Errorf("initiate as %s: %w", s.Actor, err)
		return r
	}
	r.o, r.replayed = order{ID: init.ID, Reference: init.Reference, Status: init.Status}, init.Replayed
	if rp := s.Replay; rp != nil && !r.replayed {
		again := maps.Clone(body)
		if len(rp.Payload) > 0 {
			again["payload"] = rp.Payload
		}
		var second struct {
			ID       string `json:"order_id"`
			Replayed bool   `json:"idempotent_replay"`
		}
		err := a.call(ctx, s.Actor, "POST", "/api/v1/orders/initiate", again, &second)
		var ae *apiError
		switch {
		case rp.Status != 0 && (!errors.As(err, &ae) || ae.Status != rp.Status):
			r.err = fmt.Errorf("re-initiate with the same key: got %v, want HTTP %d", err, rp.Status)
			return r
		case rp.Status == 0 && err != nil:
			r.err = fmt.Errorf("re-initiate with the same key: %w", err)
			return r
		case rp.Status == 0 && (second.ID != init.ID || !second.Replayed):
			r.err = fmt.Errorf("re-initiate with the same key created order %s (replay=%v), want the original %s", second.ID, second.Replayed, init.ID)
			return r
		}
	}

	for i, st := range s.Steps {
		o, err := a.waitFor(ctx, r.o.ID, st.When)
		r.o = o
		if err != nil {
			if r.replayed && slices.Contains(terminal, o.Status) {
				break // seeded earlier and already past this step
			}
			r.err = fmt.Errorf("step %d (%s): %w", i+1, st.Do, err)
			r.path = a.path(ctx, r.o.ID)
			return r
		}
		err = a.do(ctx, r.o, st)
		if st.ExpectError != 0 {
			var ae *apiError
			if err == nil || !errors.As(err, &ae) || ae.Status != st.ExpectError {
				r.err = fmt.Errorf("step %d: %s as %s: got %v, want HTTP %d", i+1, st.Do, st.As, err, st.ExpectError)
				r.path = a.path(ctx, r.o.ID)
				return r
			}
			continue
		}
		if err != nil {
			r.err = fmt.Errorf("step %d: %s as %s: %w", i+1, st.Do, st.As, err)
			return r
		}
	}

	o, err := a.waitFor(ctx, r.o.ID, s.Expect.Status)
	r.o = o
	r.path = a.path(ctx, o.ID)
	// compensation stages run after CANCELLED; give the path time to settle
	for deadline := time.Now().Add(15 * time.Second); err == nil && len(s.Expect.Path) > 0 &&
		!slices.Equal(r.path, s.Expect.Path) && time.Now().Before(deadline); {
		time.Sleep(300 * time.Millisecond)
		r.path = a.path(ctx, o.ID)
	}
	if err != nil {
		r.err = err
		return r
	}
	if bs := s.Expect.BusinessStatus; len(bs) > 0 && !slices.Contains(bs, o.BusinessStatus) {
		r.err = fmt.Errorf("business_status %q, want %s", o.BusinessStatus, strings.Join(bs, " or "))
		return r
	}
	if len(s.Expect.Path) > 0 && !slices.Equal(r.path, s.Expect.Path) {
		r.err = fmt.Errorf("unexpected path\n    want: %s", strings.Join(s.Expect.Path, " > "))
		return r
	}
	return r
}

// waitFor polls until the order reaches want. Reaching another terminal
// status first is an error, and so is sitting in WAITING_APPROVAL when that
// is not the target (no scenario step is going to decide it).
func (a *app) waitFor(ctx context.Context, id, want string) (order, error) {
	var last order
	var waitingSince time.Time
	for {
		var d orderDetail
		if err := a.call(ctx, "olivia.ops", "GET", "/api/v1/orders/"+id, nil, &d); err != nil {
			return last, err
		}
		last = d.Order
		if last.Status == want {
			return last, nil
		}
		if slices.Contains(terminal, last.Status) {
			return last, fmt.Errorf("order ended %s, want %s", last.Status, want)
		}
		if last.Status == "WAITING_APPROVAL" {
			if waitingSince.IsZero() {
				waitingSince = time.Now()
			} else if time.Since(waitingSince) > 3*time.Second {
				return last, fmt.Errorf("order is waiting for an approval nobody in the scenario gives, want %s", want)
			}
		} else {
			waitingSince = time.Time{}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("timed out in status %s waiting for %s (are the mocks and the worker running?)", last.Status, want)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// path returns executed stage keys in order, collapsing consecutive repeats
// (retry attempts).
func (a *app) path(ctx context.Context, id string) []string {
	var d orderDetail
	if err := a.call(context.WithoutCancel(ctx), "olivia.ops", "GET", "/api/v1/orders/"+id, nil, &d); err != nil {
		return nil
	}
	var p []string
	for _, h := range d.History {
		if len(p) == 0 || p[len(p)-1] != h.StageKey {
			p = append(p, h.StageKey)
		}
	}
	return p
}

func (a *app) do(ctx context.Context, o order, st Step) error {
	body := map[string]any{}
	if len(st.Body) > 0 {
		if err := json.Unmarshal(st.Body, &body); err != nil {
			return err
		}
	}
	switch st.Do {
	case "approve", "reject":
		var tasks []struct {
			ID string `json:"id"`
		}
		if err := a.call(ctx, st.As, "GET", "/api/v1/approvals?status=pending&order_id="+o.ID, nil, &tasks); err != nil {
			return err
		}
		if len(tasks) == 0 {
			return errors.New("no pending approval task")
		}
		body["decision"] = st.Do
		return a.send(ctx, st, "/api/v1/approvals/"+tasks[0].ID+"/decision", body)
	case "cancel", "retry", "skip", "resume":
		return a.send(ctx, st, "/api/v1/orders/"+o.ID+"/"+st.Do, body)
	}
	return fmt.Errorf("unknown action %q", st.Do)
}

// send POSTs an operation. With st.Repeat it is sent twice with the same
// Idempotency-Key: the second answer must be a replay of the first.
func (a *app) send(ctx context.Context, st Step, path string, body map[string]any) error {
	if !st.Repeat {
		return a.call(ctx, st.As, "POST", path, body, nil)
	}
	h := map[string]string{"Idempotency-Key": fmt.Sprintf("fx-%s-%d", st.Do, time.Now().UnixNano())}
	var first, second json.RawMessage
	if _, err := a.callH(ctx, st.As, "POST", path, body, &first, h); err != nil {
		return err
	}
	hdr, err := a.callH(ctx, st.As, "POST", path, body, &second, h)
	if err != nil {
		return fmt.Errorf("repeat with the same Idempotency-Key: %w", err)
	}
	if hdr.Get("Idempotent-Replayed") != "true" || !bytes.Equal(first, second) {
		return fmt.Errorf("repeat with the same Idempotency-Key was executed again (replayed=%q)", hdr.Get("Idempotent-Replayed"))
	}
	return nil
}

func firstNonEmptyEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
