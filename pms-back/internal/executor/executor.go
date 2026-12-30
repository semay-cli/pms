// Package executor contains the pluggable stage executors (REST, SOAP,
// Database, Decision, Approval, Automatic) and the Runner that wraps every
// execution with the generic steps: input mapping -> execute -> output
// extraction. Adding a new integration type means implementing Executor and
// calling Registry.Register; the engine, API and UI test-mode pick it up.
package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"pms/internal/domain"
	"pms/internal/mapping"
)

// Result statuses returned by executors.
const (
	StatusCompleted       = "completed"
	StatusFailed          = "failed"
	StatusWaitingApproval = "waiting_approval"
	StatusWaiting         = "waiting"
)

// Request is everything an executor needs to run one stage.
type Request struct {
	Stage *domain.Stage
	// Ctx is the full workflow context including the stage-local "input".
	Ctx map[string]any
	// DryRun resolves the request without performing side effects.
	DryRun bool
	// MockResponse, when set, replaces the real call (UI "paste a response").
	MockResponse any
	Timeout      time.Duration
}

// ApprovalSpec is produced by the approval executor; the engine turns it into
// an approval task.
type ApprovalSpec struct {
	Title          string                `json:"title"`
	Instructions   string                `json:"instructions"`
	ApproverRoles  []string              `json:"approver_roles"`
	Display        []domain.DisplayField `json:"display"`
	RequireComment bool                  `json:"require_comment"`
	Timeout        time.Duration         `json:"-"`
	TimeoutAction  string                `json:"timeout_action"`
	EscalateAfter  time.Duration         `json:"-"`
	EscalateRoles  []string              `json:"escalate_roles,omitempty"`
}

// Effects are side effects on the order applied by the engine.
type Effects struct {
	BusinessStatus *string        `json:"business_status,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

// Result of one execution.
type Result struct {
	Status    string         `json:"status"`
	Outcome   string         `json:"outcome"`
	Request   any            `json:"request,omitempty"`
	Response  any            `json:"response,omitempty"`
	Meta      map[string]any `json:"meta,omitempty"`
	Output    map[string]any `json:"output,omitempty"`
	Error     string         `json:"error,omitempty"`
	Retryable bool           `json:"retryable"`
	Missing   []string       `json:"missing_variables,omitempty"`
	Trace     any            `json:"trace,omitempty"`

	Approval *ApprovalSpec `json:"approval,omitempty"`
	Wait     time.Duration `json:"-"`
	WaitMS   int64         `json:"wait_ms,omitempty"`
	Effects  *Effects      `json:"effects,omitempty"`
}

func failed(err error, retryable bool) *Result {
	return &Result{Status: StatusFailed, Outcome: domain.OutcomeFailure, Error: err.Error(), Retryable: retryable}
}

// Executor executes one stage type.
type Executor interface {
	Type() string
	Execute(ctx context.Context, req *Request) *Result
}

// Describer optionally exposes metadata used by the UI palette.
type Describer interface {
	Describe() TypeInfo
}

type TypeInfo struct {
	Type        string   `json:"type"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Outcomes    []string `json:"outcomes"`
}

// Registry of executors keyed by stage type.
type Registry struct {
	mu    sync.RWMutex
	execs map[string]Executor
}

func NewRegistry() *Registry { return &Registry{execs: map[string]Executor{}} }

func (r *Registry) Register(e Executor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.execs[e.Type()] = e
}

func (r *Registry) Get(t string) (Executor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.execs[t]
	return e, ok
}

func (r *Registry) Types() []TypeInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []TypeInfo
	for t, e := range r.execs {
		info := TypeInfo{Type: t, Label: t}
		if d, ok := e.(Describer); ok {
			info = d.Describe()
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out
}

// Deps are shared services used by executors.
type Deps struct {
	HTTP           *http.Client
	Connections    ConnectionProvider
	DefaultTimeout time.Duration
	AllowInternal  bool
	// EngineDB identifies the engine's own database for the AllowInternal guard.
	EngineDB *EngineDB
}

// NewDefaultRegistry registers every built-in executor.
func NewDefaultRegistry(d *Deps) *Registry {
	r := NewRegistry()
	r.Register(&RESTExecutor{deps: d})
	r.Register(&SOAPExecutor{deps: d})
	r.Register(&DatabaseExecutor{deps: d, pools: map[string]*pooled{}})
	r.Register(&DecisionExecutor{})
	r.Register(&ApprovalExecutor{})
	r.Register(&AutomaticExecutor{rest: &RESTExecutor{deps: d}})
	return r
}

// ----------------------------------------------------------------- Runner

// Runner performs the generic part of every stage run.
type Runner struct {
	Registry *Registry
	Deps     *Deps
}

// Run resolves inputs, executes the stage and extracts outputs. ctxTree is not
// mutated; the stage-local "input" namespace is added on a shallow copy.
func (rn *Runner) Run(ctx context.Context, stage *domain.Stage, ctxTree map[string]any, dryRun bool, mock any) (*Result, map[string]any) {
	exec, ok := rn.Registry.Get(stage.Type)
	if !ok {
		return failed(fmt.Errorf("unknown stage type %q", stage.Type), false), nil
	}
	local := make(map[string]any, len(ctxTree)+1)
	for k, v := range ctxTree {
		local[k] = v
	}
	// 1. input mappings -> input.*
	r := mapping.NewResolver(local)
	inputs := map[string]any{}
	for _, m := range stage.Inputs {
		if strings.TrimSpace(m.Name) == "" {
			continue
		}
		v := r.ResolveSource(m.Expression)
		if v == nil && len(m.DefaultValue) > 0 {
			_ = json.Unmarshal(m.DefaultValue, &v)
		}
		_ = mapping.SetPath(inputs, m.Name, v)
	}
	local["input"] = inputs

	timeout := rn.Deps.DefaultTimeout
	if stage.TimeoutMS > 0 {
		timeout = time.Duration(stage.TimeoutMS) * time.Millisecond
	}
	cctx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		cctx, cancel = context.WithTimeout(ctx, timeout+2*time.Second)
		defer cancel()
	}

	// 2. execute
	res := safeExecute(cctx, exec, &Request{Stage: stage, Ctx: local, DryRun: dryRun, MockResponse: mock, Timeout: timeout})
	res.Missing = dedupe(append(r.Missing, res.Missing...))
	if res.Wait > 0 {
		res.WaitMS = res.Wait.Milliseconds()
	}

	// 3. output extractors (on completed stages, and on failed ones so
	// error payloads can be inspected / routed)
	if res.Response != nil && (res.Status == StatusCompleted || res.Status == StatusFailed) && !(dryRun && mock == nil) {
		out := map[string]any{}
		extractCtx := make(map[string]any, len(local)+1)
		for k, v := range local {
			extractCtx[k] = v
		}
		extractCtx["response"] = res.Response
		extractCtx["meta_response"] = res.Meta
		for _, m := range stage.Outputs {
			if strings.TrimSpace(m.Name) == "" {
				continue
			}
			v, found := mapping.Extract(res.Response, extractCtx, m.Expression, m.DefaultValue)
			if !found && v == nil {
				res.Missing = append(res.Missing, "output:"+m.Name+" <- "+m.Expression)
			}
			_ = mapping.SetPath(out, m.Name, v)
		}
		if res.Output == nil {
			res.Output = out
		} else {
			for k, v := range out {
				res.Output[k] = v
			}
		}
	}
	if res.Output == nil {
		res.Output = map[string]any{}
	}
	return res, inputs
}

func safeExecute(ctx context.Context, e Executor, req *Request) (res *Result) {
	defer func() {
		if p := recover(); p != nil {
			res = failed(fmt.Errorf("executor panic: %v", p), false)
		}
	}()
	res = e.Execute(ctx, req)
	if res == nil {
		res = failed(fmt.Errorf("executor returned no result"), false)
	}
	if res.Outcome == "" && (res.Status == StatusCompleted || res.Status == StatusFailed) {
		if res.Status == StatusFailed {
			res.Outcome = domain.OutcomeFailure
		} else {
			res.Outcome = domain.OutcomeSuccess
		}
	}
	return res
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// decodeConfig unmarshals stage.Config into cfg.
func decodeConfig(stage *domain.Stage, cfg any) error {
	if len(stage.Config) == 0 || string(stage.Config) == "null" {
		return nil
	}
	if err := json.Unmarshal(stage.Config, cfg); err != nil {
		return fmt.Errorf("invalid %s config: %w", stage.Type, err)
	}
	return nil
}

// EngineDB is where the engine's own tables live.
type EngineDB struct {
	Host     string
	Port     uint16
	Database string
	Schema   string
}
