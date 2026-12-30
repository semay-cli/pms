// Shared API types (mirror of the Go domain package).

export type StageType = 'rest' | 'soap' | 'database' | 'decision' | 'approval' | 'automatic' | string

export interface Mapping {
  name: string
  expression: string
  default_value?: unknown
}

export interface RetryPolicy {
  max_retries: number
  backoff_ms: number
  backoff_multiplier: number
  max_backoff_ms: number
  retry_all_errors?: boolean
}

export interface Stage {
  id?: string
  key: string
  name: string
  type: StageType
  description: string
  config: Record<string, any>
  retry_policy: RetryPolicy
  timeout_ms: number
  position: { x: number; y: number }
  sample_response?: unknown
  inputs: Mapping[]
  outputs: Mapping[]
  /** false = operators cannot skip this stage (default true) */
  skippable?: boolean
  /** false = no automatic retries and no manual retry/resume of this stage (default true) */
  retryable?: boolean
}

export interface Transition {
  id?: string
  from_stage_key: string
  to_stage_key: string
  trigger: string
  label: string
  priority: number
}

export interface VersionSettings {
  sample_payload?: unknown
  compensation_stage_key?: string
  max_steps?: number
  required_fields?: string[]
  ui?: unknown
}

export interface WorkflowVersion {
  id: string
  workflow_id: string
  workflow_key: string
  version: number
  status: 'draft' | 'published' | 'archived'
  start_stage_key: string
  settings: VersionSettings
  changelog: string
  created_by: string
  created_at: string
  updated_at: string
  published_by?: string
  published_at?: string
  /** live edits of a published version: 1 = as published */
  revision: number
  edited_by?: string
  edited_at?: string
  /** unfinished orders running on this version (published/archived only) */
  active_orders?: number
  stages: Stage[]
  transitions: Transition[]
}

/** Snapshot of a published version's definition before a live edit replaced it. */
export interface VersionRevision {
  id: string
  version_id: string
  revision: number
  replaced_by: string
  note: string
  replaced_at: string
  definition?: Pick<WorkflowVersion, 'start_stage_key' | 'settings' | 'changelog' | 'stages' | 'transitions'>
}

export interface Workflow {
  id: string
  key: string
  name: string
  description: string
  tags: string[]
  created_by: string
  created_at: string
  updated_at: string
  latest_version: number
  published_version: number
  draft_version_id?: string
}

export interface Issue {
  level: 'error' | 'warning'
  stage_key?: string
  message: string
}

export type OrderStatus = 'PENDING' | 'RUNNING' | 'WAITING_APPROVAL' | 'WAITING' | 'COMPLETED' | 'FAILED' | 'CANCELLED'

export interface Order {
  id: string
  reference: string
  external_ref?: string
  channel: string
  workflow_id: string
  version_id: string
  workflow_key: string
  version: number
  status: OrderStatus
  business_status: string
  current_stage_key: string
  failed_stage_key: string
  payload: unknown
  context?: Record<string, any>
  metadata: Record<string, unknown>
  run_seq: number
  step_count: number
  error: string
  cancel_reason: string
  cancelled_by: string
  created_by: string
  created_at: string
  updated_at: string
  completed_at?: string
}

export interface StageExecution {
  id: string
  order_id: string
  stage_key: string
  stage_name: string
  stage_type: string
  attempt: number
  run_seq: number
  status: string
  outcome: string
  input?: unknown
  resolved_request?: unknown
  raw_response?: { body?: unknown; meta?: Record<string, unknown>; trace?: unknown; missing_variables?: string[] }
  output?: Record<string, unknown>
  error: string
  is_compensation: boolean
  actor: string
  started_at: string
  finished_at?: string
  duration_ms?: number
}

export interface DisplayField {
  label: string
  value: unknown
}

export interface ApprovalTask {
  id: string
  order_id: string
  order_reference: string
  workflow_key: string
  execution_id?: string
  stage_key: string
  stage_name: string
  status: 'pending' | 'approved' | 'rejected' | 'expired' | 'cancelled'
  approver_roles: string[]
  title: string
  instructions: string
  display: DisplayField[]
  require_comment: boolean
  comment: string
  decided_by: string
  decided_at?: string
  due_at?: string
  created_at: string
}

export interface OrderEvent {
  id: number
  order_id: string
  type: string
  stage_key: string
  message: string
  actor: string
  data?: unknown
  created_at: string
}

export interface Connection {
  id: string
  name: string
  driver: 'postgres' | 'mysql'
  dsn?: string
  read_only: boolean
  description: string
}

export interface Channel {
  id: string
  key: string
  name: string
  description: string
  enabled: boolean
  /** empty = any workflow */
  allowed_workflows: string[]
  created_at: string
  updated_at: string
}

export interface StageRef {
  key: string
  name: string
  type: string
  skippable: boolean
  retryable: boolean
}

export interface Variable {
  id: string
  key: string
  value: string
  is_secret: boolean
  description: string
}

export interface Principal {
  sub: string
  username: string
  email: string
  name: string
  roles: string[]
  /** OAuth client the token was issued to (pms-ui for the UI) */
  client?: string
}

export interface StageTypeInfo {
  type: string
  label: string
  description: string
  outcomes: string[]
}

export interface TestResult {
  status: 'completed' | 'failed' | 'waiting_approval' | 'waiting'
  outcome: string
  request?: unknown
  response?: unknown
  meta?: Record<string, unknown>
  output?: Record<string, unknown>
  error?: string
  retryable: boolean
  missing_variables?: string[]
  trace?: unknown
  approval?: unknown
  wait_ms?: number
  effects?: unknown
  input: Record<string, unknown>
  next_stage?: string
  context: Record<string, unknown>
}

export interface KV {
  key: string
  value: string
  enabled?: boolean
}

export interface Condition {
  type?: 'group' | 'rule'
  logic?: 'AND' | 'OR'
  not?: boolean
  conditions?: Condition[]
  left?: string
  operator?: string
  right?: string
  right_type?: 'value' | 'path'
}

// ---------------------------------------------------------------- monitoring

export interface MonitoringSeries {
  labels: Record<string, string>
  /** [unix ms, value]; null = no sample (gauges) */
  points: [number, number | null][]
}

export interface MonitoringOverview {
  from: string
  to: string
  step_seconds: number
  totals: Record<string, number>
  series: Record<string, MonitoringSeries[]>
  routes: { method: string; route: string; count: number; errors: number; client_errors: number; avg_ms: number; p95_ms: number; max_ms: number }[]
  stages: { workflow: string; stage: string; type: string; count: number; failed: number; avg_ms: number; p95_ms: number; max_ms: number }[]
  workflows: { workflow: string; events: Record<string, number> }[]
  errors?: Record<string, string>
  instances: string[]
}

export interface LogLine {
  id?: number
  ts: string
  level: string
  logger?: string
  message: string
  caller?: string
  instance?: string
  fields?: Record<string, unknown>
}

export interface TelemetryUsage {
  kind: string
  rows: number
  bytes: number
  oldest?: string
  external_retention?: boolean
  endpoint?: string
  error?: string
}

export interface MonitoringSettings {
  enabled: boolean
  retention_hours: number
  log_level: string
  stored: { retention_hours: number; log_level: string; updated_by?: string; updated_at: string; last_pruned_at?: string; last_pruned_rows: number }
  defaults: { retention_hours: number; log_level: string }
  flush_interval_seconds: number
  log_max_rows: number
  instance: string
  dropped_logs: number
  stores: { metrics?: TelemetryUsage; logs?: TelemetryUsage }
}

export type BulkAction = 'retry' | 'resume' | 'skip' | 'cancel'
export interface BulkRequest {
  action: BulkAction
  order_ids?: string[]
  filter?: { status?: string; workflow_key?: string; channel?: string; failed_stage_key?: string; stalled_minutes?: number }
  max?: number
  dry_run?: boolean
  reason?: string
  compensate?: boolean
  retry?: { stage_key?: string; force?: boolean }
  skip?: { outcome?: string; reason?: string }
}
export interface BulkResult {
  action: BulkAction
  matched: number
  dry_run?: boolean
  order_ids?: string[]
  succeeded?: number
  failed?: number
  summary?: string
  results?: { order_id: string; status?: string; error?: string }[]
}

export interface AuditEntry {
  id: number
  at: string
  actor: string
  roles: string[]
  method: string
  route: string
  path: string
  target?: Record<string, string>
  status: number
  request_id: string
  ip: string
}

export interface Webhook {
  id: string
  name: string
  url: string
  events: string[]
  has_secret: boolean
  enabled: boolean
  description: string
  created_at: string
  updated_at: string
}
export interface WebhookDelivery {
  id: number
  webhook_id: string
  event: string
  event_id: number
  payload: unknown
  status: 'pending' | 'delivered' | 'failed'
  attempts: number
  next_attempt_at: string
  last_status_code?: number
  last_error: string
  created_at: string
  delivered_at?: string
}

export interface ReadyStatus {
  status: 'ok' | 'unavailable'
  database: boolean
  broker?: boolean
  draining?: boolean
  outbox?: { pending: number; oldest_age_s?: number }
  breakers_open?: Record<string, string>
}
