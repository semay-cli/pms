// Visual variable picker + template-aware inputs. Variables available to the
// stage being edited are provided through VarsContext by the stage drawer.
import { createContext, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { Braces, Plus, Search, Trash2 } from 'lucide-react'
import type { VarEntry } from '@/lib/variables'
import type { KV, Mapping } from '@/lib/types'
import { cn } from '@/lib/utils'
import { Button, Input, Textarea } from './ui'

export const VarsContext = createContext<VarEntry[]>([])
export const useVars = () => useContext(VarsContext)

export function VariablePicker({ onPick, className, label }: { onPick: (path: string) => void; className?: string; label?: string }) {
  const vars = useVars()
  const [open, setOpen] = useState(false)
  const [q, setQ] = useState('')
  const ref = useRef<HTMLDivElement>(null)
  const pop = useRef<HTMLDivElement>(null)
  const [pos, setPos] = useState<{ left: number; top: number; maxH: number } | null>(null)
  useEffect(() => {
    if (!open) return
    const h = (e: MouseEvent) => {
      const t = e.target as Node
      if (ref.current?.contains(t) || pop.current?.contains(t)) return
      setOpen(false)
    }
    const close = (e: Event) => { if (!pop.current?.contains(e.target as Node)) setOpen(false) }
    document.addEventListener('mousedown', h)
    window.addEventListener('resize', close)
    document.addEventListener('scroll', close, true)
    return () => {
      document.removeEventListener('mousedown', h)
      window.removeEventListener('resize', close)
      document.removeEventListener('scroll', close, true)
    }
  }, [open])
  // The popup is portalled to <body> with fixed positioning so a panel edge or
  // scroll container can never clip it; it is kept inside the viewport.
  useLayoutEffect(() => {
    if (!open || !ref.current) return
    const r = ref.current.getBoundingClientRect()
    const W = Math.min(420, window.innerWidth - 16)
    const left = Math.min(Math.max(8, r.right - W), window.innerWidth - W - 8)
    const below = window.innerHeight - r.bottom - 12
    const above = r.top - 12
    const maxH = Math.min(380, Math.max(below, above))
    const top = below >= 240 || below >= above ? r.bottom + 4 : Math.max(8, r.top - 4 - maxH)
    setPos({ left, top, maxH })
  }, [open])
  const groups = useMemo(() => {
    const f = q.trim().toLowerCase()
    const m = new Map<string, VarEntry[]>()
    for (const v of vars) {
      if (f && !v.path.toLowerCase().includes(f) && !(v.preview ?? '').toLowerCase().includes(f)) continue
      m.set(v.group, [...(m.get(v.group) ?? []), v])
    }
    return [...m.entries()]
  }, [vars, q])

  return (
    <div className={cn('relative shrink-0', className)} ref={ref}>
      <button
        type="button"
        title="Insert variable"
        onClick={() => setOpen(!open)}
        className="inline-flex h-7 shrink-0 items-center gap-1 rounded-md border border-indigo-200 bg-indigo-50 px-1.5 text-[11px] font-medium text-indigo-700 hover:bg-indigo-100"
      >
        <Braces className="h-3.5 w-3.5" />{label}
      </button>
      {open && pos && createPortal(
        <div ref={pop} style={{ left: pos.left, top: pos.top, width: Math.min(420, window.innerWidth - 16), maxHeight: pos.maxH }}
          className="fixed z-[60] flex flex-col rounded-lg border border-slate-200 bg-white shadow-xl">
          <div className="flex items-center gap-2 border-b border-slate-100 px-2.5 py-2">
            <Search className="h-3.5 w-3.5 text-slate-400" />
            <input autoFocus value={q} onChange={(e) => setQ(e.target.value)} placeholder="Search order fields, stage outputs, variables…" className="w-full text-xs outline-none" />
          </div>
          <div className="scroll-thin min-h-0 flex-1 overflow-y-auto py-1">
            {groups.length === 0 && <div className="px-3 py-4 text-center text-xs text-slate-400">No variables</div>}
            {groups.map(([g, items]) => (
              <div key={g}>
                <div className="sticky top-0 bg-slate-50 px-3 py-1 text-[10px] font-semibold uppercase tracking-wide text-slate-500">{g}</div>
                {items.map((v) => (
                  <button
                    type="button"
                    key={v.path}
                    onClick={() => { onPick(v.path); setOpen(false); setQ('') }}
                    className="flex w-full items-center justify-between gap-3 px-3 py-1 text-left hover:bg-indigo-50"
                  >
                    <span className="truncate font-mono text-[11px] text-slate-800">{v.path}</span>
                    <span className="flex shrink-0 items-center gap-1.5">
                      {v.preview && <span className="max-w-32 truncate font-mono text-[10px] text-slate-400">{v.preview}</span>}
                      <span className="rounded bg-slate-100 px-1 text-[9px] uppercase text-slate-500">{v.type}</span>
                    </span>
                  </button>
                ))}
              </div>
            ))}
          </div>
          <div className="border-t border-slate-100 px-3 py-1.5 text-[10px] text-slate-400">
            Filters: <code>{'{{x | default:"n/a"}}'}</code> <code>| upper</code> <code>| json</code> <code>| length</code> <code>| pluck:field</code> <code>| sum</code>
          </div>
        </div>,
        document.body,
      )}
    </div>
  )
}

const refRe = /\{\{\s*(.*?)\s*\}\}/g

/** Names bound by loops in a template ($map "$as" and {{#each … as x}}), plus item/loop. */
function loopNames(value: string) {
  const names = new Set(['item', 'loop'])
  for (const m of value.matchAll(/"\$as"\s*:\s*"(\w+)"/g)) names.add(m[1])
  for (const m of value.matchAll(/\{\{\s*#each\s+.+?\s+as\s+(\w+)/g)) names.add(m[1])
  return names
}

function unknownRefs(value: string, vars: VarEntry[]) {
  if (!vars.length) return []
  const known = new Set(vars.map((v) => v.path))
  const loops = loopNames(value)
  const res: string[] = []
  for (const m of value.matchAll(refRe)) {
    const head = m[1].split('|')[0].trim()
    if (!head || /^["'\d#/]/.test(head) || head.startsWith('fn.') || head.startsWith('$') || ['true', 'false', 'null'].includes(head)) continue
    if (known.has(head) || [...known].some((k) => head.startsWith(k + '.'))) continue
    if (loops.has(head.split(/[.[]/)[0])) continue
    const norm = head.replace(/\[\d+\]/g, '[0]')
    const ok = known.has(norm) || [...known].some((k) => norm.startsWith(k + '.') || norm.startsWith(k + '['))
    if (!ok) res.push(head)
  }
  return res
}

/**
 * Text input / textarea with an "insert variable" button. mode="template"
 * inserts {{path}} at the cursor; mode="path" replaces the value with the bare path.
 */
export function TemplateField({ value, onChange, multiline, rows = 4, placeholder, mode = 'template', className, disabled, mono = true }: {
  value: string
  onChange: (v: string) => void
  multiline?: boolean
  rows?: number
  placeholder?: string
  mode?: 'template' | 'path'
  className?: string
  disabled?: boolean
  mono?: boolean
}) {
  const vars = useVars()
  const ref = useRef<HTMLInputElement & HTMLTextAreaElement>(null)
  const insert = (path: string) => {
    if (mode === 'path') return onChange(path)
    const el = ref.current
    const token = `{{${path}}}`
    if (!el) return onChange(value + token)
    const s = el.selectionStart ?? value.length
    const e = el.selectionEnd ?? value.length
    const next = value.slice(0, s) + token + value.slice(e)
    onChange(next)
    requestAnimationFrame(() => {
      el.focus()
      el.setSelectionRange(s + token.length, s + token.length)
    })
  }
  const unknown = mode === 'template' ? unknownRefs(value ?? '', vars) : []
  return (
    <div className={className}>
      <div className="relative flex items-start gap-1.5">
        {multiline ? (
          <Textarea ref={ref} rows={rows} value={value ?? ''} disabled={disabled} placeholder={placeholder} onChange={(e) => onChange(e.target.value)} className="min-w-0 flex-1" spellCheck={false} />
        ) : (
          <Input ref={ref} value={value ?? ''} disabled={disabled} placeholder={placeholder} onChange={(e) => onChange(e.target.value)} className={cn('h-8 min-w-0 flex-1', mono && 'font-mono text-xs')} spellCheck={false} />
        )}
        {!disabled && <VariablePicker onPick={insert} className="mt-0.5" />}
      </div>
      {unknown.length > 0 && (
        <div className="mt-1 text-[10.5px] text-amber-700">Not found in upstream sample: {unknown.map((u) => <code key={u} className="mr-1 rounded bg-amber-50 px-1">{u}</code>)}</div>
      )}
    </div>
  )
}

/** Key-value mapper (headers, query params, body mapping, metadata). */
export function KVEditor({ rows, onChange, keyPlaceholder = 'key', valuePlaceholder = 'value, path or {{template}}', disabled, keyLabel = 'Key', valueLabel = 'Value / source' }: {
  rows: KV[]
  onChange: (rows: KV[]) => void
  keyPlaceholder?: string
  valuePlaceholder?: string
  disabled?: boolean
  keyLabel?: string
  valueLabel?: string
}) {
  const list = rows ?? []
  const set = (i: number, patch: Partial<KV>) => onChange(list.map((r, j) => (j === i ? { ...r, ...patch } : r)))
  return (
    <div className="space-y-1.5">
      {list.length > 0 && (
        <div className="grid grid-cols-[minmax(0,2fr)_minmax(0,3fr)_28px] gap-1.5 text-[10px] font-medium uppercase tracking-wide text-slate-400">
          <span>{keyLabel}</span><span>{valueLabel}</span><span />
        </div>
      )}
      {list.map((r, i) => (
        <div key={i} className="grid grid-cols-[minmax(0,2fr)_minmax(0,3fr)_28px] items-start gap-1.5">
          <Input value={r.key} disabled={disabled} placeholder={keyPlaceholder} onChange={(e) => set(i, { key: e.target.value })} className="h-8 font-mono text-xs" />
          <TemplateField value={r.value} disabled={disabled} placeholder={valuePlaceholder} onChange={(v) => set(i, { value: v })} />
          {!disabled && (
            <button type="button" onClick={() => onChange(list.filter((_, j) => j !== i))} className="mt-1 rounded p-1 text-slate-400 hover:bg-rose-50 hover:text-rose-600"><Trash2 className="h-3.5 w-3.5" /></button>
          )}
        </div>
      ))}
      {!disabled && (
        <Button type="button" size="sm" variant="ghost" onClick={() => onChange([...list, { key: '', value: '' }])}><Plus className="h-3.5 w-3.5" />Add row</Button>
      )}
    </div>
  )
}

/**
 * Default value text <-> JSON value. Valid JSON becomes that value (0, true,
 * null, {"a":1}, "quoted"); anything else is a plain string (n/a). Strings are
 * shown unquoted unless they would read back as something else ("123", "").
 * parseDefault(formatDefault(v)) always gives v back.
 */
function parseDefault(text: string): unknown {
  if (!text.trim()) return undefined
  try { return JSON.parse(text) } catch { return text }
}

function formatDefault(v: unknown): string {
  if (v === undefined) return ''
  if (typeof v === 'string') {
    if (v.trim() === '') return JSON.stringify(v)
    try { JSON.parse(v); return JSON.stringify(v) } catch { return v }
  }
  return JSON.stringify(v)
}

const sameValue = (a: unknown, b: unknown) => a === b || JSON.stringify(a) === JSON.stringify(b)

/**
 * Keeps the text exactly as typed while editing (no re-formatting per
 * keystroke) and reports the parsed value. Re-syncs only when the value is
 * changed from outside (another stage selected, undo, reload).
 */
function DefaultValueInput({ value, onChange, disabled }: { value: unknown; onChange: (v: unknown) => void; disabled?: boolean }) {
  const [text, setText] = useState(() => formatDefault(value))
  useEffect(() => {
    if (!sameValue(parseDefault(text), value)) setText(formatDefault(value))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value])
  const parsed = parseDefault(text)
  const kind = parsed === undefined ? '' : parsed === null ? 'null' : Array.isArray(parsed) ? 'array' : typeof parsed
  return (
    <Input
      value={text}
      disabled={disabled}
      placeholder="e.g. 0 or n/a"
      title={kind ? `Default (${kind}). Valid JSON is used as JSON; anything else as text. Quote it ("123") to force text.` : 'No default'}
      onChange={(e) => { setText(e.target.value); onChange(parseDefault(e.target.value)) }}
      className="h-8 font-mono text-xs"
      spellCheck={false}
    />
  )
}

/** Name <- expression list (input mappings / output extractors). */
export function MappingList({ rows, onChange, disabled, nameLabel, exprLabel, exprPlaceholder, exprMode = 'template', withDefault, extraAction }: {
  rows: Mapping[]
  onChange: (r: Mapping[]) => void
  disabled?: boolean
  nameLabel: string
  exprLabel: string
  exprPlaceholder: string
  exprMode?: 'template' | 'path'
  withDefault?: boolean
  extraAction?: (i: number) => React.ReactNode
}) {
  const set = (i: number, patch: Partial<Mapping>) => onChange(rows.map((r, j) => (j === i ? { ...r, ...patch } : r)))
  const cols = withDefault ? 'grid-cols-[minmax(0,2fr)_minmax(0,4fr)_minmax(0,1.3fr)_28px]' : 'grid-cols-[minmax(0,2fr)_minmax(0,4fr)_28px]'
  return (
    <div className="space-y-1.5">
      {rows.length > 0 && (
        <div className={cn('grid gap-1.5 text-[10px] font-medium uppercase tracking-wide text-slate-400', cols)}>
          <span>{nameLabel}</span><span>{exprLabel}</span>{withDefault && <span>Default</span>}<span />
        </div>
      )}
      {rows.map((r, i) => (
        <div key={i} className={cn('grid items-start gap-1.5', cols)}>
          <Input value={r.name} disabled={disabled} placeholder="name" onChange={(e) => set(i, { name: e.target.value.replace(/[^\w.]/g, '_') })} className="h-8 font-mono text-xs" />
          <div className="flex items-start gap-1">
            {exprMode === 'path' ? (
              <Input value={r.expression} disabled={disabled} placeholder={exprPlaceholder} onChange={(e) => set(i, { expression: e.target.value })} className="h-8 min-w-0 flex-1 font-mono text-xs" spellCheck={false} />
            ) : (
              <TemplateField value={r.expression} disabled={disabled} placeholder={exprPlaceholder} onChange={(v) => set(i, { expression: v })} className="min-w-0 flex-1" />
            )}
            {extraAction?.(i)}
          </div>
          {withDefault && (
            <DefaultValueInput value={r.default_value} disabled={disabled} onChange={(dv) => set(i, { default_value: dv })} />
          )}
          {!disabled && (
            <button type="button" onClick={() => onChange(rows.filter((_, j) => j !== i))} className="mt-1 rounded p-1 text-slate-400 hover:bg-rose-50 hover:text-rose-600"><Trash2 className="h-3.5 w-3.5" /></button>
          )}
        </div>
      ))}
      {!disabled && (
        <Button type="button" size="sm" variant="ghost" onClick={() => onChange([...rows, { name: '', expression: '' }])}><Plus className="h-3.5 w-3.5" />Add</Button>
      )}
    </div>
  )
}
