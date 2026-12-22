import { useState, type ReactNode } from 'react'
import { ChevronDown, ChevronRight, Copy, Check, Globe, FileCode2, Database, GitBranch, UserCheck, Cog, Box } from 'lucide-react'
import { Badge, type Tone } from './ui'
import { cn } from '@/lib/utils'

const statusTone: Record<string, Tone> = {
  PENDING: 'slate', RUNNING: 'blue', WAITING_APPROVAL: 'amber', WAITING: 'violet', COMPLETED: 'green',
  FAILED: 'red', CANCELLED: 'slate', SKIPPED: 'slate', RETRYING: 'amber',
  pending: 'amber', approved: 'green', rejected: 'red', expired: 'slate', cancelled: 'slate',
  draft: 'amber', published: 'green', archived: 'slate',
}

export function StatusBadge({ status, className }: { status: string; className?: string }) {
  const tone = statusTone[status] ?? 'slate'
  return (
    <Badge tone={tone} className={className}>
      {(status === 'RUNNING' || status === 'RETRYING') && <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-current" />}
      {status.replace(/_/g, ' ')}
    </Badge>
  )
}

export const stageMeta: Record<string, { label: string; icon: typeof Globe; color: string; ring: string; bg: string }> = {
  rest: { label: 'REST API', icon: Globe, color: 'text-sky-600', ring: 'ring-sky-200', bg: 'bg-sky-50' },
  soap: { label: 'SOAP', icon: FileCode2, color: 'text-violet-600', ring: 'ring-violet-200', bg: 'bg-violet-50' },
  database: { label: 'Database', icon: Database, color: 'text-emerald-600', ring: 'ring-emerald-200', bg: 'bg-emerald-50' },
  decision: { label: 'Decision', icon: GitBranch, color: 'text-amber-600', ring: 'ring-amber-200', bg: 'bg-amber-50' },
  approval: { label: 'Approval', icon: UserCheck, color: 'text-rose-600', ring: 'ring-rose-200', bg: 'bg-rose-50' },
  automatic: { label: 'Automatic', icon: Cog, color: 'text-slate-600', ring: 'ring-slate-200', bg: 'bg-slate-100' },
}
export const metaFor = (t: string) => stageMeta[t] ?? { label: t, icon: Box, color: 'text-slate-600', ring: 'ring-slate-200', bg: 'bg-slate-100' }

export function StageIcon({ type, className }: { type: string; className?: string }) {
  const m = metaFor(type)
  const Icon = m.icon
  return (
    <span className={cn('inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md ring-1', m.bg, m.ring, className)}>
      <Icon className={cn('h-4 w-4', m.color)} />
    </span>
  )
}

export function CopyButton({ text }: { text: string }) {
  const [ok, setOk] = useState(false)
  return (
    <button
      type="button"
      className="rounded p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
      onClick={() => {
        void navigator.clipboard.writeText(text)
        setOk(true)
        setTimeout(() => setOk(false), 1200)
      }}
      title="Copy"
    >
      {ok ? <Check className="h-3.5 w-3.5 text-emerald-600" /> : <Copy className="h-3.5 w-3.5" />}
    </button>
  )
}

/** Collapsible JSON tree. onPick (optional) makes leaf/object paths clickable. */
export function JsonTree({ data, onPick, rootPath = '$', initiallyOpen = 2 }: { data: unknown; onPick?: (path: string, value: unknown) => void; rootPath?: string; initiallyOpen?: number }) {
  if (data === undefined) return <span className="text-xs text-slate-400">—</span>
  return (
    <div className="font-mono text-[11.5px] leading-5">
      <Node k={null} v={data} path={rootPath} depth={0} open={initiallyOpen} onPick={onPick} />
    </div>
  )
}

function childPath(base: string, k: string | number) {
  if (typeof k === 'number') return `${base}[${k}]`
  return /^[A-Za-z_@#][\w@#-]*$/.test(k) ? `${base}.${k}` : `${base}['${k}']`
}

function Node({ k, v, path, depth, open, onPick }: { k: string | number | null; v: unknown; path: string; depth: number; open: number; onPick?: (p: string, v: unknown) => void }) {
  const [expanded, setExpanded] = useState(depth < open)
  const isObj = v !== null && typeof v === 'object'
  const label = k === null ? null : (
    <span
      className={cn('text-indigo-700', onPick && 'cursor-pointer rounded px-0.5 hover:bg-indigo-100')}
      onClick={onPick ? (e) => { e.stopPropagation(); onPick(path, v) } : undefined}
      title={onPick ? `Use ${path}` : path}
    >
      {typeof k === 'number' ? k : `"${k}"`}
    </span>
  )
  if (!isObj) {
    return (
      <div style={{ paddingLeft: depth * 14 }} className="whitespace-pre-wrap break-all">
        {label}{label && <span className="text-slate-400">: </span>}
        <Scalar v={v} />
      </div>
    )
  }
  const entries: [string | number, unknown][] = Array.isArray(v) ? v.map((x, i) => [i, x]) : Object.entries(v as object)
  const [o, c] = Array.isArray(v) ? ['[', ']'] : ['{', '}']
  return (
    <div>
      <div style={{ paddingLeft: depth * 14 }} className="flex cursor-pointer items-center hover:bg-slate-50" onClick={() => setExpanded(!expanded)}>
        {expanded ? <ChevronDown className="-ml-3.5 h-3.5 w-3.5 text-slate-400" /> : <ChevronRight className="-ml-3.5 h-3.5 w-3.5 text-slate-400" />}
        {label}{label && <span className="text-slate-400">: </span>}
        <span className="text-slate-500">{o}</span>
        {!expanded && <span className="text-slate-400"> {entries.length} {Array.isArray(v) ? 'items' : 'keys'} {c}</span>}
      </div>
      {expanded && (
        <>
          {entries.map(([ck, cv]) => (
            <Node key={String(ck)} k={ck} v={cv} path={childPath(path, ck)} depth={depth + 1} open={open} onPick={onPick} />
          ))}
          <div style={{ paddingLeft: depth * 14 }} className="text-slate-500">{c}</div>
        </>
      )}
    </div>
  )
}

function Scalar({ v }: { v: unknown }) {
  if (v === null) return <span className="text-slate-400">null</span>
  if (typeof v === 'string') return <span className="text-emerald-700">"{v}"</span>
  if (typeof v === 'number') return <span className="text-sky-700">{v}</span>
  if (typeof v === 'boolean') return <span className="text-amber-700">{String(v)}</span>
  return <span>{String(v)}</span>
}

export function JsonBlock({ title, data, actions, className, onPick, rootPath }: { title?: ReactNode; data: unknown; actions?: ReactNode; className?: string; onPick?: (p: string, v: unknown) => void; rootPath?: string }) {
  const text = typeof data === 'string' ? data : JSON.stringify(data, null, 2)
  return (
    <div className={cn('flex min-w-0 flex-col rounded-lg border border-slate-200 bg-white', className)}>
      {title !== undefined && (
        <div className="flex items-center justify-between border-b border-slate-100 px-3 py-1.5">
          <span className="text-[11px] font-semibold uppercase tracking-wide text-slate-500">{title}</span>
          <div className="flex items-center gap-1">{actions}{data !== undefined && <CopyButton text={text ?? ''} />}</div>
        </div>
      )}
      <div className="scroll-thin max-h-[420px] overflow-auto px-3 py-2">
        {typeof data === 'string' ? <pre className="whitespace-pre-wrap break-all font-mono text-[11.5px] text-slate-700">{data}</pre> : <JsonTree data={data} onPick={onPick} rootPath={rootPath} />}
      </div>
    </div>
  )
}
