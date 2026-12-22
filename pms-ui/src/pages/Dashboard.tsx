import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { Activity, CheckCircle2, Clock, Inbox, XCircle, Workflow } from 'lucide-react'
import { api } from '@/lib/api'
import { Card, CardHeader, PageHeader } from '@/components/ui'
import { StatusBadge } from '@/components/common'
import { fmtAgo } from '@/lib/utils'

export function Dashboard() {
  const { data: stats } = useQuery({ queryKey: ['stats'], queryFn: api.stats, refetchInterval: 5000 })
  const { data: recent } = useQuery({ queryKey: ['orders', 'recent'], queryFn: () => api.orders({ limit: 8 }), refetchInterval: 5000 })
  const s = stats?.by_status ?? {}
  const tiles = [
    { label: 'Running', value: (s.RUNNING ?? 0) + (s.PENDING ?? 0) + (s.WAITING ?? 0), icon: Activity, tone: 'text-sky-600 bg-sky-50' },
    { label: 'Awaiting approval', value: stats?.pending_approvals ?? 0, icon: Inbox, tone: 'text-amber-600 bg-amber-50', to: '/approvals' },
    { label: 'Completed', value: s.COMPLETED ?? 0, icon: CheckCircle2, tone: 'text-emerald-600 bg-emerald-50' },
    { label: 'Failed', value: s.FAILED ?? 0, icon: XCircle, tone: 'text-rose-600 bg-rose-50', to: '/orders?status=FAILED' },
    { label: 'Orders (24h)', value: stats?.last_24h ?? 0, icon: Clock, tone: 'text-violet-600 bg-violet-50' },
    { label: 'Workflows', value: stats?.workflows ?? 0, icon: Workflow, tone: 'text-indigo-600 bg-indigo-50', to: '/workflows' },
  ]
  return (
    <div className="mx-auto max-w-6xl p-6">
      <PageHeader title="Dashboard" subtitle="Live overview of order execution across all workflows" />
      <div className="grid grid-cols-2 gap-3 md:grid-cols-3 lg:grid-cols-6">
        {tiles.map((t) => {
          const body = (
            <Card className="p-4 transition hover:shadow-md">
              <div className={`mb-3 inline-flex rounded-lg p-2 ${t.tone}`}><t.icon className="h-4 w-4" /></div>
              <div className="text-2xl font-semibold tabular-nums">{t.value}</div>
              <div className="text-xs text-slate-500">{t.label}</div>
            </Card>
          )
          return t.to ? <Link key={t.label} to={t.to}>{body}</Link> : <div key={t.label}>{body}</div>
        })}
      </div>
      {stats?.by_channel && Object.keys(stats.by_channel).length > 0 && (
        <Card className="mt-6">
          <CardHeader title="Orders by channel" subtitle="Where orders were initiated from (all time)" />
          <div className="flex flex-wrap gap-2 p-4">
            {Object.entries(stats.by_channel).sort((a, b) => b[1] - a[1]).map(([ch, n]) => (
              <Link key={ch} to={`/orders?channel=${encodeURIComponent(ch)}`} className="rounded-lg border border-slate-200 px-3 py-2 hover:bg-slate-50">
                <div className="text-lg font-semibold tabular-nums">{n}</div>
                <div className="font-mono text-[11px] text-slate-500">{ch}</div>
              </Link>
            ))}
          </div>
        </Card>
      )}
      <Card className="mt-6">
        <CardHeader title="Recent orders" actions={<Link to="/orders" className="text-xs font-medium text-indigo-600">View all →</Link>} />
        <table className="w-full text-sm">
          <tbody className="divide-y divide-slate-100">
            {recent?.items.map((o) => (
              <tr key={o.id} className="hover:bg-slate-50">
                <td className="px-5 py-2.5"><Link to={`/orders/${o.id}`} className="font-mono text-xs font-medium text-indigo-700">{o.reference}</Link></td>
                <td className="px-3 py-2.5 text-xs text-slate-600">{o.workflow_key} <span className="text-slate-400">v{o.version}</span></td>
                <td className="px-3 py-2.5"><StatusBadge status={o.status} /></td>
                <td className="px-3 py-2.5 font-mono text-xs text-slate-500">{o.current_stage_key}</td>
                <td className="px-5 py-2.5 text-right text-xs text-slate-400">{fmtAgo(o.created_at)}</td>
              </tr>
            ))}
            {recent?.items.length === 0 && (
              <tr><td className="px-5 py-8 text-center text-sm text-slate-500">No orders yet. Open <Link to="/orders" className="text-indigo-600">Orders</Link> and start one against the demo workflow.</td></tr>
            )}
          </tbody>
        </table>
      </Card>
    </div>
  )
}
