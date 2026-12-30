import { NavLink, Outlet } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { LayoutDashboard, Workflow, PackageSearch, Inbox, Settings, LogOut, ShieldCheck, ShieldOff, BookOpen, Gauge } from 'lucide-react'
import { useAuth } from '@/lib/auth'
import { api } from '@/lib/api'
import { cn } from '@/lib/utils'

export function Layout() {
  const { principal, authEnabled, logout, hasRole } = useAuth()
  const { data: approvals } = useQuery({ queryKey: ['approvals', 'pending', 'mine'], queryFn: () => api.approvals('pending', true), refetchInterval: 5000, enabled: hasRole('approver', 'operator') })
  const { data: cfg } = useQuery({ queryKey: ['public-config'], queryFn: api.config, staleTime: Infinity })
  const nav = [
    { to: '/', label: 'Dashboard', icon: LayoutDashboard, show: true, end: true },
    { to: '/workflows', label: 'Workflows', icon: Workflow, show: hasRole('operator', 'approver', 'api_client') },
    { to: '/orders', label: 'Orders', icon: PackageSearch, show: hasRole('operator', 'approver', 'api_client') },
    { to: '/approvals', label: 'Approvals', icon: Inbox, show: hasRole('approver', 'operator'), badge: approvals?.length },
    { to: '/monitoring', label: 'Monitoring', icon: Gauge, show: hasRole('workflow_admin') },
    { to: '/settings', label: 'Settings', icon: Settings, show: hasRole('workflow_admin') },
  ]
  return (
    <div className="flex h-full">
      <aside className="flex w-56 shrink-0 flex-col border-r border-slate-200 bg-white">
        <div className="flex items-center gap-2.5 px-4 py-4">
          <img src="/favicon.svg" className="h-7 w-7" alt="" />
          <div>
            <div className="text-sm font-semibold leading-tight">PMS</div>
            <div className="text-[10.5px] text-slate-500">Workflow Engine</div>
          </div>
        </div>
        <nav className="flex-1 space-y-0.5 px-2">
          {nav.filter((n) => n.show).map((n) => (
            <NavLink
              key={n.to}
              to={n.to}
              end={n.end}
              className={({ isActive }) => cn('flex items-center gap-2.5 rounded-md px-2.5 py-1.5 text-sm transition', isActive ? 'bg-indigo-50 font-medium text-indigo-700' : 'text-slate-600 hover:bg-slate-100')}
            >
              <n.icon className="h-4 w-4" />
              <span className="flex-1">{n.label}</span>
              {!!n.badge && <span className="rounded-full bg-amber-500 px-1.5 text-[10px] font-semibold text-white">{n.badge}</span>}
            </NavLink>
          ))}
          {cfg?.api_docs && (
            <a href="/api/docs" target="_blank" rel="noreferrer" className="flex items-center gap-2.5 rounded-md px-2.5 py-1.5 text-sm text-slate-600 hover:bg-slate-100">
              <BookOpen className="h-4 w-4" />API docs
            </a>
          )}
        </nav>
        <div className="border-t border-slate-100 p-3">
          <div className="flex items-center gap-1.5 text-[11px] text-slate-500">
            {authEnabled ? <ShieldCheck className="h-3.5 w-3.5 text-emerald-600" /> : <ShieldOff className="h-3.5 w-3.5 text-amber-600" />}
            {authEnabled ? 'Signed in' : 'Auth disabled (dev)'}
          </div>
          <div className="mt-1.5 truncate text-sm font-medium">{principal?.name || principal?.username}</div>
          <div className="mt-1 flex flex-wrap gap-1">
            {principal?.roles.filter((r) => ['workflow_admin', 'approver', 'operator', 'api_client'].includes(r)).map((r) => (
              <span key={r} className="rounded bg-slate-100 px-1.5 py-px text-[9.5px] text-slate-600">{r}</span>
            ))}
          </div>
          {authEnabled && (
            <button onClick={logout} className="mt-2 flex items-center gap-1 text-xs text-slate-500 hover:text-slate-900"><LogOut className="h-3.5 w-3.5" />Sign out</button>
          )}
        </div>
      </aside>
      <main className="min-w-0 flex-1 overflow-y-auto">
        <Outlet />
      </main>
    </div>
  )
}
