// Thin fetch wrapper. The auth layer registers a token provider; when
// Keycloak is disabled no Authorization header is sent and the backend
// injects its dev principal.
import type {
  ApprovalTask, Channel, Connection, Issue, Order, OrderEvent, Principal, StageExecution, StageRef, StageTypeInfo,
  TestResult, Variable, VersionRevision, Workflow, WorkflowVersion, MonitoringOverview, MonitoringSettings, LogLine,
  BulkRequest, BulkResult, AuditEntry, Webhook, WebhookDelivery, ReadyStatus,
} from './types'

const BASE = (import.meta.env.VITE_API_URL as string | undefined)?.replace(/\/$/, '') ?? ''

let tokenProvider: (() => Promise<string | null>) | null = null
export function setTokenProvider(fn: (() => Promise<string | null>) | null) {
  tokenProvider = fn
}

export class ApiError extends Error {
  status: number
  body: any
  constructor(status: number, message: string, body: any) {
    super(message)
    this.status = status
    this.body = body
  }
}

async function request<T>(method: string, path: string, body?: unknown, headers: Record<string, string> = {}): Promise<T> {
  const h: Record<string, string> = { Accept: 'application/json', ...headers }
  if (body !== undefined) h['Content-Type'] = 'application/json'
  const token = tokenProvider ? await tokenProvider() : null
  if (token) h['Authorization'] = `Bearer ${token}`
  const res = await fetch(`${BASE}/api/v1${path}`, { method, headers: h, body: body === undefined ? undefined : JSON.stringify(body) })
  if (res.status === 204) return undefined as T
  const text = await res.text()
  let data: any = text
  try {
    data = text ? JSON.parse(text) : undefined
  } catch {
    /* plain text */
  }
  if (!res.ok) throw new ApiError(res.status, (data && data.error) || res.statusText, data)
  return data as T
}

const get = <T>(p: string) => request<T>('GET', p)
const post = <T>(p: string, b?: unknown, h?: Record<string, string>) => request<T>('POST', p, b ?? {}, h)
const put = <T>(p: string, b: unknown) => request<T>('PUT', p, b)
const del = <T>(p: string) => request<T>('DELETE', p)

export interface PublicConfig {
  keycloak_enabled: boolean
  keycloak: { url: string; realm: string; client_id: string }
  broker: string
  app_env: string
  roles: string[]
  /** roles that may use this UI when Keycloak is enabled */
  ui_allowed_roles?: string[]
  /** form = in-app sign-in page (default); redirect = Keycloak's login page */
  login_mode?: 'form' | 'redirect'
  /** Swagger UI and the spec are served (API_DOCS_ENABLED; off in production by default) */
  api_docs?: boolean
}

export const api = {
  config: () => fetch(`${BASE}/api/v1/config`).then((r) => r.json() as Promise<PublicConfig>),
  me: () => get<{ principal: Principal; auth_enabled: boolean }>('/me'),
  stageTypes: () => get<{ types: StageTypeInfo[]; operators: string[]; filters: string[]; functions: string[]; automatic_actions: string[] }>('/stage-types'),
  stats: () => get<{ by_status: Record<string, number>; by_channel: Record<string, number>; pending_approvals: number; workflows: number; last_24h: number }>('/stats'),

  workflows: () => get<Workflow[]>('/workflows'),
  workflow: (id: string) => get<Workflow>(`/workflows/${id}`),
  createWorkflow: (b: { key: string; name: string; description: string; tags?: string[] }) => post<Workflow>('/workflows', b),
  updateWorkflow: (id: string, b: { name: string; description: string; tags?: string[] }) => put<Workflow>(`/workflows/${id}`, b),
  deleteWorkflow: (id: string) => del<void>(`/workflows/${id}`),
  importWorkflow: (doc: unknown) => post<{ workflow: Workflow; version: WorkflowVersion; issues: Issue[] }>('/workflows/import', doc),
  versions: (wfId: string) => get<WorkflowVersion[]>(`/workflows/${wfId}/versions`),
  createVersion: (wfId: string, fromVersionId?: string) => post<WorkflowVersion>(`/workflows/${wfId}/versions`, { from_version_id: fromVersionId }),
  version: (id: string) => get<WorkflowVersion>(`/versions/${id}`),
  saveVersion: (id: string, v: Partial<WorkflowVersion>) => put<{ version: WorkflowVersion; issues: Issue[] }>(`/versions/${id}`, v),
  /** edit a published/archived version in place (no draft); running orders use it from their next stage */
  saveVersionLive: (id: string, v: Partial<WorkflowVersion>, expectedRevision: number, note: string) =>
    put<{ version: WorkflowVersion; issues: Issue[]; active_orders: number }>(`/versions/${id}/live`, { ...v, expected_revision: expectedRevision, note }),
  versionRevisions: (id: string) => get<VersionRevision[]>(`/versions/${id}/revisions`),
  versionRevision: (id: string, rev: number) => get<VersionRevision>(`/versions/${id}/revisions/${rev}`),
  validateVersion: (id: string) => post<{ issues: Issue[] }>(`/versions/${id}/validate`),
  publishVersion: (id: string) => post<{ version: WorkflowVersion; issues: Issue[] }>(`/versions/${id}/publish`),
  archiveVersion: (id: string) => post<void>(`/versions/${id}/archive`),
  restoreVersion: (id: string) => post<{ status: string; version: WorkflowVersion }>(`/versions/${id}/restore`),
  deleteVersion: (id: string) => del<void>(`/versions/${id}`),
  exportVersion: (id: string) => get<unknown>(`/versions/${id}/export`),
  testStage: (b: unknown) => post<TestResult>('/stages/test', b),

  /** The UI identifies itself as channel "web" unless another channel is chosen. */
  initiate: (b: { workflow_key: string; version?: number; payload: unknown; external_ref?: string; allow_draft?: boolean; metadata?: unknown; channel?: string }, idempotencyKey?: string) =>
    post<{ order_id: string; reference: string; status: string; channel: string }>('/orders/initiate', { channel: 'web', ...b }, idempotencyKey ? { 'Idempotency-Key': idempotencyKey } : undefined),
  orders: (q: { status?: string; workflow?: string; channel?: string; q?: string; failed_stage?: string; stalled_minutes?: number; limit?: number; offset?: number }) => {
    const p = new URLSearchParams()
    Object.entries(q).forEach(([k, v]) => v !== undefined && v !== '' && p.set(k, String(v)))
    return get<{ items: Order[]; total: number }>(`/orders?${p}`)
  },
  order: (id: string) => get<{ order: Order; current_stage?: StageRef; failed_stage?: StageRef; history: any[]; approvals: ApprovalTask[] }>(`/orders/${id}`),
  executions: (id: string) => get<StageExecution[]>(`/orders/${id}/executions`),
  events: (id: string) => get<OrderEvent[]>(`/orders/${id}/events`),
  retry: (id: string, b: { stage_key?: string; payload_overrides?: unknown; force?: boolean }) => post<unknown>(`/orders/${id}/retry`, b),
  cancel: (id: string, b: { reason: string; compensate: boolean }) => post<unknown>(`/orders/${id}/cancel`, b),
  skip: (id: string, b: { stage_key?: string; outcome?: string; output?: unknown; reason?: string }) => post<unknown>(`/orders/${id}/skip`, b),
  resume: (id: string) => post<unknown>(`/orders/${id}/resume`),

  approvals: (status = 'pending', mine = false) => get<ApprovalTask[]>(`/approvals?status=${status}&mine=${mine}`),
  decide: (id: string, decision: 'approve' | 'reject', comment: string) => post<ApprovalTask>(`/approvals/${id}/decision`, { decision, comment }),

  connections: () => get<Connection[]>('/connections'),
  connectionNames: () => get<{ name: string; driver: string; read_only: boolean; description: string }[]>('/connections/names'),
  saveConnection: (c: Partial<Connection>) => (c.id ? put<Connection>(`/connections/${c.id}`, c) : post<Connection>('/connections', c)),
  deleteConnection: (id: string) => del<void>(`/connections/${id}`),
  testConnection: (id: string) => post<{ ok: boolean; error?: string }>(`/connections/${id}/test`),
  channels: () => get<{ items: Channel[]; default_channel: string; channel_required: boolean }>('/channels'),
  saveChannel: (c: Partial<Channel>, isNew: boolean) => (isNew ? post<Channel>('/channels', c) : put<Channel>(`/channels/${c.key}`, c)),
  deleteChannel: (key: string) => del<void>(`/channels/${key}`),
  variables: () => get<Variable[]>('/variables'),
  saveVariable: (v: Partial<Variable>) => (v.id ? put<Variable>(`/variables/${v.id}`, v) : post<Variable>('/variables', v)),
  deleteVariable: (id: string) => del<void>(`/variables/${id}`),

  brokerStats: () => get<Record<string, any>>('/admin/broker'),
  ready: () => fetch(`${BASE}/api/v1/health/ready`).then((r) => r.json() as Promise<ReadyStatus>),
  bulkOrders: (b: BulkRequest) => post<BulkResult>('/orders/bulk', b),
  audit: (q: { actor?: string; q?: string; before?: number; limit?: number }) => {
    const p = new URLSearchParams()
    Object.entries(q).forEach(([k, v]) => v !== undefined && v !== '' && p.set(k, String(v)))
    return get<AuditEntry[]>(`/admin/audit?${p}`)
  },
  webhooks: () => get<Webhook[]>('/admin/webhooks'),
  saveWebhook: (w: Partial<Webhook> & { secret?: string }) => (w.id ? put<Webhook>(`/admin/webhooks/${w.id}`, w) : post<Webhook>('/admin/webhooks', w)),
  deleteWebhook: (id: string) => del<void>(`/admin/webhooks/${id}`),
  webhookDeliveries: (id: string, status = '') => get<WebhookDelivery[]>(`/admin/webhooks/${id}/deliveries?status=${status}`),
  testWebhook: (id: string) => post<{ ok: boolean; status_code: number; took_ms: number; error?: string }>(`/admin/webhooks/${id}/test`),
  redeliver: (deliveryId: number) => post<{ status: string }>(`/admin/webhook-deliveries/${deliveryId}/redeliver`),

  monitoringOverview: (range: string) => get<MonitoringOverview>(`/monitoring/overview?range=${encodeURIComponent(range)}`),
  monitoringLogs: (q: { range: string; level?: string; q?: string; before?: number; limit?: number }) => {
    const p = new URLSearchParams()
    Object.entries(q).forEach(([k, v]) => v !== undefined && v !== '' && p.set(k, String(v)))
    return get<{ items: LogLine[]; limit: number; store: string }>(`/monitoring/logs?${p}`)
  },
  monitoringSettings: () => get<MonitoringSettings>('/monitoring/settings'),
  saveMonitoringSettings: (b: { retention_hours: number; log_level: string }) => put<MonitoringSettings>('/monitoring/settings', b),
  pruneMonitoring: () => post<{ before: string; metrics_deleted: number; logs_deleted: number }>('/monitoring/prune', {}),
  dlq: () => get<{ message: any; reason: string }[]>('/admin/dlq'),
  replayDlq: () => post<{ replayed: number }>('/admin/dlq/replay', {}),
}
