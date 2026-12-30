import { useEffect, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Layers, Plus, RefreshCw, Search } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { useAuth } from '@/lib/auth'
import { Badge, Button, Card, Dialog, Empty, Field, Input, PageHeader, Select, Switch, Textarea } from '@/components/ui'
import { StatusBadge } from '@/components/common'
import { fmtAgo, fmtDate, pretty, tryParse } from '@/lib/utils'
import type { BulkAction, BulkRequest, BulkResult } from '@/lib/types'

const STATUSES = ['', 'PENDING', 'RUNNING', 'WAITING_APPROVAL', 'WAITING', 'COMPLETED', 'FAILED', 'CANCELLED']
const STALLED_MINUTES = 15

export function Orders() {
  const [params, setParams] = useSearchParams()
  const { hasRole } = useAuth()
  const status = params.get('status') ?? ''
  const workflow = params.get('workflow') ?? ''
  const channel = params.get('channel') ?? ''
  const failedStage = params.get('failed_stage') ?? ''
  const stalled = params.get('stalled') === '1'
  const [selected, setSelected] = useState<Set<string>>(new Set())
  const [bulk, setBulk] = useState<'selected' | 'filter' | null>(null)
  const [q, setQ] = useState(params.get('q') ?? '')
  const [page, setPage] = useState(0)
  const [open, setOpen] = useState(false)
  const { data: workflows } = useQuery({ queryKey: ['workflows'], queryFn: api.workflows })
  const { data: channels } = useQuery({ queryKey: ['channels'], queryFn: api.channels })
  const { data, refetch, isFetching } = useQuery({
    queryKey: ['orders', status, workflow, channel, failedStage, stalled, params.get('q'), page],
    queryFn: () => api.orders({ status, workflow, channel, failed_stage: failedStage, stalled_minutes: stalled ? STALLED_MINUTES : undefined,
      q: params.get('q') ?? '', limit: 25, offset: page * 25 }),
    refetchInterval: 4000,
  })
  const setParam = (k: string, v: string) => {
    const p = new URLSearchParams(params)
    if (v) p.set(k, v); else p.delete(k)
    setParams(p)
    setPage(0)
    setSelected(new Set())
  }
  const canBulk = hasRole('operator')
  const filtered = !!(status || workflow || channel || failedStage || stalled)
  const pageIds = data?.items.map((o) => o.id) ?? []
  const allOnPage = pageIds.length > 0 && pageIds.every((id) => selected.has(id))
  const toggle = (id: string) => setSelected((cur) => {
    const n = new Set(cur)
    if (n.has(id)) n.delete(id); else n.add(id)
    return n
  })
  return (
    <div className="mx-auto max-w-7xl p-6">
      <PageHeader title="Orders" subtitle="Every order instance, its live status and current stage"
        actions={hasRole('operator', 'api_client') && <Button variant="primary" onClick={() => setOpen(true)}><Plus className="h-4 w-4" />New order</Button>} />
      <Card>
        <div className="flex flex-wrap items-center gap-2 border-b border-slate-100 p-3">
          <form className="relative" onSubmit={(e) => { e.preventDefault(); setParam('q', q) }}>
            <Search className="absolute left-2.5 top-2.5 h-4 w-4 text-slate-400" />
            <Input value={q} onChange={(e) => setQ(e.target.value)} placeholder="Reference, external ref or id" className="w-72 pl-8" />
          </form>
          <Select value={status} onChange={(e) => setParam('status', e.target.value)} className="w-48">
            {STATUSES.map((s) => <option key={s} value={s}>{s ? s.replace('_', ' ') : 'All statuses'}</option>)}
          </Select>
          <Select value={workflow} onChange={(e) => setParam('workflow', e.target.value)} className="w-56">
            <option value="">All workflows</option>
            {workflows?.map((w) => <option key={w.id} value={w.key}>{w.name}</option>)}
          </Select>
          <Select value={channel} onChange={(e) => setParam('channel', e.target.value)} className="w-44">
            <option value="">All channels</option>
            {channels?.items.map((c) => <option key={c.key} value={c.key}>{c.name}</option>)}
          </Select>
          <Input value={failedStage} onChange={(e) => setParam('failed_stage', e.target.value.trim())} placeholder="Failed at stage…" className="w-40 font-mono text-xs" />
          <Switch checked={stalled} onChange={(v) => setParam('stalled', v ? '1' : '')} label={<span className="text-xs">Stalled ({STALLED_MINUTES}+ min)</span>} />
          <Button variant="ghost" size="icon" onClick={() => refetch()}><RefreshCw className={`h-4 w-4 ${isFetching ? 'animate-spin' : ''}`} /></Button>
          <span className="ml-auto text-xs text-slate-500">{data?.total ?? 0} orders</span>
        </div>
        {canBulk && (selected.size > 0 || filtered) && (
          <div className="flex flex-wrap items-center gap-2 border-b border-slate-100 bg-indigo-50/50 px-3 py-2 text-xs">
            <Layers className="h-4 w-4 text-indigo-600" />
            {selected.size > 0 ? (
              <>
                <span className="font-medium">{selected.size} selected</span>
                <Button size="sm" variant="primary" onClick={() => setBulk('selected')}>Bulk action…</Button>
                <Button size="sm" variant="ghost" onClick={() => setSelected(new Set())}>Clear</Button>
              </>
            ) : (
              <>
                <span>Act on every order matching these filters (up to 500)</span>
                <Button size="sm" variant="outline" onClick={() => setBulk('filter')}>Bulk action on matches…</Button>
              </>
            )}
          </div>
        )}
        <table className="w-full text-sm">
          <thead className="bg-slate-50 text-left text-[11px] uppercase tracking-wide text-slate-500">
            <tr>{canBulk && <th className="w-8 pl-4"><input type="checkbox" aria-label="Select all on this page" checked={allOnPage}
              onChange={() => setSelected((cur) => { const n = new Set(cur); pageIds.forEach((id) => (allOnPage ? n.delete(id) : n.add(id))); return n })} /></th>}
              <th className="px-4 py-2">Reference</th><th className="px-3 py-2">Workflow</th><th className="px-3 py-2">Channel</th><th className="px-3 py-2">Status</th><th className="px-3 py-2">Business status</th><th className="px-3 py-2">Current stage</th><th className="px-3 py-2">External ref</th><th className="px-4 py-2 text-right">Created</th></tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {data?.items.map((o) => (
              <tr key={o.id} className={selected.has(o.id) ? 'bg-indigo-50/40' : 'hover:bg-slate-50'}>
                {canBulk && <td className="pl-4"><input type="checkbox" aria-label={`Select ${o.reference}`} checked={selected.has(o.id)} onChange={() => toggle(o.id)} /></td>}
                <td className="px-4 py-2"><Link to={`/orders/${o.id}`} className="font-mono text-xs font-medium text-indigo-700">{o.reference}</Link></td>
                <td className="px-3 py-2 text-xs">{o.workflow_key} <span className="text-slate-400">v{o.version}</span></td>
                <td className="px-3 py-2"><Badge>{o.channel}</Badge></td>
                <td className="px-3 py-2"><StatusBadge status={o.status} /></td>
                <td className="px-3 py-2 text-xs text-slate-600">{o.business_status || '—'}</td>
                <td className="px-3 py-2 font-mono text-xs text-slate-600">{o.current_stage_key}{o.error && <div className="max-w-xs truncate font-sans text-[11px] text-rose-600" title={o.error}>{o.error}</div>}</td>
                <td className="px-3 py-2 font-mono text-xs text-slate-500">{o.external_ref ?? '—'}</td>
                <td className="px-4 py-2 text-right text-xs text-slate-500" title={fmtDate(o.created_at)}>{fmtAgo(o.created_at)}</td>
              </tr>
            ))}
          </tbody>
        </table>
        {data?.items.length === 0 && <Empty title="No orders match">Start one with “New order” or POST /api/v1/orders/initiate.</Empty>}
        {(data?.total ?? 0) > 25 && (
          <div className="flex items-center justify-end gap-2 border-t border-slate-100 p-2 text-xs">
            <Button size="sm" variant="outline" disabled={page === 0} onClick={() => setPage(page - 1)}>Previous</Button>
            <span>Page {page + 1} / {Math.ceil((data?.total ?? 0) / 25)}</span>
            <Button size="sm" variant="outline" disabled={(page + 1) * 25 >= (data?.total ?? 0)} onClick={() => setPage(page + 1)}>Next</Button>
          </div>
        )}
      </Card>
      {open && <NewOrderDialog onClose={() => setOpen(false)} />}
      {bulk && (
        <BulkDialog
          base={bulk === 'selected' ? { order_ids: [...selected] } : {
            filter: { status, workflow_key: workflow, channel, failed_stage_key: failedStage, stalled_minutes: stalled ? STALLED_MINUTES : undefined },
          }}
          onClose={(done) => { setBulk(null); if (done) setSelected(new Set()) }}
        />
      )}
    </div>
  )
}

function NewOrderDialog({ onClose }: { onClose: () => void }) {
  const nav = useNavigate()
  const { data: workflows } = useQuery({ queryKey: ['workflows'], queryFn: api.workflows })
  const published = workflows?.filter((w) => w.published_version > 0) ?? []
  const [key, setKey] = useState('')
  const [version, setVersion] = useState('')
  const [payload, setPayload] = useState('{}')
  const [extRef, setExtRef] = useState('')
  const [idem, setIdem] = useState('')
  const [channel, setChannel] = useState('web')
  const [busy, setBusy] = useState(false)
  const wf = published.find((w) => w.key === key)
  const { data: channels } = useQuery({ queryKey: ['channels'], queryFn: api.channels })
  const usable = channels?.items.filter((c) => c.enabled && (c.allowed_workflows.length === 0 || c.allowed_workflows.includes(key))) ?? []

  useEffect(() => {
    if (!key && published.length) setKey(published[0].key)
  }, [published, key])
  useEffect(() => {
    if (!wf) return
    api.versions(wf.id).then((vs) => {
      const v = vs.find((x) => x.status === 'published')
      if (v) api.version(v.id).then((full) => setPayload(pretty(full.settings.sample_payload ?? {})))
    })
  }, [wf])

  const submit = async () => {
    const p = tryParse(payload)
    if (!p.ok) return toast.error(`Payload: ${p.error}`)
    setBusy(true)
    try {
      const r = await api.initiate({ workflow_key: key, version: version ? Number(version) : undefined, payload: p.value ?? {}, external_ref: extRef || undefined, channel }, idem || undefined)
      toast.success(`Order ${r.reference} initiated`)
      nav(`/orders/${r.order_id}`)
    } catch (e: any) {
      toast.error(e.message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open wide onClose={onClose} title="Initiate order"
      footer={<><Button variant="outline" onClick={onClose}>Cancel</Button><Button variant="primary" loading={busy} onClick={submit} disabled={!key}>Initiate</Button></>}>
      <div className="grid gap-3 md:grid-cols-[1fr_2fr]">
        <div className="space-y-3">
          <Field label="Workflow">
            <Select value={key} onChange={(e) => setKey(e.target.value)}>
              {published.map((w) => <option key={w.id} value={w.key}>{w.name}</option>)}
            </Select>
          </Field>
          <Field label="Version" hint="blank = latest published"><Input value={version} onChange={(e) => setVersion(e.target.value)} placeholder={wf ? `${wf.published_version}` : ''} /></Field>
          <Field label="Channel" hint="where the order comes from">
            <Select value={channel} onChange={(e) => setChannel(e.target.value)}>
              {!usable.some((c) => c.key === channel) && <option value={channel}>{channel} (not allowed for this workflow)</option>}
              {usable.map((c) => <option key={c.key} value={c.key}>{c.name} ({c.key})</option>)}
            </Select>
          </Field>
          <Field label="External reference"><Input value={extRef} onChange={(e) => setExtRef(e.target.value)} placeholder="e.g. ERP-12345" /></Field>
          <Field label="Idempotency key" hint="optional · scoped per channel"><Input value={idem} onChange={(e) => setIdem(e.target.value)} /></Field>
          <p className="text-[11px] text-slate-500">Equivalent API call: <code>POST /api/v1/orders/initiate</code> with <code>{'{workflow_key, payload}'}</code>.</p>
        </div>
        <Field label="Payload (JSON)"><Textarea rows={20} value={payload} onChange={(e) => setPayload(e.target.value)} /></Field>
      </div>
    </Dialog>
  )
}

const ACTIONS: { value: BulkAction; label: string; hint: string }[] = [
  { value: 'retry', label: 'Retry', hint: 'restart failed orders from the stage they failed at' },
  { value: 'resume', label: 'Resume', hint: 're-queue the current stage of stalled orders' },
  { value: 'skip', label: 'Skip stage', hint: 'mark the failed stage skipped and continue with outcome "success"' },
  { value: 'cancel', label: 'Cancel', hint: 'stop the orders' },
]

function BulkDialog({ base, onClose }: { base: Pick<BulkRequest, 'order_ids' | 'filter'>; onClose: (done: boolean) => void }) {
  const qc = useQueryClient()
  const [action, setAction] = useState<BulkAction>('retry')
  const [reason, setReason] = useState('')
  const [compensate, setCompensate] = useState(false)
  const [preview, setPreview] = useState<BulkResult | null>(null)
  const [result, setResult] = useState<BulkResult | null>(null)
  const [busy, setBusy] = useState(false)
  const byIds = !!base.order_ids?.length
  const req = (dry: boolean): BulkRequest => ({ ...base, action, dry_run: dry, max: 500, reason: reason || undefined, compensate: action === 'cancel' ? compensate : undefined })

  useEffect(() => {
    if (byIds) return
    api.bulkOrders(req(true)).then(setPreview).catch((e) => toast.error(e.message))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const run = async () => {
    setBusy(true)
    try {
      const r = await api.bulkOrders(req(false))
      setResult(r)
      qc.invalidateQueries({ queryKey: ['orders'] })
      if (r.failed) toast.warning(r.summary); else toast.success(r.summary)
    } catch (e: any) {
      toast.error(e.message)
    } finally {
      setBusy(false)
    }
  }
  const count = byIds ? base.order_ids!.length : preview?.matched
  const needsReason = action === 'cancel' || action === 'skip'
  return (
    <Dialog open wide onClose={() => onClose(!!result)} title="Bulk action"
      footer={result
        ? <Button variant="primary" onClick={() => onClose(true)}>Done</Button>
        : <><Button variant="outline" onClick={() => onClose(false)}>Cancel</Button>
          <Button variant={action === 'cancel' ? 'danger' : 'primary'} loading={busy} disabled={!count || (needsReason && !reason.trim())} onClick={run}>
            {ACTIONS.find((a) => a.value === action)?.label} {count ?? '…'} order{count === 1 ? '' : 's'}
          </Button></>}>
      {!result ? (
        <div className="space-y-3">
          <p className="text-sm text-slate-600">
            {byIds ? <>Applies to the <b>{count}</b> selected orders.</> : preview ? <><b>{preview.matched}</b> orders match the current filters{preview.matched >= 500 && ' (the first 500)'}.</> : 'Counting matching orders…'}
            {' '}Orders that are not in a state the action allows are reported and left unchanged.
          </p>
          <Field label="Action">
            <Select value={action} onChange={(e) => setAction(e.target.value as BulkAction)}>
              {ACTIONS.map((a) => <option key={a.value} value={a.value}>{a.label}: {a.hint}</option>)}
            </Select>
          </Field>
          <Field label={needsReason ? 'Reason (required, recorded on each order)' : 'Reason (optional)'}>
            <Input value={reason} onChange={(e) => setReason(e.target.value)} placeholder="e.g. partner outage 14:00–14:20 resolved" />
          </Field>
          {action === 'cancel' && <Switch checked={compensate} onChange={setCompensate} label={<span className="text-xs">Run the workflow's compensation stages</span>} />}
        </div>
      ) : (
        <div className="space-y-3 text-sm">
          <p><b>{result.succeeded}</b> succeeded, <b className={result.failed ? 'text-rose-700' : ''}>{result.failed}</b> failed of {result.matched}.</p>
          {!!result.failed && (
            <div className="max-h-72 overflow-auto rounded border border-slate-200">
              <table className="w-full text-xs">
                <thead className="bg-slate-50 text-left text-slate-500"><tr><th className="px-2 py-1">Order</th><th className="px-2 py-1">Why it was left unchanged</th></tr></thead>
                <tbody className="divide-y divide-slate-100">
                  {result.results?.filter((r) => r.error).map((r) => (
                    <tr key={r.order_id}><td className="px-2 py-1"><Link className="font-mono text-indigo-700" to={`/orders/${r.order_id}`}>{r.order_id.slice(0, 8)}</Link></td><td className="px-2 py-1 text-slate-600">{r.error}</td></tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </Dialog>
  )
}
