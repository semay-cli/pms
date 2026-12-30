// Settings tabs for operations: outbound webhooks and the audit log.
import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Pencil, Plus, RotateCcw, Search, Send, Trash2, Webhook as WebhookIcon } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import type { Webhook } from '@/lib/types'
import { Badge, Button, Card, CardHeader, Dialog, Empty, Field, Input, Switch } from '@/components/ui'
import { JsonBlock } from '@/components/common'
import { fmtAgo, fmtDate } from '@/lib/utils'

const EVENT_HINT = 'order.initiated, order.completed, order.failed, order.cancelled, order.retried, order.stalled, stage.completed, stage.failed, stage.recovered, approval.requested, approval.escalated'

type Edit = Partial<Webhook> & { secret?: string; eventsText?: string }

export function Webhooks() {
  const qc = useQueryClient()
  const { data } = useQuery({ queryKey: ['webhooks'], queryFn: api.webhooks })
  const [edit, setEdit] = useState<Edit | null>(null)
  const [open, setOpen] = useState<Webhook | null>(null)

  const save = async () => {
    if (!edit) return
    try {
      const events = (edit.eventsText ?? '').split(',').map((s) => s.trim()).filter(Boolean)
      await api.saveWebhook({ id: edit.id, name: edit.name, url: edit.url, events, enabled: edit.enabled ?? true, description: edit.description ?? '', secret: edit.secret || undefined })
      toast.success('Webhook saved')
      setEdit(null)
      qc.invalidateQueries({ queryKey: ['webhooks'] })
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  const test = async (w: Webhook) => {
    try {
      const r = await api.testWebhook(w.id)
      if (r.ok) toast.success(`${w.name}: HTTP ${r.status_code} in ${r.took_ms} ms`)
      else toast.error(`${w.name}: ${r.error ?? `HTTP ${r.status_code}`}`)
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  const newSecret = () => {
    const b = new Uint8Array(24)
    crypto.getRandomValues(b)
    return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
  }

  return (
    <Card>
      <CardHeader title="Webhooks" subtitle="POST signed lifecycle events to other systems. Delivered at least once, retried with backoff for about 4 hours."
        actions={<Button size="sm" variant="primary" onClick={() => setEdit({ enabled: true, eventsText: 'order.*', secret: newSecret() })}><Plus className="h-3.5 w-3.5" />Add</Button>} />
      {data?.length === 0 && <Empty title="No webhooks">Add one to notify other systems when orders change.</Empty>}
      <div className="divide-y divide-slate-100">
        {data?.map((w) => (
          <div key={w.id} className="flex items-center gap-3 px-5 py-3">
            <WebhookIcon className={`h-4 w-4 ${w.enabled ? 'text-indigo-600' : 'text-slate-400'}`} />
            <div className="min-w-0 flex-1">
              <div className="flex items-center gap-2 text-sm font-medium">{w.name}{!w.enabled && <Badge>disabled</Badge>}</div>
              <div className="truncate font-mono text-[11px] text-slate-500">{w.url}</div>
              <div className="text-[11px] text-slate-500">{w.events.length ? w.events.join(', ') : 'all events'}</div>
            </div>
            <Button size="sm" variant="outline" onClick={() => setOpen(w)}>Deliveries</Button>
            <Button size="sm" variant="outline" onClick={() => test(w)}><Send className="h-3.5 w-3.5" />Test</Button>
            <Button size="icon" variant="ghost" aria-label="Edit" onClick={() => setEdit({ ...w, secret: '', eventsText: w.events.join(', ') })}><Pencil className="h-3.5 w-3.5" /></Button>
            <Button size="icon" variant="ghost" aria-label="Delete" onClick={() => window.confirm(`Delete webhook ${w.name} and its delivery history?`) && api.deleteWebhook(w.id).then(() => qc.invalidateQueries({ queryKey: ['webhooks'] }))}><Trash2 className="h-3.5 w-3.5" /></Button>
          </div>
        ))}
      </div>
      {edit && (
        <Dialog open wide onClose={() => setEdit(null)} title={edit.id ? 'Edit webhook' : 'New webhook'}
          footer={<><Button variant="outline" onClick={() => setEdit(null)}>Cancel</Button><Button variant="primary" onClick={save}>Save</Button></>}>
          <div className="space-y-3">
            <Field label="Name"><Input value={edit.name ?? ''} onChange={(e) => setEdit({ ...edit, name: e.target.value })} /></Field>
            <Field label="URL" hint="https; called through the outbound guard"><Input value={edit.url ?? ''} onChange={(e) => setEdit({ ...edit, url: e.target.value })} className="font-mono text-xs" placeholder="https://erp.example.com/hooks/pms" /></Field>
            <Field label="Events" hint="comma separated; empty = all; order.* = every order event">
              <Input value={edit.eventsText ?? ''} onChange={(e) => setEdit({ ...edit, eventsText: e.target.value })} className="font-mono text-xs" />
            </Field>
            <p className="-mt-1 text-[11px] text-slate-500">Events: {EVENT_HINT}</p>
            <Field label="Signing secret" hint={edit.id ? 'leave blank to keep the current one' : 'copy it now: it is never shown again'}>
              <div className="flex gap-2">
                <Input value={edit.secret ?? ''} onChange={(e) => setEdit({ ...edit, secret: e.target.value })} className="font-mono text-xs" placeholder={edit.id ? '(unchanged)' : ''} />
                <Button variant="outline" onClick={() => setEdit({ ...edit, secret: newSecret() })}>Generate</Button>
              </div>
            </Field>
            <Field label="Description"><Input value={edit.description ?? ''} onChange={(e) => setEdit({ ...edit, description: e.target.value })} /></Field>
            <Switch checked={edit.enabled ?? true} onChange={(v) => setEdit({ ...edit, enabled: v })} label={<span className="text-xs">Enabled</span>} />
            <div className="rounded-md bg-slate-50 p-3 text-[11px] text-slate-600">
              Each request carries <code>X-PMS-Event</code>, <code>X-PMS-Event-Id</code> (dedupe on it) and
              <code> X-PMS-Signature: t=&lt;unix&gt;,v1=&lt;hex HMAC-SHA256(secret, "t.body")&gt;</code>. Reject requests whose timestamp is older than 5 minutes.
            </div>
          </div>
        </Dialog>
      )}
      {open && <Deliveries hook={open} onClose={() => setOpen(null)} />}
    </Card>
  )
}

const DELIVERY_TONE = { delivered: 'green', pending: 'amber', failed: 'red' } as const

function Deliveries({ hook, onClose }: { hook: Webhook; onClose: () => void }) {
  const qc = useQueryClient()
  const [status, setStatus] = useState('')
  const [view, setView] = useState<unknown>(null)
  const { data } = useQuery({ queryKey: ['deliveries', hook.id, status], queryFn: () => api.webhookDeliveries(hook.id, status), refetchInterval: 5000 })
  return (
    <Dialog open wide onClose={onClose} title={`Deliveries: ${hook.name}`}>
      <div className="mb-2 flex gap-1 text-xs">
        {['', 'pending', 'delivered', 'failed'].map((s) => (
          <Button key={s} size="sm" variant={status === s ? 'primary' : 'outline'} onClick={() => setStatus(s)}>{s || 'all'}</Button>
        ))}
      </div>
      <div className="max-h-[60vh] overflow-auto rounded border border-slate-200">
        <table className="w-full text-xs">
          <thead className="sticky top-0 bg-slate-50 text-left text-slate-500">
            <tr><th className="px-2 py-1">Event</th><th className="px-2 py-1">Status</th><th className="px-2 py-1">Attempts</th><th className="px-2 py-1">Last answer</th><th className="px-2 py-1">Created</th><th /></tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {data?.map((d) => (
              <tr key={d.id}>
                <td className="px-2 py-1 font-mono"><button className="text-indigo-700 hover:underline" onClick={() => setView(d.payload)}>{d.event}</button></td>
                <td className="px-2 py-1"><Badge tone={DELIVERY_TONE[d.status]}>{d.status}</Badge></td>
                <td className="px-2 py-1">{d.attempts}</td>
                <td className="max-w-xs truncate px-2 py-1 text-slate-600" title={d.last_error}>{d.last_status_code ? `HTTP ${d.last_status_code}` : ''} {d.last_error}</td>
                <td className="px-2 py-1 text-slate-500" title={fmtDate(d.created_at)}>{fmtAgo(d.created_at)}</td>
                <td className="px-2 py-1 text-right">
                  {d.status !== 'pending' && <Button size="sm" variant="ghost" onClick={() => api.redeliver(d.id).then(() => { toast.success('Queued again'); qc.invalidateQueries({ queryKey: ['deliveries', hook.id] }) })}><RotateCcw className="h-3 w-3" />Redeliver</Button>}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {data?.length === 0 && <Empty title="No deliveries yet" />}
      </div>
      {view !== null && <div className="mt-3"><JsonBlock title="Payload" data={view} /></div>}
    </Dialog>
  )
}

export function AuditLog() {
  const [q, setQ] = useState('')
  const [search, setSearch] = useState('')
  const [actor, setActor] = useState('')
  const { data, isFetching } = useQuery({ queryKey: ['audit', search, actor], queryFn: () => api.audit({ q: search, actor, limit: 200 }) })
  const tone = (s: number) => (s >= 500 ? 'red' : s >= 400 ? 'amber' : 'green')
  return (
    <Card>
      <CardHeader title="Audit log" subtitle="Every change made through the API: who, what, when and the result. Request bodies are not stored." />
      <div className="flex flex-wrap items-center gap-2 border-b border-slate-100 p-3">
        <form className="relative" onSubmit={(e) => { e.preventDefault(); setSearch(q) }}>
          <Search className="absolute left-2.5 top-2.5 h-4 w-4 text-slate-400" />
          <Input value={q} onChange={(e) => setQ(e.target.value)} placeholder="Route, path or id" className="w-72 pl-8" />
        </form>
        <Input value={actor} onChange={(e) => setActor(e.target.value)} placeholder="Actor (exact)" className="w-48" />
        {isFetching && <span className="text-xs text-slate-400">loading…</span>}
      </div>
      <div className="max-h-[65vh] overflow-auto">
        <table className="w-full text-xs">
          <thead className="sticky top-0 bg-slate-50 text-left text-[11px] uppercase tracking-wide text-slate-500">
            <tr><th className="px-4 py-2">When</th><th className="px-2 py-2">Actor</th><th className="px-2 py-2">Action</th><th className="px-2 py-2">Target</th><th className="px-2 py-2">Result</th></tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {data?.map((a) => (
              <tr key={a.id} className="align-top">
                <td className="whitespace-nowrap px-4 py-1.5 text-slate-500" title={fmtDate(a.at)}>{fmtAgo(a.at)}</td>
                <td className="px-2 py-1.5">{a.actor || '—'}</td>
                <td className="px-2 py-1.5 font-mono"><span className="font-semibold">{a.method}</span> {a.route.replace('/api/v1', '')}</td>
                <td className="px-2 py-1.5 font-mono text-slate-500">{a.target ? Object.values(a.target).join(' · ') : ''}</td>
                <td className="px-2 py-1.5"><Badge tone={tone(a.status)}>{a.status}</Badge></td>
              </tr>
            ))}
          </tbody>
        </table>
        {data?.length === 0 && <Empty title="Nothing recorded yet" />}
      </div>
    </Card>
  )
}
