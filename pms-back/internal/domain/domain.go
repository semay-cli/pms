// Package domain holds the plain data types shared by every layer: workflow
// definitions (graph of stages + transitions), runtime orders, executions,
// approval tasks and the broker message envelope. It has no dependencies on
// storage, HTTP or the broker.
package domain

import (
	"encoding/json"
	"slices"
	"time"
)

// ----------------------------------------------------------- status constants

const (
	OrderPending         = "PENDING"
	OrderRunning         = "RUNNING"
	OrderWaitingApproval = "WAITING_APPROVAL"
	OrderWaiting         = "WAITING" // paused by a delay stage
	OrderCompleted       = "COMPLETED"
	OrderFailed          = "FAILED"
	OrderCancelled       = "CANCELLED"

	ExecPending         = "PENDING"
	ExecRunning         = "RUNNING"
	ExecWaitingApproval = "WAITING_APPROVAL"
	ExecWaiting         = "WAITING"
	ExecCompleted       = "COMPLETED"
	ExecFailed          = "FAILED"
	ExecCancelled       = "CANCELLED"
	ExecSkipped         = "SKIPPED"
	ExecRetrying        = "RETRYING"

	VersionDraft     = "draft"
	VersionPublished = "published"
	VersionArchived  = "archived"
)

// Well known transition triggers (stage outcomes). Decision stages emit the
// name of the matched branch instead.
const (
	OutcomeSuccess  = "success"
	OutcomeFailure  = "failure"
	OutcomeApproved = "approved"
	OutcomeRejected = "rejected"
	OutcomeTimeout  = "timeout"
	OutcomeAny      = "*"
)

// Stage types shipped with the engine. New executors register their own type.
const (
	StageREST      = "rest"
	StageSOAP      = "soap"
	StageDatabase  = "database"
	StageDecision  = "decision"
	StageApproval  = "approval"
	StageAutomatic = "automatic"
)

// IsTerminal reports whether an order status is final.
func IsTerminal(status string) bool {
	return status == OrderCompleted || status == OrderFailed || status == OrderCancelled
}

// --------------------------------------------------------------- definitions

type Workflow struct {
	ID          string    `json:"id"`
	Key         string    `json:"key"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Tags        []string  `json:"tags"`
	CreatedBy   string    `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	// Read-model helpers
	LatestVersion    int    `json:"latest_version"`
	PublishedVersion int    `json:"published_version"`
	DraftVersionID   string `json:"draft_version_id,omitempty"`
}

type WorkflowVersion struct {
	ID            string          `json:"id"`
	WorkflowID    string          `json:"workflow_id"`
	WorkflowKey   string          `json:"workflow_key,omitempty"`
	Version       int             `json:"version"`
	Status        string          `json:"status"`
	StartStageKey string          `json:"start_stage_key"`
	Settings      VersionSettings `json:"settings"`
	Changelog     string          `json:"changelog"`
	CreatedBy     string          `json:"created_by"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	PublishedBy   *string         `json:"published_by,omitempty"`
	PublishedAt   *time.Time      `json:"published_at,omitempty"`
	// Revision counts live edits of a published version (1 = as published).
	Revision int        `json:"revision"`
	EditedBy *string    `json:"edited_by,omitempty"`
	EditedAt *time.Time `json:"edited_at,omitempty"`
	// ActiveOrders is filled by the API (orders on this version that have not finished).
	ActiveOrders *int         `json:"active_orders,omitempty"`
	Stages       []Stage      `json:"stages"`
	Transitions  []Transition `json:"transitions"`
}

// VersionRevision is a snapshot of a published version's definition taken
// before a live edit replaced it.
type VersionRevision struct {
	ID         string           `json:"id"`
	VersionID  string           `json:"version_id"`
	Revision   int              `json:"revision"`
	ReplacedBy string           `json:"replaced_by"`
	Note       string           `json:"note"`
	ReplacedAt time.Time        `json:"replaced_at"`
	Definition *WorkflowVersion `json:"definition,omitempty"`
}

type VersionSettings struct {
	// Example initial payload used by the UI variable picker and test runs.
	SamplePayload json.RawMessage `json:"sample_payload,omitempty"`
	// Stage executed (with its downstream chain) when an order is cancelled
	// with compensate=true.
	CompensationStageKey string `json:"compensation_stage_key,omitempty"`
	// Safety valve against infinite loops in cyclic graphs.
	MaxSteps int `json:"max_steps,omitempty"`
	// Optional list of payload fields that must be present at initiation.
	RequiredFields []string `json:"required_fields,omitempty"`
	// Free-form UI state (viewport etc.)
	UI json.RawMessage `json:"ui,omitempty"`
}

type RetryPolicy struct {
	MaxRetries        int     `json:"max_retries"`
	BackoffMS         int     `json:"backoff_ms"`
	BackoffMultiplier float64 `json:"backoff_multiplier"`
	MaxBackoffMS      int     `json:"max_backoff_ms"`
	// By default only transient errors (network, timeouts, 5xx, 429) are
	// retried; set to retry every failure.
	RetryAllErrors bool `json:"retry_all_errors"`
}

// Delay returns the wait before retry number n (1-based).
func (p RetryPolicy) Delay(n int) time.Duration {
	base := p.BackoffMS
	if base <= 0 {
		base = 1000
	}
	mult := p.BackoffMultiplier
	if mult < 1 {
		mult = 1
	}
	d := float64(base)
	for i := 1; i < n; i++ {
		d *= mult
	}
	if p.MaxBackoffMS > 0 && d > float64(p.MaxBackoffMS) {
		d = float64(p.MaxBackoffMS)
	}
	return time.Duration(d) * time.Millisecond
}

type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Mapping is either an input mapping (target variable name <- expression) or an
// output extractor (variable name <- JSONPath over the raw response).
type Mapping struct {
	Name         string          `json:"name"`
	Expression   string          `json:"expression"`
	DefaultValue json.RawMessage `json:"default_value,omitempty"`
}

type Stage struct {
	ID             string          `json:"id,omitempty"`
	Key            string          `json:"key"`
	Name           string          `json:"name"`
	Type           string          `json:"type"`
	Description    string          `json:"description"`
	Config         json.RawMessage `json:"config"`
	RetryPolicy    RetryPolicy     `json:"retry_policy"`
	TimeoutMS      int             `json:"timeout_ms"`
	Position       Position        `json:"position"`
	SampleResponse json.RawMessage `json:"sample_response,omitempty"`
	Inputs         []Mapping       `json:"inputs"`
	Outputs        []Mapping       `json:"outputs"`
	// Operator controls. nil means true (definitions written before these
	// flags existed keep their behaviour).
	//   Skippable=false: the stage cannot be skipped (POST /orders/:id/skip).
	//   Retryable=false: no automatic retries (retry_policy is ignored) and
	//   no manual retry/resume that would re-execute this stage.
	Skippable *bool `json:"skippable,omitempty"`
	Retryable *bool `json:"retryable,omitempty"`
}

// CanSkip reports whether operators may skip the stage.
func (s *Stage) CanSkip() bool { return s.Skippable == nil || *s.Skippable }

// CanRetry reports whether the stage may be re-executed (automatically or manually).
func (s *Stage) CanRetry() bool { return s.Retryable == nil || *s.Retryable }

// BoolPtr is a helper for optional flags.
func BoolPtr(b bool) *bool { return &b }

type Transition struct {
	ID           string `json:"id,omitempty"`
	FromStageKey string `json:"from_stage_key"`
	ToStageKey   string `json:"to_stage_key"`
	Trigger      string `json:"trigger"`
	Label        string `json:"label"`
	Priority     int    `json:"priority"`
}

// StageByKey finds a stage in the version graph.
func (v *WorkflowVersion) StageByKey(key string) *Stage {
	for i := range v.Stages {
		if v.Stages[i].Key == key {
			return &v.Stages[i]
		}
	}
	return nil
}

// Outgoing returns transitions leaving key ordered by priority.
func (v *WorkflowVersion) Outgoing(key string) []Transition {
	var out []Transition
	for _, t := range v.Transitions {
		if t.FromStageKey == key {
			out = append(out, t)
		}
	}
	// stable insertion sort by priority (lists are tiny)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Priority < out[j-1].Priority; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// ------------------------------------------------------------------- runtime

type Order struct {
	ID             string  `json:"id"`
	Reference      string  `json:"reference"`
	ExternalRef    *string `json:"external_ref,omitempty"`
	IdempotencyKey *string `json:"idempotency_key,omitempty"`
	// Channel the order was initiated from (web, mobile, partner, ...).
	Channel string `json:"channel"`
	// sha256 of the initiate request, to reject key reuse with another body.
	IdempotencyFingerprint *string         `json:"-"`
	WorkflowID             string          `json:"workflow_id"`
	VersionID              string          `json:"version_id"`
	WorkflowKey            string          `json:"workflow_key"`
	Version                int             `json:"version"`
	Status                 string          `json:"status"`
	BusinessStatus         string          `json:"business_status"`
	CurrentStageKey        string          `json:"current_stage_key"`
	FailedStageKey         string          `json:"failed_stage_key"`
	Payload                json.RawMessage `json:"payload"`
	Context                map[string]any  `json:"context,omitempty"`
	Metadata               map[string]any  `json:"metadata"`
	RunSeq                 int             `json:"run_seq"`
	StepCount              int             `json:"step_count"`
	Error                  string          `json:"error"`
	CancelReason           string          `json:"cancel_reason"`
	CancelledBy            string          `json:"cancelled_by"`
	CreatedBy              string          `json:"created_by"`
	CreatedAt              time.Time       `json:"created_at"`
	UpdatedAt              time.Time       `json:"updated_at"`
	CompletedAt            *time.Time      `json:"completed_at,omitempty"`
}

type StageExecution struct {
	ID              string `json:"id"`
	OrderID         string `json:"order_id"`
	StageKey        string `json:"stage_key"`
	StageName       string `json:"stage_name"`
	StageType       string `json:"stage_type"`
	Attempt         int    `json:"attempt"`
	RunSeq          int    `json:"run_seq"`
	VersionRevision *int   `json:"version_revision,omitempty"` // definition revision it ran with (live edits)
	// ClaimToken fences the worker that owns a running execution (never exposed).
	ClaimToken      string          `json:"-"`
	Status          string          `json:"status"`
	Outcome         string          `json:"outcome"`
	Input           json.RawMessage `json:"input,omitempty"`
	ResolvedRequest json.RawMessage `json:"resolved_request,omitempty"`
	RawResponse     json.RawMessage `json:"raw_response,omitempty"`
	Output          json.RawMessage `json:"output,omitempty"`
	Error           string          `json:"error"`
	IsCompensation  bool            `json:"is_compensation"`
	Actor           string          `json:"actor"`
	StartedAt       time.Time       `json:"started_at"`
	FinishedAt      *time.Time      `json:"finished_at,omitempty"`
	DurationMS      *int64          `json:"duration_ms,omitempty"`
}

type DisplayField struct {
	Label string `json:"label"`
	Value any    `json:"value"`
}

type ApprovalTask struct {
	ID             string         `json:"id"`
	OrderID        string         `json:"order_id"`
	OrderReference string         `json:"order_reference,omitempty"`
	WorkflowKey    string         `json:"workflow_key,omitempty"`
	ExecutionID    *string        `json:"execution_id,omitempty"`
	StageKey       string         `json:"stage_key"`
	StageName      string         `json:"stage_name"`
	RunSeq         int            `json:"run_seq"`
	Status         string         `json:"status"`
	ApproverRoles  []string       `json:"approver_roles"`
	Title          string         `json:"title"`
	Instructions   string         `json:"instructions"`
	Display        []DisplayField `json:"display"`
	RequireComment bool           `json:"require_comment"`
	Comment        string         `json:"comment"`
	DecidedBy      string         `json:"decided_by"`
	DecidedAt      *time.Time     `json:"decided_at,omitempty"`
	DueAt          *time.Time     `json:"due_at,omitempty"`
	EscalateAt     *time.Time     `json:"escalate_at,omitempty"`
	EscalateRoles  []string       `json:"escalate_roles,omitempty"`
	EscalatedAt    *time.Time     `json:"escalated_at,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
}

type OrderEvent struct {
	ID        int64           `json:"id"`
	OrderID   string          `json:"order_id"`
	Type      string          `json:"type"`
	StageKey  string          `json:"stage_key"`
	Message   string          `json:"message"`
	Actor     string          `json:"actor"`
	Data      json.RawMessage `json:"data,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

type Connection struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Driver      string    `json:"driver"`
	DSN         string    `json:"dsn,omitempty"`
	ReadOnly    bool      `json:"read_only"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Channel is a source of orders. Only enabled channels may initiate orders;
// AllowedWorkflows (empty = any) restricts which workflows it may start.
type Channel struct {
	ID               string    `json:"id"`
	Key              string    `json:"key"`
	Name             string    `json:"name"`
	Description      string    `json:"description"`
	Enabled          bool      `json:"enabled"`
	AllowedWorkflows []string  `json:"allowed_workflows"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Allows reports whether the channel may initiate workflowKey.
func (c *Channel) Allows(workflowKey string) bool {
	if len(c.AllowedWorkflows) == 0 {
		return true
	}
	for _, k := range c.AllowedWorkflows {
		if k == workflowKey || k == "*" {
			return true
		}
	}
	return false
}

type Variable struct {
	ID          string    `json:"id"`
	Key         string    `json:"key"`
	Value       string    `json:"value"`
	IsSecret    bool      `json:"is_secret"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ------------------------------------------------------------ broker message

const (
	MsgExecuteStage    = "stage.execute"
	MsgResumeStage     = "stage.resume"
	MsgApprovalTimeout = "approval.timeout"
)

// EngineMessage is the envelope exchanged through RabbitMQ.
type EngineMessage struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	OrderID      string          `json:"order_id"`
	StageKey     string          `json:"stage_key"`
	RunSeq       int             `json:"run_seq"`
	Attempt      int             `json:"attempt"`
	Compensation bool            `json:"compensation,omitempty"`
	TaskID       string          `json:"task_id,omitempty"`
	ExecutionID  string          `json:"execution_id,omitempty"`
	Outcome      string          `json:"outcome,omitempty"`
	Data         json.RawMessage `json:"data,omitempty"`
	// infrastructure redelivery counter (not stage retries)
	Redeliveries int       `json:"redeliveries,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// Principal is the authenticated caller (or the dev user when auth is off).
type Principal struct {
	Subject  string   `json:"sub"`
	Username string   `json:"username"`
	Email    string   `json:"email"`
	Name     string   `json:"name"`
	Roles    []string `json:"roles"`
	// Client is the OAuth client the token was issued to (azp): pms-ui for
	// people using the UI, pms-api or a partner client for integrating systems.
	Client string `json:"client,omitempty"`
}

const (
	RoleAdmin     = "workflow_admin"
	RoleApprover  = "approver"
	RoleOperator  = "operator"
	RoleAPIClient = "api_client"
)

func (p *Principal) HasRole(roles ...string) bool {
	if p == nil {
		return false
	}
	for _, have := range p.Roles {
		if have == RoleAdmin {
			return true
		}
		if slices.Contains(roles, have) {
			return true
		}
	}
	return false
}

func (p *Principal) Display() string {
	if p == nil {
		return "system"
	}
	if p.Username != "" {
		return p.Username
	}
	return p.Subject
}
