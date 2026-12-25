// "Build list" dialog: turns a list from the context (an upstream response
// array, database rows, order items …) into a new list for a request body,
// choosing / renaming fields per item, with an optional filter. It produces
// the engine's $map directive:
//
//   { "$map": "steps.rows.response.rows", "$as": "row",
//     "$where": "{{row.status | eq:\"ACTIVE\"}}",
//     "$to": { "sku": "{{row.sku}}", "qty": "{{row.qty | int}}" } }
//
// The preview runs the real resolver (a side-effect-free mapping evaluated by
// POST /stages/test) against the stage's sample context.
import { createContext, useContext, useEffect, useMemo, useState } from 'react'
import { ListTree, Plus, Trash2, Wand2 } from 'lucide-react'
import type { Stage } from '@/lib/types'
import type { VarEntry } from '@/lib/variables'
import { api } from '@/lib/api'
import { cn } from '@/lib/utils'
import { Button, Dialog, Input, Select } from '@/components/ui'
import { TemplateField, VarsContext, useVars } from '@/components/VariablePicker'

/** Sample context of the stage being edited (order, upstream steps …). */
export const SampleCtx = createContext<Record<string, unknown>>({})

export interface MapDirective {
  $map: string
  $as?: string
  $where?: string
  $to?: unknown
}

type Op = 'eq' | 'ne' | 'gt' | 'gte' | 'lt' | 'lte' | 'contains' | 'truthy' | 'falsy'
const OPS: [Op, string][] = [['eq', '='], ['ne', '≠'], ['gt', '>'], ['gte', '≥'], ['lt', '<'], ['lte', '≤'], ['contains', 'contains'], ['truthy', 'is set / true'], ['falsy', 'is empty / false']]

interface FieldRow { key: string; value: string }
interface State {
  target: string
  source: string
  alias: string
  shape: 'object' | 'value' | 'same'
  fields: FieldRow[]
  single: string
  filter: { on: boolean; field: string; op: Op; value: string }
}

// ---------------------------------------------------------------- helpers

function lookup(root: unknown, path: string): unknown {
  let cur: any = root
  for (const seg of path.replace(/\[(\d+)\]/g, '.$1').split('.').filter(Boolean)) {
    if (cur == null) return undefined
    cur = cur[seg]
  }
  return cur
}

/** Paths of every array in the sample context (candidates for "source list"). */
function arrayPaths(v: unknown, prefix: string, out: { path: string; n: number }[], depth = 0) {
  if (depth > 6 || v == null || typeof v !== 'object') return
  if (Array.isArray(v)) {
    out.push({ path: prefix, n: v.length })
    return
  }
  for (const [k, val] of Object.entries(v)) arrayPaths(val, /^\w+$/.test(k) ? (prefix ? `${prefix}.${k}` : k) : `${prefix}['${k}']`, out, depth + 1)
}

/** Field paths of one sample item (nested objects flattened, arrays kept whole). */
function itemFields(item: unknown, prefix = '', out: { path: string; type: string; preview: string }[] = [], depth = 0) {
  if (item == null || typeof item !== 'object' || Array.isArray(item) || depth > 3) return out
  for (const [k, v] of Object.entries(item)) {
    const p = prefix ? `${prefix}.${k}` : k
    if (v && typeof v === 'object' && !Array.isArray(v)) itemFields(v, p, out, depth + 1)
    else out.push({ path: p, type: Array.isArray(v) ? 'array' : v === null ? 'null' : typeof v, preview: JSON.stringify(v)?.slice(0, 40) ?? '' })
  }
  return out
}

function lastSegment(p: string) {
  return p.split('.').pop()!.replace(/\W/g, '_')
}

function singular(path: string) {
  const w = lastSegment(path).toLowerCase()
  if (w.endsWith('ies')) return w.slice(0, -3) + 'y'
  if (w.endsWith('s') && w.length > 3) return w.slice(0, -1)
  return w === 'item' || !w ? 'item' : 'row'
}

function quoteArg(v: string) {
  return /^-?\d+(\.\d+)?$/.test(v.trim()) ? v.trim() : JSON.stringify(v)
}

export function buildDirective(s: State): MapDirective {
  const d: MapDirective = { $map: s.source.trim() }
  const alias = s.alias.trim() || 'item'
  if (alias !== 'item') d.$as = alias
  if (s.filter.on && s.filter.field.trim()) {
    const ref = `${alias}.${s.filter.field.trim()}`
    const f = s.filter
    d.$where = f.op === 'truthy' ? `{{${ref}}}` : f.op === 'falsy' ? `{{${ref} | not}}` : `{{${ref} | ${f.op}:${quoteArg(f.value)}}}`
  }
  if (s.shape === 'object') {
    const to: Record<string, string> = {}
    for (const r of s.fields) if (r.key.trim()) to[r.key.trim()] = r.value
    d.$to = to
  } else if (s.shape === 'value') {
    d.$to = s.single
  }
  return d
}

/** Re-open an existing directive in the dialog. */
function stateFrom(target: string, d?: MapDirective): State {
  const alias = d?.$as || 'item'
  const base: State = {
    target, source: d?.$map ?? '', alias, shape: 'object', fields: [], single: `{{${alias}}}`,
    filter: { on: false, field: '', op: 'eq', value: '' },
  }
  if (!d) return { ...base, alias: '' }
  if (d.$to === undefined) base.shape = 'same'
  else if (typeof d.$to === 'string') { base.shape = 'value'; base.single = d.$to }
  else if (d.$to && typeof d.$to === 'object') base.fields = Object.entries(d.$to as Record<string, unknown>).map(([key, v]) => ({ key, value: typeof v === 'string' ? v : JSON.stringify(v) }))
  const w = d.$where?.match(/^\{\{\s*\w+\.(.+?)(?:\s*\|\s*(\w+)(?::(.*))?)?\s*\}\}$/)
  if (w) {
    const op = (w[2] === 'not' ? 'falsy' : w[2] ?? 'truthy') as Op
    let val = (w[3] ?? '').trim()
    try { if (val.startsWith('"')) val = JSON.parse(val) } catch { /* keep */ }
    base.filter = { on: true, field: w[1].trim(), op, value: val }
  }
  return base
}

// ---------------------------------------------------------------- dialog

export function ListBuilderDialog({ open, onClose, onApply, initialTarget = '', initial, askTarget = true }: {
  open: boolean
  onClose: () => void
  onApply: (target: string, d: MapDirective) => void
  initialTarget?: string
  initial?: MapDirective
  askTarget?: boolean
}) {
  const sample = useContext(SampleCtx)
  const outerVars = useVars()
  const [s, setS] = useState<State>(() => stateFrom(initialTarget, initial))
  useEffect(() => { if (open) setS(stateFrom(initialTarget, initial)) }, [open]) // eslint-disable-line react-hooks/exhaustive-deps
  const up = (p: Partial<State>) => setS((x) => ({ ...x, ...p }))

  const lists = useMemo(() => {
    const out: { path: string; n: number }[] = []
    arrayPaths(sample, '', out)
    return out.filter((l) => !l.path.startsWith('steps.') || /\.(response|output)\b/.test(l.path))
  }, [sample])
  const alias = s.alias.trim() || (s.source ? singular(s.source) : 'item')
  const srcVal = s.source ? lookup(sample, s.source.replace(/^\{\{\s*|\s*\}\}$/g, '')) : undefined
  const firstItem = Array.isArray(srcVal) ? srcVal[0] : srcVal
  const fields = useMemo(() => itemFields(firstItem), [firstItem])
  const effective: State = { ...s, alias }

  // the picker inside the dialog also offers the item's fields and loop.*
  const vars = useMemo<VarEntry[]>(() => [
    ...fields.map((f) => ({ path: `${alias}.${f.path}`, group: `Each item (${alias})`, type: f.type, preview: f.preview })),
    { path: alias, group: `Each item (${alias})`, type: 'any' },
    ...['index', 'number', 'count', 'first', 'last'].map((k) => ({ path: `loop.${k}`, group: 'Loop', type: k === 'first' || k === 'last' ? 'boolean' : 'number', hint: k })),
    ...outerVars,
  ], [fields, alias, outerVars])

  const directive = buildDirective(effective)
  const [preview, setPreview] = useState<{ value?: unknown; error?: string; missing?: string[] } | null>(null)
  const key = JSON.stringify(directive)
  useEffect(() => {
    if (!open || !s.source.trim()) { setPreview(null); return }
    const t = setTimeout(async () => {
      try {
        const stage: Stage = {
          key: '_list_preview', name: 'list preview', type: 'automatic', description: '',
          config: { action: 'map', mappings: [{ key: 'result', value: key }] },
          retry_policy: { max_retries: 0, backoff_ms: 0, backoff_multiplier: 1, max_backoff_ms: 0 },
          timeout_ms: 5000, position: { x: 0, y: 0 }, inputs: [], outputs: [],
        }
        const r: any = await api.testStage({ stage, context: sample, mode: 'execute' })
        setPreview({ value: r?.response?.result, error: r?.error || undefined, missing: r?.missing_variables })
      } catch (e: any) {
        setPreview({ error: e?.message ?? String(e) })
      }
    }, 350)
    return () => clearTimeout(t)
  }, [key, open]) // eslint-disable-line react-hooks/exhaustive-deps

  const addAll = () => up({ fields: [...s.fields, ...fields.filter((f) => !s.fields.some((r) => r.key === lastSegment(f.path))).map((f) => ({ key: lastSegment(f.path), value: `{{${alias}.${f.path}}}` }))] })
  const setField = (i: number, p: Partial<FieldRow>) => up({ fields: s.fields.map((r, j) => (j === i ? { ...r, ...p } : r)) })
  const canApply = !!s.source.trim() && (!askTarget || !!s.target.trim()) && (s.shape !== 'object' || s.fields.some((r) => r.key.trim()))
  const label = 'mb-1 block text-[11px] font-medium text-slate-600'

  return (
    <Dialog open={open} onClose={onClose} wide title={<span className="flex items-center gap-2"><ListTree className="h-4 w-4 text-indigo-600" />Build a list from a list</span>}
      footer={<>
        <Button variant="outline" size="sm" onClick={onClose}>Cancel</Button>
        <Button variant="primary" size="sm" disabled={!canApply} onClick={() => { onApply(s.target.trim(), directive); onClose() }}>Insert</Button>
      </>}>
      <VarsContext.Provider value={vars}>
        <div className="space-y-4 text-xs">
          <p className="text-slate-500">Takes every item of a list (rows from a database stage, an array in an earlier response, the order's items …) and builds a new list for this request, keeping the fields you choose.</p>

          <div className={cn('grid gap-3', askTarget ? 'md:grid-cols-[1fr_2fr_1fr]' : 'md:grid-cols-[2fr_1fr]')}>
            {askTarget && (
              <div><span className={label}>Field in the request</span>
                <Input value={s.target} onChange={(e) => up({ target: e.target.value })} placeholder="items" className="h-8 font-mono text-xs" />
              </div>
            )}
            <div><span className={label}>Source list</span>
              <TemplateField mode="path" value={s.source} onChange={(v) => up({ source: v })} placeholder="steps.get_rows.response.rows" />
            </div>
            <div><span className={label}>Call each item</span>
              <Input value={s.alias} onChange={(e) => up({ alias: e.target.value.replace(/\W/g, '') })} placeholder={alias} className="h-8 font-mono text-xs" />
            </div>
          </div>
          {lists.length > 0 && (
            <div className="flex flex-wrap items-center gap-1">
              <span className="text-[11px] text-slate-400">Lists in the sample data:</span>
              {lists.slice(0, 12).map((l) => (
                <button key={l.path} type="button" onClick={() => up({ source: l.path })}
                  className={cn('rounded border px-1.5 py-0.5 font-mono text-[10.5px]', s.source === l.path ? 'border-indigo-400 bg-indigo-50 text-indigo-700' : 'border-slate-200 text-slate-600 hover:bg-slate-50')}>
                  {l.path} <span className="text-slate-400">[{l.n}]</span>
                </button>
              ))}
            </div>
          )}
          {s.source && firstItem === undefined && (
            <p className="rounded bg-amber-50 px-2 py-1 text-[11px] text-amber-800">No sample data for this list, so its fields can't be suggested. Run the upstream stage's Live test (or set its sample response) to get suggestions, or type the fields yourself.</p>
          )}

          <div className="rounded-lg border border-slate-200 p-3">
            <label className="flex items-center gap-2 text-[11px] font-medium text-slate-700">
              <input type="checkbox" checked={s.filter.on} onChange={(e) => up({ filter: { ...s.filter, on: e.target.checked } })} />
              Only some items
            </label>
            {s.filter.on && (
              <div className="mt-2 flex flex-wrap items-center gap-1.5">
                <span className="font-mono text-slate-500">{alias}.</span>
                <Input list="lb-fields" value={s.filter.field} onChange={(e) => up({ filter: { ...s.filter, field: e.target.value } })} placeholder="status" className="h-8 w-40 font-mono text-xs" />
                <Select value={s.filter.op} onChange={(e) => up({ filter: { ...s.filter, op: e.target.value as Op } })} className="h-8 w-36 text-xs">
                  {OPS.map(([v, l]) => <option key={v} value={v}>{l}</option>)}
                </Select>
                {s.filter.op !== 'truthy' && s.filter.op !== 'falsy' && (
                  <Input value={s.filter.value} onChange={(e) => up({ filter: { ...s.filter, value: e.target.value } })} placeholder="ACTIVE" className="h-8 w-40 font-mono text-xs" />
                )}
                <datalist id="lb-fields">{fields.map((f) => <option key={f.path} value={f.path} />)}</datalist>
              </div>
            )}
          </div>

          <div>
            <span className={label}>Each new item is</span>
            <div className="flex flex-wrap gap-1">
              {([['object', 'An object with chosen fields'], ['value', 'A single value'], ['same', 'The item unchanged']] as const).map(([v, l]) => (
                <button key={v} type="button" onClick={() => up({ shape: v })}
                  className={cn('rounded-md border px-2 py-1 text-[11px]', s.shape === v ? 'border-indigo-500 bg-indigo-50 text-indigo-700' : 'border-slate-200 text-slate-600 hover:bg-slate-50')}>{l}</button>
              ))}
            </div>
          </div>

          {s.shape === 'object' && (
            <div className="space-y-1.5">
              {fields.length > 0 && (
                <div className="flex flex-wrap items-center gap-1">
                  <span className="text-[11px] text-slate-400">Item fields:</span>
                  {fields.map((f) => (
                    <button key={f.path} type="button" title={f.preview}
                      onClick={() => up({ fields: [...s.fields, { key: lastSegment(f.path), value: `{{${alias}.${f.path}}}` }] })}
                      className="rounded border border-slate-200 px-1.5 py-0.5 font-mono text-[10.5px] text-slate-600 hover:border-indigo-300 hover:bg-indigo-50">+ {f.path}</button>
                  ))}
                  <button type="button" onClick={addAll} className="ml-1 inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[10.5px] text-indigo-600 hover:bg-indigo-50"><Wand2 className="h-3 w-3" />all</button>
                </div>
              )}
              <div className="grid grid-cols-[minmax(0,2fr)_minmax(0,3fr)_28px] gap-1.5 text-[10px] font-medium uppercase tracking-wide text-slate-400">
                <span>New field (nested: a.b)</span><span>Value (template; filters like | int, | upper)</span><span />
              </div>
              {s.fields.map((r, i) => (
                <div key={i} className="grid grid-cols-[minmax(0,2fr)_minmax(0,3fr)_28px] items-start gap-1.5">
                  <Input value={r.key} onChange={(e) => setField(i, { key: e.target.value })} placeholder="sku" className="h-8 font-mono text-xs" />
                  <TemplateField value={r.value} onChange={(v) => setField(i, { value: v })} placeholder={`{{${alias}.sku}}`} />
                  <button type="button" onClick={() => up({ fields: s.fields.filter((_, j) => j !== i) })} className="mt-1 rounded p-1 text-slate-400 hover:bg-rose-50 hover:text-rose-600"><Trash2 className="h-3.5 w-3.5" /></button>
                </div>
              ))}
              <Button variant="ghost" size="sm" onClick={() => up({ fields: [...s.fields, { key: '', value: '' }] })}><Plus className="h-3.5 w-3.5" />Add field</Button>
            </div>
          )}
          {s.shape === 'value' && (
            <div><span className={label}>Value of each item</span>
              <TemplateField value={s.single} onChange={(v) => up({ single: v })} placeholder={`{{${alias}.id}}`} />
            </div>
          )}

          <div className="grid gap-3 md:grid-cols-2">
            <div>
              <span className={label}>Generated template</span>
              <pre className="scroll-thin max-h-56 overflow-auto rounded-lg bg-slate-900 p-2.5 font-mono text-[10.5px] leading-relaxed text-slate-100">{JSON.stringify(askTarget && s.target ? { [s.target]: directive } : directive, null, 2)}</pre>
            </div>
            <div>
              <span className={label}>Result with the sample data</span>
              <pre className={cn('scroll-thin max-h-56 overflow-auto rounded-lg p-2.5 font-mono text-[10.5px] leading-relaxed', preview?.error ? 'bg-rose-50 text-rose-700' : 'bg-slate-50 text-slate-800')}>
                {!s.source ? 'Pick a source list…' : !preview ? '…' : preview.error ? preview.error : JSON.stringify(preview.value, null, 2)}
              </pre>
              {!!preview?.missing?.length && <p className="mt-1 text-[10.5px] text-amber-700">Not found in the sample: {preview.missing.slice(0, 5).join(', ')}</p>}
            </div>
          </div>
        </div>
      </VarsContext.Provider>
    </Dialog>
  )
}

// ------------------------------------------------- body-editor integration

/** Finds "$map" directives at the top level of a JSON body (for editing). */
export function topLevelDirectives(body: string): { key: string; d: MapDirective }[] {
  try {
    const o = JSON.parse(body)
    if (!o || typeof o !== 'object' || Array.isArray(o)) return []
    return Object.entries(o).filter(([, v]) => v && typeof v === 'object' && '$map' in (v as object)).map(([key, d]) => ({ key, d: d as MapDirective }))
  } catch {
    return []
  }
}

/** Sets body[target] = directive, keeping the rest of a JSON object body. */
export function putDirective(body: string, target: string, d: MapDirective): { body: string; ok: boolean } {
  const text = body.trim()
  let obj: Record<string, unknown> = {}
  if (text) {
    try {
      const parsed = JSON.parse(text)
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return { body, ok: false }
      obj = parsed
    } catch {
      return { body, ok: false }
    }
  }
  const parts = target.split('.').filter(Boolean)
  let cur: any = obj
  for (const p of parts.slice(0, -1)) {
    if (!cur[p] || typeof cur[p] !== 'object') cur[p] = {}
    cur = cur[p]
  }
  cur[parts[parts.length - 1]] = d
  return { body: JSON.stringify(obj, null, 2), ok: true }
}

export function BuildListButton({ onClick, disabled }: { onClick: () => void; disabled?: boolean }) {
  return (
    <Button variant="outline" size="sm" disabled={disabled} onClick={onClick} title="Build an array from a list (rows, response items …)">
      <ListTree className="h-3.5 w-3.5" />Build list
    </Button>
  )
}
