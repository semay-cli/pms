import { useMemo, useState } from 'react'
import { Link, useParams } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { ReactFlow, ReactFlowProvider, Background, Controls, MarkerType, type Edge } from '@xyflow/react'
import { ArrowLeft, Ban, FastForward, Play, RotateCcw, ShieldAlert } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { useAuth } from '@/lib/auth'
import type { StageExecution } from '@/lib/types'
import { cn, fmtDate, fmtMs, isTerminal, pretty, tryParse } from '@/lib/utils'
import { Badge, Button, Card, CardHeader, Dialog, Field, Input, Select, Spinner, Switch, Tabs, Textarea } from '@/components/ui'
import { JsonBlock, StageIcon, StatusBadge } from '@/components/common'
import { nodeTypes, type StageFlowNode } from '@/builder/StageNode'
import { outcomesFor, triggerTone } from '@/builder/defaults'

type Tab = 'executions' | 'context' | 'events' | 'payload'

export function OrderDetail() {
  const { id = '' } = useParams()
  const qc = useQueryClient()
  const { hasRole } = useAuth()
  const { data, isLoading } = useQuery({
    queryKey: ['order', id], queryFn: () => api.order(id),
    refetchInterval: (q) => (q.state.data && isTerminal(q.state.data.order.status) ? 10000 : 1500),
  })
  const order = data?.order
  const { data: execs } = useQuery({ queryKey: ['executions', id], queryFn: () => api.executions(id), refetchInterval: order && isTerminal(order.status) ? 10000 : 1500 })
  const { data: events } = useQuery({ queryKey: ['events', id], queryFn: () => api.events(id), refetchInterval: order && isTerminal(order.status) ? 10000 : 2000 })
  const { data: version } = useQuery({ queryKey: ['version', order?.version_id], queryFn: () => api.version(order!.version_id), enabled: !!order })
  const [tab, setTab] = useState<Tab>('executions')
  const [sel, setSel] = useState<string | null>(null)
  const [dialog, setDialog] = useState<'retry' | 'cancel' | 'skip' | null>(null)

  const latestByStage = useMemo(() => {
    const m: Record<string, { exec: StageExecution; attempts: number }> = {}
    for (const e of execs ?? []) {
      if (e.run_seq < (order?.run_seq ?? 0) && !e.is_compensation) {
        // older runs are history; still show them if no newer
      }
      const prev = m[e.stage_key]
      m[e.stage_key] = { exec: e, attempts: prev && prev.exec.run_seq === e.run_seq ? prev.attempts + 1 : 1 }
    }
    return m
  }, [execs, order?.run_seq])

  const nodes: StageFlowNode[] = useMemo(() => (version?.stages ?? []).map((s) => {
    const l = latestByStage[s.key]
    let status = l?.exec.status
    if (status === 'FAILED' && order?.status === 'RUNNING' && order.current_stage_key === s.key) status = 'RETRYING'
    return {
      id: s.key, type: 'stage', position: s.position, draggable: false,
      data: { stage: s, isStart: version?.start_stage_key === s.key, isCompensation: version?.settings.compensation_stage_key === s.key, issues: 0, status, attempts: l?.attempts, current: order?.current_stage_key === s.key },
    }
  }), [version, latestByStage, order])

  const traversed = useMemo(() => {
    const seq = (execs ?? []).filter((e) => e.status !== 'CANCELLED' || e.is_compensation).map((e) => e.stage_key)
    const pairs = new Set<string>()
    for (let i = 1; i < seq.length; i++) pairs.add(`${seq[i - 1]}>${seq[i]}`)
    return pairs
  }, [execs])

  const edges: Edge[] = useMemo(() => (version?.transitions ?? []).map((t, i) => {
    const hit = traversed.has(`${t.from_stage_key}>${t.to_stage_key}`)
    const color = hit ? '#4f46e5' : triggerTone(t.trigger)
    return {
      id: `e${i}`, source: t.from_stage_key, target: t.to_stage_key, label: t.label || t.trigger, type: 'smoothstep', animated: hit,
      style: { stroke: color, strokeWidth: hit ? 2.4 : 1.2, opacity: hit ? 1 : 0.45 },
      labelStyle: { fill: color, fontSize: 10, fontWeight: 600 }, labelBgStyle: { fill: '#fff' },
      markerEnd: { type: MarkerType.ArrowClosed, color },
    }
  }), [version, traversed])

  if (isLoading || !order) return <div className="p-6"><Spinner /></div>
  const refresh = () => {
    qc.invalidateQueries({ queryKey: ['order', id] })
    qc.invalidateQueries({ queryKey: ['executions', id] })
    qc.invalidateQueries({ queryKey: ['events', id] })
  }
  const canOperate = hasRole('operator', 'api_client')
  const selExec = (execs ?? []).find((e) => e.id === sel) ?? null
  const pendingTask = data?.approvals.find((a) => a.status === 'pending')
  const stalled = (order.status === 'RUNNING' || order.status === 'WAITING') && Date.now() - new Date(order.updated_at).getTime() > 60000

  return (
    <div className="mx-auto max-w-7xl p-6">
      <Link to="/orders" className="mb-3 inline-flex items-center gap-1 text-xs text-slate-500 hover:text-slate-900"><ArrowLeft className="h-3.5 w-3.5" />Orders</Link>
      <div className="mb-4 flex flex-wrap items-start justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <h1 className="font-mono text-lg font-semibold">{order.reference}</h1>
            <StatusBadge status={order.status} />
            {order.business_status && <Badge tone="indigo">{order.business_status}</Badge>}
            {!!order.metadata?.test_run && <Badge tone="violet">test run</Badge>}
          </div>
          <div className="mt-1 text-xs text-slate-500">
            <Link to={`/workflows/${order.workflow_id}/v/${order.version_id}`} className="text-indigo-600">{order.workflow_key} v{order.version}</Link>
            {' · '}current stage <code>{data?.current_stage?.name ?? order.current_stage_key}</code>
            {' · '}run #{order.run_seq} · {order.step_count} steps · created {fmtDate(order.created_at)} by {order.created_by}
            {order.external_ref && <> · ext <code>{order.external_ref}</code></>}
            {' · '}channel <Badge tone="blue">{order.channel}</Badge>
          </div>
        </div>
        {canOperate && (
          <div className="flex gap-1.5">
            {(order.status === 'FAILED' || order.status === 'CANCELLED' || order.status === 'COMPLETED' || stalled) && <Button size="sm" variant="primary" onClick={() => setDialog('retry')}><RotateCcw className="h-3.5 w-3.5" />Retry</Button>}
            {stalled && <Button size="sm" variant="outline" disabled={data?.current_stage?.retryable === false} title={data?.current_stage?.retryable === false ? 'The current stage is configured as not retryable' : undefined}
              onClick={() => api.resume(order.id).then(() => { toast.success('Resumed'); refresh() }).catch((e) => toast.error(e.message))}><Play className="h-3.5 w-3.5" />Resume</Button>}
            {(order.status === 'FAILED' || order.status === 'WAITING_APPROVAL') && hasRole('operator') && (() => {
              const target = order.failed_stage_key ? data?.failed_stage : data?.current_stage
              const blocked = target?.skippable === false
              return <Button size="sm" variant="outline" disabled={blocked} title={blocked ? `${target?.name} is configured as not skippable` : undefined} onClick={() => setDialog('skip')}><FastForward className="h-3.5 w-3.5" />Skip stage</Button>
            })()}
            {!isTerminal(order.status) && <Button size="sm" variant="danger" onClick={() => setDialog('cancel')}><Ban className="h-3.5 w-3.5" />Cancel</Button>}
          </div>
        )}
      </div>

      {order.error && <div className="mb-4 rounded-lg border border-rose-200 bg-rose-50 px-4 py-2.5 text-sm text-rose-800"><b>Error</b> at <code>{order.failed_stage_key || order.current_stage_key}</code>: {order.error}</div>}
      {order.status === 'CANCELLED' && <div className="mb-4 rounded-lg border border-slate-200 bg-slate-100 px-4 py-2.5 text-sm text-slate-700">Cancelled by <b>{order.cancelled_by}</b>{order.cancel_reason && <>: “{order.cancel_reason}”</>}</div>}
      {pendingTask && (
        <div className="mb-4 flex items-center justify-between rounded-lg border border-amber-200 bg-amber-50 px-4 py-2.5 text-sm text-amber-900">
          <span className="flex items-center gap-2"><ShieldAlert className="h-4 w-4" />Waiting for approval: <b>{pendingTask.title}</b> (roles: {pendingTask.approver_roles.join(', ')})</span>
          <Link to="/approvals" className="text-xs font-semibold text-amber-900 underline">Open inbox</Link>
        </div>
      )}

      <Card className="mb-4 h-[340px] overflow-hidden">
        <ReactFlowProvider>
          <ReactFlow nodes={nodes} edges={edges} nodeTypes={nodeTypes} fitView fitViewOptions={{ padding: 0.15 }} nodesConnectable={false} elementsSelectable
            onNodeClick={(_, n) => { const l = latestByStage[n.id]; if (l) { setSel(l.exec.id); setTab('executions') } }} minZoom={0.2}>
            <Background gap={18} color="#eef2f7" />
            <Controls showInteractive={false} />
          </ReactFlow>
        </ReactFlowProvider>
      </Card>

      <Tabs value={tab} onChange={setTab} className="mb-3" tabs={[
        { value: 'executions', label: `Execution log (${execs?.length ?? 0})` },
        { value: 'context', label: 'Workflow context' },
        { value: 'events', label: `Audit trail (${events?.length ?? 0})` },
        { value: 'payload', label: 'Payload & metadata' },
      ]} />

      {tab === 'executions' && (
        <div className="grid gap-4 lg:grid-cols-[380px_1fr]">
          <Card className="max-h-[640px] overflow-y-auto">
            {(execs ?? []).map((e) => (
              <button key={e.id} onClick={() => setSel(e.id)} className={cn('flex w-full items-start gap-2.5 border-b border-slate-100 px-3 py-2.5 text-left hover:bg-slate-50', sel === e.id && 'bg-indigo-50/70')}>
                <StageIcon type={e.stage_type} className="mt-0.5 h-6 w-6" />
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-1.5">
                    <span className="truncate text-xs font-semibold">{e.stage_name || e.stage_key}</span>
                    {e.attempt > 1 && <span className="text-[10px] text-slate-500">attempt {e.attempt}</span>}
                    {e.is_compensation && <Badge tone="slate">compensation</Badge>}
                  </div>
                  <div className="mt-0.5 flex items-center gap-1.5 text-[10.5px] text-slate-500">
                    <StatusBadge status={e.status} />
                    {e.outcome && <span>→ <code>{e.outcome}</code></span>}
                    <span className="ml-auto">{fmtMs(e.duration_ms)}</span>
                  </div>
                  {e.error && <div className="mt-0.5 truncate text-[10.5px] text-rose-600">{e.error}</div>}
                  <div className="text-[10px] text-slate-400">{fmtDate(e.started_at)} · run {e.run_seq}{e.actor && e.actor !== 'system' ? ` · ${e.actor}` : ''}</div>
                </div>
              </button>
            ))}
          </Card>
          {selExec ? <ExecutionInspector e={selExec} /> : <Card className="flex items-center justify-center p-10 text-sm text-slate-500">Select an execution (or click a stage in the graph) to inspect the resolved request, raw response and extracted outputs side by side.</Card>}
        </div>
      )}
      {tab === 'context' && (
        <div className="grid gap-4 lg:grid-cols-2">
          <JsonBlock title="steps.* (per stage)" data={order.context?.steps} />
          <div className="space-y-4">
            <JsonBlock title="order.* (payload)" data={order.context?.order} />
            <JsonBlock title="meta.*" data={order.context?.meta} />
          </div>
        </div>
      )}
      {tab === 'events' && (
        <Card>
          <table className="w-full text-xs">
            <tbody className="divide-y divide-slate-100">
              {(events ?? []).map((ev) => (
                <tr key={ev.id}>
                  <td className="whitespace-nowrap px-4 py-2 text-slate-400">{fmtDate(ev.created_at)}</td>
                  <td className="px-2 py-2"><code className="rounded bg-slate-100 px-1.5 py-0.5 text-[10.5px]">{ev.type}</code></td>
                  <td className="px-2 py-2 font-mono text-slate-500">{ev.stage_key}</td>
                  <td className="px-2 py-2">{ev.message}</td>
                  <td className="px-4 py-2 text-right text-slate-500">{ev.actor}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </Card>
      )}
      {tab === 'payload' && (
        <div className="grid gap-4 lg:grid-cols-2">
          <JsonBlock title="Initial payload" data={order.payload} />
          <JsonBlock title="Order metadata" data={order.metadata} />
        </div>
      )}

      {dialog === 'retry' && <RetryDialog orderId={order.id} stages={version?.stages.filter((s) => s.retryable !== false).map((s) => s.key) ?? []}
        blocked={version?.stages.filter((s) => s.retryable === false).map((s) => s.key) ?? []} defaultStage={order.failed_stage_key || order.current_stage_key} force={!isTerminal(order.status)} onClose={() => setDialog(null)} onDone={refresh} />}
      {dialog === 'cancel' && <CancelDialog orderId={order.id} hasCompensation={!!version?.settings.compensation_stage_key} onClose={() => setDialog(null)} onDone={refresh} />}
      {dialog === 'skip' && <SkipDialog orderId={order.id} stage={version?.stages.find((s) => s.key === (order.failed_stage_key || order.current_stage_key))} onClose={() => setDialog(null)} onDone={refresh} />}
    </div>
  )
}

function ExecutionInspector({ e }: { e: StageExecution }) {
  const raw = e.raw_response ?? {}
  return (
    <div className="min-w-0 space-y-3">
      <Card>
        <CardHeader title={<span className="flex items-center gap-2"><StageIcon type={e.stage_type} className="h-6 w-6" />{e.stage_name} <code className="text-xs font-normal text-slate-500">{e.stage_key}</code></span>}
          subtitle={<>attempt {e.attempt} · run {e.run_seq} · started {fmtDate(e.started_at)} · finished {fmtDate(e.finished_at)} · {fmtMs(e.duration_ms)}</>}
          actions={<><StatusBadge status={e.status} />{e.outcome && <Badge tone="indigo">{e.outcome}</Badge>}</>} />
        {e.error && <div className="mx-5 my-3 rounded-md bg-rose-50 px-3 py-2 font-mono text-[11px] text-rose-700">{e.error}</div>}
        {raw.meta && <div className="flex flex-wrap gap-3 px-5 py-2 text-[11px] text-slate-500">{Object.entries(raw.meta).filter(([k]) => k !== 'headers' && k !== 'raw_xml').map(([k, v]) => <span key={k}>{k}: <code>{String(v)}</code></span>)}</div>}
        {raw.missing_variables && raw.missing_variables.length > 0 && <div className="mx-5 mb-3 rounded-md bg-amber-50 px-3 py-1.5 text-[11px] text-amber-800">Unresolved: {raw.missing_variables.join(', ')}</div>}
      </Card>
      <div className="grid gap-3 xl:grid-cols-3">
        <JsonBlock title="Resolved request (post-mapping)" data={e.resolved_request} />
        <JsonBlock title="Raw response" data={raw.body} />
        <JsonBlock title="Extracted output" data={e.output} />
      </div>
      <div className="grid gap-3 xl:grid-cols-2">
        {e.input !== undefined && e.input !== null && <JsonBlock title="Resolved inputs" data={e.input} />}
        {raw.trace !== undefined && <JsonBlock title="Decision trace" data={raw.trace} />}
        {typeof raw.meta?.raw_xml === 'string' && <JsonBlock title="Raw XML" data={raw.meta.raw_xml as string} />}
        {raw.meta?.headers !== undefined && <JsonBlock title="Response headers" data={raw.meta.headers} />}
      </div>
    </div>
  )
}

function RetryDialog({ orderId, stages, blocked, defaultStage, force, onClose, onDone }: { orderId: string; stages: string[]; blocked: string[]; defaultStage: string; force: boolean; onClose: () => void; onDone: () => void }) {
  const [stage, setStage] = useState(stages.includes(defaultStage) ? defaultStage : (stages[0] ?? ''))
  const [overrides, setOverrides] = useState('')
  const [busy, setBusy] = useState(false)
  const submit = async () => {
    const p = tryParse(overrides)
    if (!p.ok) return toast.error(p.error)
    setBusy(true)
    try {
      await api.retry(orderId, { stage_key: stage, payload_overrides: p.value, force })
      toast.success(`Retrying from ${stage}`)
      onDone()
      onClose()
    } catch (e: any) {
      toast.error(e.message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open onClose={onClose} title="Retry order" footer={<><Button variant="outline" onClick={onClose}>Cancel</Button><Button variant="primary" loading={busy} onClick={submit}>Retry</Button></>}>
      <div className="space-y-3">
        <Field label="Restart from stage"><Select value={stage} onChange={(e) => setStage(e.target.value)}>{stages.map((s) => <option key={s}>{s}</option>)}</Select></Field>
        {blocked.length > 0 && <p className="text-[11px] text-amber-700">Not retryable (cannot restart from): {blocked.map((b) => <code key={b} className="mr-1">{b}</code>)}{blocked.includes(defaultStage) && <> — the failed stage is one of them; skip it (if skippable), cancel, or restart from an earlier stage.</>}</p>}
        <Field label="Payload overrides (deep-merged into order.*)" hint="optional JSON"><Textarea rows={6} value={overrides} onChange={(e) => setOverrides(e.target.value)} placeholder='{"customer": {"id": "CUST-001"}}' /></Field>
        <p className="text-[11px] text-slate-500">Starts a new run: queued messages of the previous run are discarded, step outputs from earlier stages are kept in the context.</p>
      </div>
    </Dialog>
  )
}

function CancelDialog({ orderId, hasCompensation, onClose, onDone }: { orderId: string; hasCompensation: boolean; onClose: () => void; onDone: () => void }) {
  const [reason, setReason] = useState('')
  const [comp, setComp] = useState(hasCompensation)
  const [busy, setBusy] = useState(false)
  const submit = async () => {
    setBusy(true)
    try {
      await api.cancel(orderId, { reason, compensate: comp })
      toast.success('Order cancelled')
      onDone()
      onClose()
    } catch (e: any) {
      toast.error(e.message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open onClose={onClose} title="Cancel order" footer={<><Button variant="outline" onClick={onClose}>Keep order</Button><Button variant="danger" loading={busy} onClick={submit}>Cancel order</Button></>}>
      <div className="space-y-3">
        <Field label="Reason"><Input value={reason} onChange={(e) => setReason(e.target.value)} placeholder="e.g. customer request" autoFocus /></Field>
        <Switch checked={comp} disabled={!hasCompensation} onChange={setComp} label={<span className="text-xs">Run the compensation / rollback stage{!hasCompensation && ' (none configured)'}</span>} />
      </div>
    </Dialog>
  )
}

function SkipDialog({ orderId, stage, onClose, onDone }: { orderId: string; stage?: { key: string; name: string; type: string; config: Record<string, any> } & any; onClose: () => void; onDone: () => void }) {
  const outcomes = outcomesFor(stage).filter((o) => o !== '*')
  const [outcome, setOutcome] = useState(outcomes[0] ?? 'success')
  const [output, setOutput] = useState('{}')
  const [reason, setReason] = useState('')
  const submit = async () => {
    const p = tryParse(output)
    if (!p.ok) return toast.error(p.error)
    try {
      await api.skip(orderId, { stage_key: stage?.key, outcome, output: p.value, reason })
      toast.success('Stage skipped')
      onDone()
      onClose()
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  return (
    <Dialog open onClose={onClose} title={`Skip stage ${stage?.name ?? ''}`} footer={<><Button variant="outline" onClick={onClose}>Cancel</Button><Button variant="primary" onClick={submit}>Skip & continue</Button></>}>
      <div className="space-y-3">
        <Field label="Continue with outcome"><Select value={outcome} onChange={(e) => setOutcome(e.target.value)}>{outcomes.map((o) => <option key={o}>{o}</option>)}</Select></Field>
        <Field label={`Manual output (steps.${stage?.key}.output)`}><Textarea rows={6} value={output} onChange={(e) => setOutput(e.target.value)} /></Field>
        <Field label="Reason"><Input value={reason} onChange={(e) => setReason(e.target.value)} /></Field>
        <p className="text-[11px] text-slate-500">{pretty('Downstream stages will see the manual output in place of the extracted one.')}</p>
      </div>
    </Dialog>
  )
}
