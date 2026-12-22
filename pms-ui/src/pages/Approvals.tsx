import { useState } from 'react'
import { Link } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Clock, Inbox, X } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { useAuth } from '@/lib/auth'
import type { ApprovalTask } from '@/lib/types'
import { fmtAgo, fmtDate, pretty } from '@/lib/utils'
import { Button, Card, Empty, PageHeader, Tabs, Textarea } from '@/components/ui'
import { StatusBadge } from '@/components/common'

export function Approvals() {
  const [tab, setTab] = useState<'pending' | 'all'>('pending')
  const { data, isLoading } = useQuery({ queryKey: ['approvals', tab], queryFn: () => api.approvals(tab, tab === 'pending'), refetchInterval: 4000 })
  return (
    <div className="mx-auto max-w-5xl p-6">
      <PageHeader title="Approval inbox" subtitle="Human-in-the-loop tasks waiting for your decision (filtered by your roles)" />
      <Tabs value={tab} onChange={setTab} className="mb-4" tabs={[{ value: 'pending', label: 'Pending' }, { value: 'all', label: 'History' }]} />
      {!isLoading && data?.length === 0 && <Card><Empty icon={<Inbox className="h-10 w-10" />} title={tab === 'pending' ? 'Nothing to approve' : 'No approval history'}>Tasks appear here when an order reaches a “Waiting for Approval” stage.</Empty></Card>}
      <div className="space-y-3">
        {data?.map((t) => (tab === 'pending' ? <TaskCard key={t.id} t={t} /> : <HistoryRow key={t.id} t={t} />))}
      </div>
    </div>
  )
}

function TaskCard({ t }: { t: ApprovalTask }) {
  const qc = useQueryClient()
  const { hasRole } = useAuth()
  const [comment, setComment] = useState('')
  const [busy, setBusy] = useState<'' | 'approve' | 'reject'>('')
  const canDecide = hasRole(...t.approver_roles)
  const decide = async (d: 'approve' | 'reject') => {
    if (t.require_comment && !comment.trim()) return toast.error('A comment is required')
    setBusy(d)
    try {
      await api.decide(t.id, d, comment)
      toast.success(d === 'approve' ? 'Approved — the order continues' : 'Rejected')
      qc.invalidateQueries({ queryKey: ['approvals'] })
    } catch (e: any) {
      toast.error(e.message)
    } finally {
      setBusy('')
    }
  }
  return (
    <Card className="overflow-hidden">
      <div className="flex flex-wrap items-start justify-between gap-2 border-b border-slate-100 bg-amber-50/40 px-5 py-3">
        <div>
          <div className="text-sm font-semibold">{t.title}</div>
          <div className="mt-0.5 text-xs text-slate-500">
            <Link to={`/orders/${t.order_id}`} className="font-mono text-indigo-700">{t.order_reference}</Link> · {t.workflow_key} · stage <code>{t.stage_key}</code> · requested {fmtAgo(t.created_at)}
          </div>
        </div>
        <div className="flex items-center gap-2 text-xs text-slate-500">
          {t.due_at && <span className="flex items-center gap-1"><Clock className="h-3.5 w-3.5" />due {fmtDate(t.due_at)}</span>}
          <span>roles: {t.approver_roles.join(', ')}</span>
        </div>
      </div>
      <div className="grid gap-4 p-5 md:grid-cols-[1fr_280px]">
        <div>
          {t.instructions && <p className="mb-3 whitespace-pre-wrap text-sm text-slate-700">{t.instructions}</p>}
          {t.display.length > 0 && (
            <dl className="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1.5 rounded-lg bg-slate-50 p-3 text-sm">
              {t.display.map((f) => (
                <div key={f.label} className="contents">
                  <dt className="text-xs font-medium text-slate-500">{f.label}</dt>
                  <dd className="break-all font-mono text-xs text-slate-900">{typeof f.value === 'object' && f.value !== null ? pretty(f.value) : String(f.value ?? '—')}</dd>
                </div>
              ))}
            </dl>
          )}
        </div>
        <div className="space-y-2">
          <Textarea rows={4} value={comment} onChange={(e) => setComment(e.target.value)} placeholder={t.require_comment ? 'Comment (required)' : 'Comment (optional)'} className="font-sans text-sm" disabled={!canDecide} />
          <div className="flex gap-2">
            <Button variant="success" className="flex-1" loading={busy === 'approve'} disabled={!canDecide} onClick={() => decide('approve')}><Check className="h-4 w-4" />Approve</Button>
            <Button variant="danger" className="flex-1" loading={busy === 'reject'} disabled={!canDecide} onClick={() => decide('reject')}><X className="h-4 w-4" />Reject</Button>
          </div>
          {!canDecide && <p className="text-[11px] text-slate-500">You need one of: {t.approver_roles.join(', ')}</p>}
        </div>
      </div>
    </Card>
  )
}

function HistoryRow({ t }: { t: ApprovalTask }) {
  return (
    <Card className="flex flex-wrap items-center gap-3 px-5 py-3 text-sm">
      <StatusBadge status={t.status} />
      <span className="font-medium">{t.title}</span>
      <Link to={`/orders/${t.order_id}`} className="font-mono text-xs text-indigo-700">{t.order_reference}</Link>
      <span className="ml-auto text-xs text-slate-500">{t.decided_by && <>by <b>{t.decided_by}</b> · </>}{fmtDate(t.decided_at ?? t.created_at)}</span>
      {t.comment && <div className="w-full text-xs text-slate-600">“{t.comment}”</div>}
    </Card>
  )
}
