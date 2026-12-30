import { useEffect, useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { AlertTriangle, ChevronDown, ChevronRight, Database, RefreshCw, Search, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import type { LogLine, MonitoringOverview, MonitoringSeries, MonitoringSettings } from '@/lib/types'
import { Badge, Button, Card, CardHeader, Empty, Field, Input, PageHeader, Select, Spinner, Switch } from '@/components/ui'
import { fmtNum, SERIES, STATUS, TimeChart, type ChartSeries } from '@/components/TimeChart'
import { cn, fmtAgo, fmtDate } from '@/lib/utils'

const RANGES = [
  { value: '15m', label: '15 min', hours: 0.25 },
  { value: '1h', label: '1 hour', hours: 1 },
  { value: '6h', label: '6 hours', hours: 6 },
  { value: '24h', label: '24 hours', hours: 24 },
  { value: '2d', label: '2 days', hours: 48 },
  { value: '7d', label: '7 days', hours: 168 },
  { value: '30d', label: '30 days', hours: 720 },
]

// Colors follow the entity, never the rank: fixed mappings for known names.
const STATUS_COLORS: Record<string, { color: string; label: string }> = {
  '2xx': { color: STATUS.good, label: '2xx ok' },
  '3xx': { color: SERIES[0], label: '3xx redirect' },
  '4xx': { color: STATUS.warning, label: '4xx client error' },
  '5xx': { color: STATUS.critical, label: '5xx server error' },
}
const RESULT_COLORS: Record<string, string> = { completed: STATUS.good, failed: STATUS.critical, waiting: SERIES[0], waiting_approval: SERIES[6], skipped: STATUS.neutral }
const EVENT_COLORS: Record<string, string> = {
  'order.initiated': SERIES[0], 'order.completed': STATUS.good, 'order.failed': STATUS.critical, 'order.cancelled': STATUS.neutral,
  'order.retried': SERIES[1], 'order.skipped': SERIES[6], 'order.resumed': SERIES[2],
}
const LEVEL_COLORS: Record<string, string> = { debug: STATUS.neutral, info: SERIES[0], warn: STATUS.warning, error: STATUS.critical, dpanic: STATUS.critical, panic: STATUS.critical, fatal: STATUS.critical }
const QUANTILE_COLORS: Record<string, string> = { p50: SERIES[0], p95: SERIES[1], p99: SERIES[6] }

function toChart(list: MonitoringSeries[] | undefined, key: string, color: (v: string, i: number) => string, label: (v: string) => string = (v) => v): ChartSeries[] {
  return (list ?? []).map((s, i) => ({ label: label(s.labels[key] ?? ''), color: color(s.labels[key] ?? '', i), points: s.points }))
}

const fmtBytes = (b?: number) => (b === undefined ? '–' : b > 1 << 30 ? `${(b / (1 << 30)).toFixed(1)} GB` : b > 1 << 20 ? `${(b / (1 << 20)).toFixed(1)} MB` : `${Math.ceil(b / 1024)} kB`)

export function Monitoring() {
  const [range, setRange] = useState(() => localStorage.getItem('pms.monitoring.range') || '1h')
  const [live, setLive] = useState(true)
  useEffect(() => localStorage.setItem('pms.monitoring.range', range), [range])

  const settings = useQuery({ queryKey: ['monitoring', 'settings'], queryFn: api.monitoringSettings, refetchInterval: 60000 })
  const ov = useQuery({
    queryKey: ['monitoring', 'overview', range],
    queryFn: () => api.monitoringOverview(range),
    refetchInterval: live ? 30000 : false,
    enabled: settings.data?.enabled !== false,
    placeholderData: (prev) => prev,
  })

  if (settings.data && !settings.data.enabled) {
    return (
      <div className="mx-auto max-w-6xl p-6">
        <PageHeader title="Monitoring" />
        <Card className="p-8"><Empty icon={<AlertTriangle className="h-6 w-6" />} title="Telemetry is disabled">Set <code>TELEMETRY_ENABLED=true</code> (the default) and restart the server.</Empty></Card>
      </div>
    )
  }
  const retention = settings.data?.retention_hours ?? 48
  const ranges = RANGES.filter((r) => r.hours <= Math.max(retention, 1) || r.value === range)
  const d = ov.data

  return (
    <div className="mx-auto max-w-7xl p-6">
      <PageHeader
        title="Monitoring"
        subtitle={<>Requests, stage executions, order events, runtime and logs of this deployment. Data is kept for <b>{retention < 48 ? `${retention} h` : `${+(retention / 24).toFixed(1)} days`}</b>, then deleted.</>}
        actions={
          <div className="flex items-center gap-3">
            <div className="flex rounded-md border border-slate-300 bg-white p-0.5" role="group" aria-label="Time range">
              {ranges.map((r) => (
                <button key={r.value} type="button" onClick={() => setRange(r.value)}
                  className={cn('rounded px-2.5 py-1 text-xs', range === r.value ? 'bg-slate-900 text-white' : 'text-slate-600 hover:bg-slate-100')}>
                  {r.label}
                </button>
              ))}
            </div>
            <Switch checked={live} onChange={setLive} label="Auto-refresh" />
            <Button variant="outline" size="sm" onClick={() => ov.refetch()} loading={ov.isFetching}><RefreshCw className="h-3.5 w-3.5" />Refresh</Button>
          </div>
        }
      />
      <HealthStrip />
      {ov.isError && <Card className="mb-4 border-rose-200 bg-rose-50 p-3 text-sm text-rose-700">Could not load telemetry: {(ov.error as Error).message}</Card>}
      {d?.errors && Object.keys(d.errors).length > 0 && (
        <Card className="mb-4 border-amber-200 bg-amber-50 p-3 text-xs text-amber-900">
          <div className="mb-1 flex items-center gap-1.5 font-medium"><AlertTriangle className="h-3.5 w-3.5" />Some panels could not be loaded</div>
          {Object.entries(d.errors).map(([k, v]) => <div key={k}><b>{k}</b>: {v}</div>)}
        </Card>
      )}
      {!d ? <div className="flex justify-center p-16"><Spinner /></div> : <Panels d={d} />}
      <LogsPanel range={range} live={live} />
      {settings.data && <SettingsPanel s={settings.data} />}
    </div>
  )
}

function Tile({ label, value, sub, tone }: { label: string; value: string; sub?: string; tone?: 'bad' | 'warn' }) {
  return (
    <Card className="p-3.5">
      <div className={cn('flex items-center gap-1 text-[11px] font-medium uppercase tracking-wide', tone === 'bad' ? 'text-rose-700' : tone === 'warn' ? 'text-amber-800' : 'text-slate-500')}>
        {tone && <AlertTriangle className="h-3 w-3 shrink-0" />}{label}
      </div>
      <div className="mt-1 text-2xl font-semibold tabular-nums text-slate-900">{value}</div>
      {sub && <div className="mt-0.5 text-xs text-slate-500">{sub}</div>}
    </Card>
  )
}

const pct = (a: number, b: number) => (b > 0 ? `${((a / b) * 100).toFixed(a / b < 0.1 ? 1 : 0)}%` : '0%')

function Panels({ d }: { d: MonitoringOverview }) {
  const t = d.totals
  const reqs = t.http_requests ?? 0
  const e5 = t.http_5xx ?? 0
  const runs = t.stage_runs ?? 0
  const failed = t.stage_failed ?? 0
  const stepLabel = d.step_seconds >= 3600 ? `${d.step_seconds / 3600} h` : `${d.step_seconds / 60} min`
  const instIdx = (v: string) => Math.max(0, d.instances.indexOf(v))
  const events = useMemo(() => (d.series.order_events ?? []).filter((s) => s.labels.event?.startsWith('order.')), [d])
  const gauge = (key: string) => toChart(d.series[key], 'instance', (v) => SERIES[instIdx(v) % SERIES.length])

  return (
    <>
      <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-8">
        <Tile label="API requests" value={fmtNum(reqs)} sub={`${fmtNum(t.http_4xx ?? 0)} client errors`} />
        <Tile label="Server errors" value={pct(e5, reqs)} sub={`${fmtNum(e5)} × 5xx`} tone={e5 > 0 ? 'bad' : undefined} />
        <Tile label="API p95" value={fmtNum(t.http_p95_ms, 'ms')} sub={`avg ${fmtNum(t.http_avg_ms, 'ms')}`} />
        <Tile label="Stage runs" value={fmtNum(runs)} sub={`${pct(failed, runs)} failed`} tone={failed > 0 ? 'warn' : undefined} />
        <Tile label="Stage p95" value={fmtNum(t.stage_p95_ms, 'ms')} sub={`avg ${fmtNum(t.stage_avg_ms, 'ms')}`} />
        <Tile label="Orders started" value={fmtNum(t['events.order.initiated'] ?? 0)} sub={`${fmtNum(t['events.order.completed'] ?? 0)} completed`} />
        <Tile label="Orders failed" value={fmtNum(t['events.order.failed'] ?? 0)} sub={`${fmtNum(t['events.order.cancelled'] ?? 0)} cancelled`} tone={(t['events.order.failed'] ?? 0) > 0 ? 'bad' : undefined} />
        <Tile label="Warn / error logs" value={`${fmtNum(t['logs.warn'] ?? 0)} / ${fmtNum((t['logs.error'] ?? 0) + (t['logs.dpanic'] ?? 0) + (t['logs.panic'] ?? 0) + (t['logs.fatal'] ?? 0))}`} sub="captured lines" />
      </div>

      <div className="mt-4 grid gap-3 lg:grid-cols-2">
        <TimeChart title={`API requests per ${stepLabel}`} kind="bar"
          series={toChart(d.series.http_requests, 'status', (v, i) => STATUS_COLORS[v]?.color ?? SERIES[i % 8], (v) => STATUS_COLORS[v]?.label ?? v)} />
        <TimeChart title="API latency" unit="ms" series={toChart(d.series.http_latency, 'quantile', (v) => QUANTILE_COLORS[v] ?? SERIES[0])} />
        <TimeChart title={`Stage executions per ${stepLabel}`} kind="bar" series={toChart(d.series.stage_runs, 'result', (v, i) => RESULT_COLORS[v] ?? SERIES[(i + 2) % 8], (v) => v.replace('_', ' '))} />
        <TimeChart title="Stage duration (executor time)" unit="ms" series={toChart(d.series.stage_latency, 'quantile', (v) => QUANTILE_COLORS[v] ?? SERIES[0])} />
        <TimeChart title={`Order lifecycle events per ${stepLabel}`} kind="bar" series={toChart(events, 'event', (v, i) => EVENT_COLORS[v] ?? SERIES[(i + 3) % 8], (v) => v.replace('order.', ''))} />
        <TimeChart title={`Log lines per ${stepLabel}`} kind="bar" series={toChart(d.series.logs, 'level', (v, i) => LEVEL_COLORS[v] ?? SERIES[i % 8])} />
      </div>

      <div className="mt-3 grid gap-3 md:grid-cols-3">
        <TimeChart title="Goroutines" series={gauge('go_goroutines')} empty="No samples yet" />
        <TimeChart title="Heap in use" unit="MB" series={gauge('go_heap_mb')} empty="No samples yet" />
        <TimeChart title="DB connections in use" series={gauge('db_conns_in_use')} empty="No samples yet" />
      </div>
      {d.instances.length > 1 && <div className="mt-1 text-[11px] text-slate-500">One line per server process: {d.instances.join(', ')}</div>}

      <div className="mt-4 grid gap-3 xl:grid-cols-2">
        <Card>
          <CardHeader title="API routes" subtitle="Busiest routes in this range" />
          <div className="max-h-[340px] overflow-auto">
            <table className="w-full text-xs">
              <thead className="sticky top-0 bg-slate-50 text-slate-500">
                <tr><th className="px-3 py-1.5 text-left font-medium">Route</th><th className="px-2 text-right font-medium">Calls</th><th className="px-2 text-right font-medium">4xx</th><th className="px-2 text-right font-medium">5xx</th><th className="px-2 text-right font-medium">avg ms</th><th className="px-2 text-right font-medium">p95 ms</th><th className="px-3 text-right font-medium">max ms</th></tr>
              </thead>
              <tbody>
                {d.routes.length === 0 && <tr><td colSpan={7} className="p-4 text-center text-slate-400">No requests in this range</td></tr>}
                {d.routes.slice(0, 50).map((r) => (
                  <tr key={r.method + r.route} className="border-t border-slate-100">
                    <td className="px-3 py-1.5"><span className="mr-1.5 inline-block w-11 font-mono text-[10px] text-slate-500">{r.method}</span><span className="font-mono">{r.route || '(no route)'}</span></td>
                    <td className="px-2 text-right tabular-nums">{fmtNum(r.count)}</td>
                    <td className="px-2 text-right tabular-nums text-slate-600">{r.client_errors || ''}</td>
                    <td className={cn('px-2 text-right tabular-nums', r.errors > 0 && 'font-semibold text-rose-700')}>{r.errors || ''}</td>
                    <td className="px-2 text-right tabular-nums">{fmtNum(r.avg_ms)}</td>
                    <td className="px-2 text-right tabular-nums">{fmtNum(r.p95_ms)}</td>
                    <td className="px-3 text-right tabular-nums text-slate-600">{fmtNum(r.max_ms)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
        <Card>
          <CardHeader title="Stages" subtitle="Most failures first, then busiest" />
          <div className="max-h-[340px] overflow-auto">
            <table className="w-full text-xs">
              <thead className="sticky top-0 bg-slate-50 text-slate-500">
                <tr><th className="px-3 py-1.5 text-left font-medium">Workflow / stage</th><th className="px-2 text-left font-medium">Type</th><th className="px-2 text-right font-medium">Runs</th><th className="px-2 text-right font-medium">Failed</th><th className="px-2 text-right font-medium">avg ms</th><th className="px-2 text-right font-medium">p95 ms</th><th className="px-3 text-right font-medium">max ms</th></tr>
              </thead>
              <tbody>
                {d.stages.length === 0 && <tr><td colSpan={7} className="p-4 text-center text-slate-400">No stage executions in this range</td></tr>}
                {d.stages.slice(0, 50).map((s) => (
                  <tr key={s.workflow + s.stage} className="border-t border-slate-100">
                    <td className="px-3 py-1.5"><span className="text-slate-500">{s.workflow}</span> / <span className="font-mono">{s.stage}</span></td>
                    <td className="px-2 text-slate-600">{s.type}</td>
                    <td className="px-2 text-right tabular-nums">{fmtNum(s.count)}</td>
                    <td className={cn('px-2 text-right tabular-nums', s.failed > 0 && 'font-semibold text-rose-700')}>{s.failed ? `${s.failed} (${pct(s.failed, s.count)})` : ''}</td>
                    <td className="px-2 text-right tabular-nums">{fmtNum(s.avg_ms)}</td>
                    <td className="px-2 text-right tabular-nums">{fmtNum(s.p95_ms)}</td>
                    <td className="px-3 text-right tabular-nums text-slate-600">{fmtNum(s.max_ms)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
      </div>

      {d.workflows.length > 0 && (
        <Card className="mt-3">
          <CardHeader title="Orders by workflow" subtitle="Lifecycle events in this range" />
          <div className="overflow-auto">
            <table className="w-full text-xs">
              <thead className="bg-slate-50 text-slate-500">
                <tr>{['Workflow', 'Started', 'Completed', 'Failed', 'Cancelled', 'Retried', 'Approvals'].map((h, i) => <th key={h} className={cn('px-3 py-1.5 font-medium', i ? 'text-right' : 'text-left')}>{h}</th>)}</tr>
              </thead>
              <tbody>
                {d.workflows.map((w) => (
                  <tr key={w.workflow} className="border-t border-slate-100">
                    <td className="px-3 py-1.5 font-mono">{w.workflow}</td>
                    {['order.initiated', 'order.completed', 'order.failed', 'order.cancelled', 'order.retried', 'approval.requested'].map((e) => (
                      <td key={e} className={cn('px-3 text-right tabular-nums', e === 'order.failed' && w.events[e] && 'font-semibold text-rose-700')}>{w.events[e] ?? ''}</td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
      )}
    </>
  )
}

// ------------------------------------------------------------------ logs

const LEVEL_TONE: Record<string, 'slate' | 'blue' | 'amber' | 'red'> = { debug: 'slate', info: 'blue', warn: 'amber', error: 'red', dpanic: 'red', panic: 'red', fatal: 'red' }

function LogsPanel({ range, live }: { range: string; live: boolean }) {
  const [level, setLevel] = useState('warn')
  const [text, setText] = useState('')
  const [q, setQ] = useState('')
  const [older, setOlder] = useState<LogLine[]>([])
  const [open, setOpen] = useState<Record<string, boolean>>({})
  useEffect(() => {
    const h = setTimeout(() => setQ(text.trim()), 350)
    return () => clearTimeout(h)
  }, [text])
  useEffect(() => setOlder([]), [range, level, q])
  const logs = useQuery({
    queryKey: ['monitoring', 'logs', range, level, q],
    queryFn: () => api.monitoringLogs({ range, level, q, limit: 100 }),
    refetchInterval: live && older.length === 0 ? 15000 : false,
    placeholderData: (prev) => prev,
  })
  const items = [...(logs.data?.items ?? []), ...older]
  const last = items[items.length - 1]
  const canPage = logs.data?.store === 'postgres' && last?.id && items.length >= 100
  const more = useMutation({
    mutationFn: () => api.monitoringLogs({ range, level, q, limit: 100, before: last!.id }),
    onSuccess: (r) => setOlder((o) => [...o, ...r.items]),
  })

  return (
    <Card className="mt-4">
      <CardHeader
        title="Logs"
        subtitle="Captured server log lines, newest first. Search matches the message and fields (order id, request id, stage…)."
        actions={
          <>
            <div className="relative">
              <Search className="pointer-events-none absolute left-2 top-2 h-3.5 w-3.5 text-slate-400" />
              <Input value={text} onChange={(e) => setText(e.target.value)} placeholder="Search…" className="h-8 w-56 pl-7 text-xs" />
            </div>
            <Select value={level} onChange={(e) => setLevel(e.target.value)} className="h-8 w-44 text-xs" aria-label="Minimum level">
              <option value="all">All levels</option>
              <option value="info">Info and up</option>
              <option value="warn">Warnings and up</option>
              <option value="error">Errors only</option>
            </Select>
          </>
        }
      />
      <div className="max-h-[520px] overflow-auto font-mono text-[11.5px]">
        {logs.isLoading && <div className="flex justify-center p-6"><Spinner /></div>}
        {!logs.isLoading && items.length === 0 && <div className="p-6 text-center font-sans text-xs text-slate-400">No log lines match in this range</div>}
        {items.map((l, i) => {
          const key = `${l.id ?? ''}-${l.ts}-${i}`
          const fields = Object.entries(l.fields ?? {})
          const brief = ['order_id', 'stage', 'error', 'status', 'route', 'path'].filter((k) => l.fields?.[k] !== undefined)
          return (
            <div key={key} className="border-t border-slate-100 first:border-t-0">
              <button type="button" onClick={() => setOpen((o) => ({ ...o, [key]: !o[key] }))} className="flex w-full items-start gap-2 px-3 py-1 text-left hover:bg-slate-50">
                {fields.length ? (open[key] ? <ChevronDown className="mt-0.5 h-3 w-3 shrink-0 text-slate-400" /> : <ChevronRight className="mt-0.5 h-3 w-3 shrink-0 text-slate-400" />) : <span className="w-3 shrink-0" />}
                <span className="shrink-0 text-slate-500" title={fmtDate(l.ts)}>{new Date(l.ts).toLocaleTimeString()}</span>
                <Badge tone={LEVEL_TONE[l.level] ?? 'slate'} className="shrink-0 font-sans uppercase">{l.level}</Badge>
                {l.logger && <span className="shrink-0 text-slate-500">{l.logger}</span>}
                <span className="min-w-0 flex-1 truncate text-slate-900">
                  {l.message}
                  {brief.map((k) => <span key={k} className="ml-2 text-slate-500">{k}=<span className="text-slate-700">{String(l.fields![k])}</span></span>)}
                </span>
              </button>
              {open[key] && (
                <div className="bg-slate-50 px-10 py-2 text-[11px]">
                  <div className="mb-1 text-slate-500">{fmtDate(l.ts)} · {l.instance} {l.caller && `· ${l.caller}`}</div>
                  <table>
                    <tbody>
                      {fields.map(([k, v]) => (
                        <tr key={k}><td className="pr-3 align-top text-slate-500">{k}</td><td className="whitespace-pre-wrap break-all text-slate-800">{typeof v === 'string' ? v : JSON.stringify(v)}</td></tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          )
        })}
        {canPage && (
          <div className="border-t border-slate-100 p-2 text-center font-sans">
            <Button variant="ghost" size="sm" onClick={() => more.mutate()} loading={more.isPending}>Load older lines</Button>
          </div>
        )}
      </div>
    </Card>
  )
}

// ------------------------------------------------------------------ settings

function SettingsPanel({ s }: { s: MonitoringSettings }) {
  const qc = useQueryClient()
  const [hours, setHours] = useState(String(s.stored.retention_hours || ''))
  const [level, setLevel] = useState(s.stored.log_level || '')
  useEffect(() => {
    setHours(String(s.stored.retention_hours || ''))
    setLevel(s.stored.log_level || '')
  }, [s.stored.retention_hours, s.stored.log_level])
  const external = s.stores.metrics?.external_retention
  const save = useMutation({
    mutationFn: () => api.saveMonitoringSettings({ retention_hours: Number(hours) || 0, log_level: level }),
    onSuccess: (r) => {
      qc.setQueryData(['monitoring', 'settings'], r)
      toast.success(`Saved: keep ${r.retention_hours} h, capture ${r.log_level} and up`)
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const prune = useMutation({
    mutationFn: api.pruneMonitoring,
    onSuccess: (r) => {
      qc.invalidateQueries({ queryKey: ['monitoring'] })
      toast.success(`Deleted ${r.metrics_deleted} metric rows and ${r.logs_deleted} log lines older than ${fmtDate(r.before)}`)
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const dirty = String(s.stored.retention_hours || '') !== hours || (s.stored.log_level || '') !== level

  return (
    <Card className="mt-4">
      <CardHeader
        title="Retention and storage"
        subtitle={<>Telemetry older than the retention is deleted automatically every 10 minutes. Changes apply to every server process within a minute.</>}
        actions={<Button variant="outline" size="sm" onClick={() => prune.mutate()} loading={prune.isPending} title="Delete data older than the retention now"><Trash2 className="h-3.5 w-3.5" />Delete expired now</Button>}
      />
      <div className="grid gap-6 p-5 md:grid-cols-2">
        <div className="space-y-3">
          <Field label="Keep data for (hours)" hint={<>Empty = default ({s.defaults.retention_hours} h from <code>TELEMETRY_RETENTION</code>). Max 2160 (90 days).{external && ' Metrics in VictoriaMetrics follow its own -retentionPeriod.'}</>}>
            <div className="flex gap-2">
              <Input type="number" min={1} max={2160} value={hours} placeholder={String(s.defaults.retention_hours)} onChange={(e) => setHours(e.target.value)} className="w-28" />
              {[24, 48, 168].map((h) => (
                <Button key={h} variant={Number(hours || s.defaults.retention_hours) === h ? 'default' : 'outline'} size="sm" className="h-9" onClick={() => setHours(String(h))}>{h === 168 ? '7 days' : `${h / 24} day${h > 24 ? 's' : ''}`}</Button>
              ))}
            </div>
          </Field>
          <Field label="Capture log lines from level" hint={<>Lower levels are still written to stdout/file, just not stored here. Default: {s.defaults.log_level} (<code>TELEMETRY_LOG_LEVEL</code>).</>}>
            <Select value={level} onChange={(e) => setLevel(e.target.value)} className="w-56">
              <option value="">Default ({s.defaults.log_level})</option>
              <option value="info">info and up</option>
              <option value="warn">warn and up</option>
              <option value="error">error and up</option>
            </Select>
          </Field>
          <div className="flex gap-2">
            <Button variant="primary" onClick={() => save.mutate()} loading={save.isPending} disabled={!dirty}>Save</Button>
            {dirty && <Button variant="ghost" onClick={() => { setHours(String(s.stored.retention_hours || '')); setLevel(s.stored.log_level || '') }}>Discard</Button>}
          </div>
          {s.stored.updated_by && <div className="text-[11px] text-slate-500">Last changed by {s.stored.updated_by} {fmtAgo(s.stored.updated_at)}</div>}
        </div>
        <div className="space-y-2 text-xs">
          {(['metrics', 'logs'] as const).map((k) => {
            const u = s.stores[k]
            if (!u) return null
            return (
              <div key={k} className="flex items-start gap-3 rounded-lg border border-slate-200 p-3">
                <Database className="mt-0.5 h-4 w-4 text-slate-400" />
                <div className="flex-1">
                  <div className="font-medium capitalize text-slate-800">{k} <span className="ml-1 font-normal text-slate-500">in {u.kind}</span></div>
                  {u.error ? <div className="text-rose-700">{u.error}</div> : u.external_retention ? (
                    <div className="text-slate-600">{u.endpoint} · retention set by the store</div>
                  ) : (
                    <div className="text-slate-600">{fmtNum(u.rows)} rows · {fmtBytes(u.bytes)} {u.oldest && <>· oldest {fmtAgo(u.oldest)}</>}</div>
                  )}
                </div>
              </div>
            )
          })}
          <div className="text-slate-500">
            Effective: keep <b>{s.retention_hours} h</b>, capture <b>{s.log_level}</b> and up{s.log_max_rows > 0 && !s.stores.logs?.external_retention && <>, at most {fmtNum(s.log_max_rows)} log lines</>}. Flush every {s.flush_interval_seconds}s from <span className="font-mono">{s.instance}</span>.
            {s.stored.last_pruned_at && <> Last cleanup {fmtAgo(s.stored.last_pruned_at)} ({s.stored.last_pruned_rows} rows).</>}
            {s.dropped_logs > 0 && <span className="text-amber-800"> {s.dropped_logs} log lines were dropped because the buffer was full.</span>}
          </div>
        </div>
      </div>
    </Card>
  )
}

// HealthStrip: what /health/ready reports for the instance serving this page.
// Status colours always come with a text label.
function HealthStrip() {
  const { data, isError } = useQuery({ queryKey: ['ready'], queryFn: api.ready, refetchInterval: 10000 })
  const breakers = Object.entries(data?.breakers_open ?? {})
  const backlog = data?.outbox?.pending ?? 0
  const oldest = data?.outbox?.oldest_age_s ?? 0
  const items: { label: string; value: string; tone: keyof typeof STATUS }[] = isError || !data ? [{ label: 'Health', value: isError ? 'unreachable' : 'checking…', tone: isError ? 'critical' : 'neutral' }] : [
    { label: 'Database', value: data.database ? 'up' : 'down', tone: data.database ? 'good' : 'critical' },
    { label: 'Broker', value: data.broker === false ? 'down' : 'up', tone: data.broker === false ? 'critical' : 'good' },
    { label: 'Outbox backlog', value: backlog ? `${backlog} (oldest ${oldest}s)` : 'empty', tone: oldest > 60 ? 'serious' : backlog ? 'warning' : 'good' },
    { label: 'Circuit breakers', value: breakers.length ? `open: ${breakers.map(([h]) => h).join(', ')}` : 'all closed', tone: breakers.length ? 'serious' : 'good' },
    ...(data.draining ? [{ label: 'Instance', value: 'draining', tone: 'warning' as const }] : []),
  ]
  return (
    <div className="mb-4 flex flex-wrap gap-2" aria-label="Health">
      {items.map((it) => (
        <div key={it.label} className="flex items-center gap-2 rounded-md border border-slate-200 bg-white px-3 py-1.5 text-xs">
          <span className="h-2 w-2 rounded-full" style={{ background: STATUS[it.tone] }} aria-hidden />
          <span className="text-slate-500">{it.label}</span>
          <span className="font-medium text-slate-800">{it.value}</span>
        </div>
      ))}
    </div>
  )
}
