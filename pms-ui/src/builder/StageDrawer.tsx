import { useEffect, useMemo, useState } from 'react'
import { Play, RotateCcw, Download, Trash2, Wand2, CornerDownRight } from 'lucide-react'
import { toast } from 'sonner'
import type { Stage, TestResult, WorkflowVersion } from '@/lib/types'
import { api } from '@/lib/api'
import { buildSampleContext, buildVariables } from '@/lib/variables'
import { pretty, tryParse } from '@/lib/utils'
import { Badge, Button, Drawer, Field, Input, Switch, Tabs, Textarea } from '@/components/ui'
import { JsonBlock, StageIcon, StatusBadge, metaFor } from '@/components/common'
import { MappingList, VarsContext } from '@/components/VariablePicker'
import { ConfigForm } from './forms'
import { SampleCtx } from './ListBuilder'

type Tab = 'general' | 'config' | 'inputs' | 'outputs' | 'reliability' | 'test'

export function StageDrawer({ version, stage, onChange, onClose, onDelete, ro, globals, lastOutputs, setLastOutputs }: {
  version: WorkflowVersion
  stage: Stage
  onChange: (s: Stage) => void
  onClose: () => void
  onDelete: () => void
  ro: boolean
  globals: string[]
  lastOutputs: Record<string, Record<string, unknown>>
  setLastOutputs: (key: string, out: Record<string, unknown>) => void
}) {
  const [tab, setTab] = useState<Tab>('config')
  const vars = useMemo(() => buildVariables(version, stage, globals), [version, stage, globals])
  const sampleCtx = useMemo(() => buildSampleContext(version, stage, lastOutputs) as Record<string, unknown>, [version, stage, lastOutputs])
  const set = (patch: Partial<Stage>) => onChange({ ...stage, ...patch })
  const setConfig = (patch: Record<string, any>) => onChange({ ...stage, config: { ...stage.config, ...patch } })
  const isStart = version.start_stage_key === stage.key
  const m = metaFor(stage.type)

  return (
    <Drawer open onClose={onClose} resizable storageKey="stage" defaultWidth={720} minWidth={480}
      title={<span className="flex items-center gap-2"><StageIcon type={stage.type} />{stage.name || stage.key}</span>}
      subtitle={<span className="flex items-center gap-2"><span className="font-mono">{stage.key}</span><Badge>{m.label}</Badge>{isStart && <Badge tone="indigo">start</Badge>}{ro && <Badge tone="amber">read-only</Badge>}</span>}
    >
      <SampleCtx.Provider value={sampleCtx}>
      <VarsContext.Provider value={vars}>
        <Tabs value={tab} onChange={setTab} className="sticky top-0 z-10 bg-white px-4"
          tabs={[
            { value: 'general', label: 'General' },
            { value: 'config', label: 'Configuration' },
            { value: 'inputs', label: `Inputs${stage.inputs.length ? ` (${stage.inputs.length})` : ''}` },
            { value: 'outputs', label: `Output extractors${stage.outputs.length ? ` (${stage.outputs.length})` : ''}` },
            { value: 'reliability', label: 'Timeout & retry' },
            { value: 'test', label: '▶ Live test' },
          ]}
        />
        <div className="p-5">
          {tab === 'general' && (
            <div className="space-y-4">
              <Field label="Name"><Input value={stage.name} disabled={ro} onChange={(e) => set({ name: e.target.value })} /></Field>
              <Field label="Key" hint="referenced as steps.<key>.* — changing it breaks existing references">
                <StageKeyInput value={stage.key} disabled={ro} taken={version.stages.map((s) => s.key).filter((k) => k !== stage.key)} onCommit={(key) => set({ key })} />
              </Field>
              <Field label="Description"><Textarea value={stage.description} disabled={ro} rows={3} onChange={(e) => set({ description: e.target.value })} className="font-sans text-sm" /></Field>
              <Field label="Raw configuration (advanced)">
                <RawConfig value={stage.config} ro={ro} onChange={(c) => set({ config: c })} />
              </Field>
              {!ro && (
                <div className="flex justify-between border-t border-slate-100 pt-4">
                  <span className="text-xs text-slate-500">{isStart ? 'This is the start stage.' : ''}</span>
                  <Button variant="danger" size="sm" onClick={onDelete}><Trash2 className="h-3.5 w-3.5" />Delete stage</Button>
                </div>
              )}
            </div>
          )}
          {tab === 'config' && <ConfigForm stage={stage} set={setConfig} ro={ro} />}
          {tab === 'inputs' && (
            <div className="space-y-3">
              <p className="text-xs text-slate-500">Optional stage-local variables, resolved before execution and usable in this stage as <code>{'{{input.<name>}}'}</code>. Handy to compute a value once (e.g. <code>{'{{order.total | number}}'}</code>) or to give long upstream paths a short name.</p>
              <MappingList rows={stage.inputs} disabled={ro} nameLabel="Input name" exprLabel="Source (path / template / literal)" exprPlaceholder="steps.check_inventory.output.reservation_id" withDefault onChange={(r) => set({ inputs: r })} />
            </div>
          )}
          {tab === 'outputs' && <OutputsTab stage={stage} ro={ro} onChange={onChange} />}
          {tab === 'reliability' && (
            <div className="space-y-4">
              <div className="grid gap-2 rounded-lg border border-slate-200 bg-slate-50 p-3 md:grid-cols-2">
                <Switch checked={stage.retryable !== false} disabled={ro} onChange={(v) => set({ retryable: v })}
                  label={<span className="text-xs"><b>Retryable</b>: automatic retries (policy below) and manual Retry / Resume of this stage are allowed</span>} />
                <Switch checked={stage.skippable !== false} disabled={ro} onChange={(v) => set({ skippable: v })}
                  label={<span className="text-xs"><b>Skippable</b>: operators may skip this stage and continue with a chosen outcome</span>} />
                {stage.retryable === false && <p className="text-[11px] text-amber-700 md:col-span-2">Not retryable: failures go straight to the <code>failure</code> transition (or FAILED). Use this for calls that must never run twice, e.g. a non-idempotent payment.</p>}
              </div>
              <Field label="Timeout (ms)" hint="0 = server default (30s)"><Input type="number" value={stage.timeout_ms} disabled={ro} onChange={(e) => set({ timeout_ms: Number(e.target.value) })} className="w-40" /></Field>
              <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
                <Field label="Max retries"><Input type="number" min={0} value={stage.retry_policy.max_retries} disabled={ro || stage.retryable === false} onChange={(e) => set({ retry_policy: { ...stage.retry_policy, max_retries: Number(e.target.value) } })} /></Field>
                <Field label="Backoff (ms)"><Input type="number" min={0} value={stage.retry_policy.backoff_ms} disabled={ro} onChange={(e) => set({ retry_policy: { ...stage.retry_policy, backoff_ms: Number(e.target.value) } })} /></Field>
                <Field label="Multiplier"><Input type="number" step="0.5" min={1} value={stage.retry_policy.backoff_multiplier} disabled={ro} onChange={(e) => set({ retry_policy: { ...stage.retry_policy, backoff_multiplier: Number(e.target.value) } })} /></Field>
                <Field label="Max backoff (ms)"><Input type="number" min={0} value={stage.retry_policy.max_backoff_ms} disabled={ro} onChange={(e) => set({ retry_policy: { ...stage.retry_policy, max_backoff_ms: Number(e.target.value) } })} /></Field>
              </div>
              <Switch checked={!!stage.retry_policy.retry_all_errors} disabled={ro} onChange={(v) => set({ retry_policy: { ...stage.retry_policy, retry_all_errors: v } })}
                label={<span className="text-xs">Retry every failure (default: only transient errors — network, timeouts, 5xx, 429)</span>} />
              <p className="text-xs text-slate-500">Retries are scheduled through RabbitMQ TTL delay queues: attempt <i>n</i> waits <code>backoff × multiplier^(n-1)</code>. After the last attempt the order follows a <code>failure</code> transition if one exists, otherwise it becomes FAILED and can be retried/skipped from the order page.</p>
            </div>
          )}
          {tab === 'test' && (
            <TestPanel version={version} stage={stage} ro={ro} onChange={onChange} lastOutputs={lastOutputs} setLastOutputs={setLastOutputs} />
          )}
        </div>
      </VarsContext.Provider>
      </SampleCtx.Provider>
    </Drawer>
  )
}

function RawConfig({ value, onChange, ro }: { value: unknown; onChange: (v: any) => void; ro: boolean }) {
  const [text, setText] = useState(pretty(value))
  const [err, setErr] = useState('')
  useEffect(() => setText(pretty(value)), [value])
  return (
    <div>
      <Textarea rows={8} value={text} disabled={ro} onChange={(e) => {
        setText(e.target.value)
        const p = tryParse(e.target.value)
        if (p.ok) { setErr(''); onChange(p.value ?? {}) } else setErr(p.error)
      }} />
      {err && <div className="mt-1 text-[11px] text-rose-600">{err}</div>}
    </div>
  )
}

function lastSegment(path: string) {
  const m = path.match(/([A-Za-z_][\w]*)['"]?\]?$/)
  return (m?.[1] ?? 'value').replace(/^@/, '')
}

function OutputsTab({ stage, ro, onChange }: { stage: Stage; ro: boolean; onChange: (s: Stage) => void }) {
  const [sample, setSample] = useState(stage.sample_response !== undefined ? pretty(stage.sample_response) : '')
  const parsed = tryParse(sample)
  const add = (path: string) => {
    if (ro) return
    let name = lastSegment(path)
    let i = 2
    while (stage.outputs.some((o) => o.name === name)) name = `${lastSegment(path)}_${i++}`
    onChange({ ...stage, outputs: [...stage.outputs, { name, expression: path }] })
    toast.success(`Extractor ${name} ← ${path}`)
  }
  return (
    <div className="space-y-4">
      <p className="text-xs text-slate-500">
        Pull named values out of this stage's response. They become <code>steps.{stage.key}.output.&lt;name&gt;</code> for every downstream stage.
        Use JSONPath (<code>$.data.customer.creditScore</code>, <code>$.items[?(@.in_stock==false)].sku</code>, <code>$.list[*].id</code>), dot-notation, or a template over the full context (<code>{'{{response.a}}-{{order.id}}'}</code>).
      </p>
      <MappingList rows={stage.outputs} disabled={ro} nameLabel="Output name" exprLabel="JSONPath / path / template" exprMode="path" exprPlaceholder="$.data.customer.creditScore" withDefault onChange={(r) => onChange({ ...stage, outputs: r })} />
      <div className="rounded-lg border border-dashed border-slate-300 p-3">
        <div className="mb-2 flex items-center justify-between">
          <div className="text-xs font-medium text-slate-700"><Wand2 className="mr-1 inline h-3.5 w-3.5 text-indigo-500" />Pick from a sample response</div>
          {!ro && parsed.ok && parsed.value !== undefined && (
            <Button size="sm" variant="ghost" onClick={() => onChange({ ...stage, sample_response: parsed.value })}>Save as stage sample</Button>
          )}
        </div>
        <p className="mb-2 text-[11px] text-slate-500">Paste a JSON response (or run Live Test) and click any key to create an extractor.</p>
        <div className="grid grid-cols-2 gap-2">
          <Textarea rows={12} value={sample} onChange={(e) => setSample(e.target.value)} placeholder='{"data":{"customer":{"creditScore":712}}}' />
          <div className="scroll-thin max-h-72 overflow-auto rounded-md border border-slate-200 p-2">
            {parsed.ok ? <JsonBlockInline data={parsed.value} onPick={add} /> : <span className="text-[11px] text-rose-600">{parsed.error}</span>}
          </div>
        </div>
      </div>
    </div>
  )
}

function JsonBlockInline({ data, onPick }: { data: unknown; onPick: (p: string) => void }) {
  if (data === undefined) return <span className="text-[11px] text-slate-400">nothing yet</span>
  return <JsonBlock data={data} onPick={(p) => onPick(p)} className="border-0" />
}

type Mode = 'resolve' | 'execute' | 'mock'

function TestPanel({ version, stage, ro, onChange, lastOutputs, setLastOutputs }: {
  version: WorkflowVersion; stage: Stage; ro: boolean; onChange: (s: Stage) => void
  lastOutputs: Record<string, Record<string, unknown>>; setLastOutputs: (k: string, o: Record<string, unknown>) => void
}) {
  const [mode, setMode] = useState<Mode>('resolve')
  const [ctxText, setCtxText] = useState(() => pretty(buildSampleContext(version, stage, lastOutputs)))
  const [mock, setMock] = useState('')
  const [orderRef, setOrderRef] = useState('')
  const [res, setRes] = useState<TestResult | null>(null)
  const [busy, setBusy] = useState(false)

  const reset = () => setCtxText(pretty(buildSampleContext(version, stage, lastOutputs)))
  const loadOrder = async () => {
    try {
      const o = await api.order(orderRef.trim())
      const c = o.order.context ?? {}
      setCtxText(pretty({ order: c.order, steps: c.steps, meta: c.meta }))
      toast.success(`Loaded context of ${o.order.reference}`)
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  const run = async () => {
    const c = tryParse(ctxText)
    if (!c.ok) return toast.error(`Context JSON: ${c.error}`)
    let mockVal: unknown
    if (mode === 'mock') {
      const p = tryParse(mock)
      mockVal = p.ok ? p.value : mock // SOAP accepts raw XML
      if (mockVal === undefined) return toast.error('Paste a sample response first')
    }
    setBusy(true)
    try {
      const r = await api.testStage({ stage, context: c.value ?? {}, version_id: version.id, mode: mode === 'execute' ? 'execute' : 'resolve', mock_response: mockVal, save_sample: ro && mode !== 'resolve' })
      setRes(r)
      if (r.output && Object.keys(r.output).length) setLastOutputs(stage.key, r.output)
    } catch (e: any) {
      toast.error(e.message)
    } finally {
      setBusy(false)
    }
  }
  const saveSample = () => {
    if (!res?.response) return
    onChange({ ...stage, sample_response: res.response })
    toast.success('Saved as sample: downstream pickers now list these fields (save the draft to persist)')
  }
  const missing = res?.missing_variables ?? []

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-1">
        {([['resolve', 'Resolve only (dry run)'], ['execute', 'Execute live'], ['mock', 'Use pasted response']] as [Mode, string][]).map(([v, l]) => (
          <button key={v} type="button" onClick={() => setMode(v)} className={`rounded-md border px-2.5 py-1 text-xs ${mode === v ? 'border-indigo-500 bg-indigo-50 text-indigo-700' : 'border-slate-200 text-slate-600 hover:bg-slate-50'}`}>{l}</button>
        ))}
        <Button variant="primary" size="sm" className="ml-auto" loading={busy} onClick={run}><Play className="h-3.5 w-3.5" />Run test</Button>
      </div>
      {mode === 'execute' && <p className="rounded-md bg-amber-50 px-3 py-2 text-[11px] text-amber-800">Live mode performs the real call (e.g. against the Docker mock services). Approval stages only preview the task; decisions are always evaluated.</p>}

      <div className="grid gap-3 md:grid-cols-2">
        <div>
          <div className="mb-1 flex items-center justify-between">
            <span className="text-xs font-medium text-slate-600">Test context (order + upstream steps)</span>
            <button type="button" onClick={reset} className="flex items-center gap-1 text-[11px] text-slate-500 hover:text-slate-900"><RotateCcw className="h-3 w-3" />from samples</button>
          </div>
          <Textarea rows={14} value={ctxText} onChange={(e) => setCtxText(e.target.value)} />
          <div className="mt-1.5 flex gap-1.5">
            <Input value={orderRef} onChange={(e) => setOrderRef(e.target.value)} placeholder="…or load from order id / reference" className="h-7 text-xs" />
            <Button size="sm" variant="outline" onClick={loadOrder} disabled={!orderRef.trim()}><Download className="h-3.5 w-3.5" />Load</Button>
          </div>
        </div>
        {mode === 'mock' ? (
          <div>
            <div className="mb-1 text-xs font-medium text-slate-600">Sample response (JSON{stage.type === 'soap' ? ' or SOAP XML' : ''})</div>
            <Textarea rows={17} value={mock} onChange={(e) => setMock(e.target.value)} placeholder={stage.type === 'approval' ? '{"decision":"approved","comment":"ok","decided_by":"me"}' : '{"data": {...}}'} />
          </div>
        ) : (
          <JsonBlock title="Resolved request preview" data={res?.request} className="h-full" />
        )}
      </div>

      {res && (
        <div className="space-y-3 rounded-lg border border-slate-200 bg-slate-50/50 p-3">
          <div className="flex flex-wrap items-center gap-2 text-xs">
            <StatusBadge status={res.status.toUpperCase()} />
            {res.outcome && <span>outcome <code className="rounded bg-white px-1 ring-1 ring-slate-200">{res.outcome}</code></span>}
            {res.next_stage && <span className="flex items-center gap-1 text-slate-600"><CornerDownRight className="h-3.5 w-3.5" />next: <code>{res.next_stage}</code></span>}
            {res.meta?.status_code !== undefined && <span className="text-slate-500">HTTP {String(res.meta.status_code)}</span>}
            {res.meta?.duration_ms !== undefined && <span className="text-slate-500">{String(res.meta.duration_ms)} ms</span>}
            {res.response !== undefined && <Button size="sm" variant="outline" className="ml-auto" onClick={saveSample} disabled={ro}>Use response as sample</Button>}
          </div>
          {res.error && <div className="rounded-md bg-rose-50 px-3 py-2 font-mono text-[11px] text-rose-700">{res.error}</div>}
          {missing.length > 0 && <div className="rounded-md bg-amber-50 px-3 py-2 text-[11px] text-amber-800">Unresolved references: {missing.map((x) => <code key={x} className="mr-1">{x}</code>)}</div>}
          <div className="grid gap-3 md:grid-cols-2">
            {mode === 'mock' && <JsonBlock title="Resolved request" data={res.request} />}
            <JsonBlock title="Response" data={res.response} />
            <JsonBlock title="Extracted outputs" data={res.output} />
            {Object.keys(res.input ?? {}).length > 0 && <JsonBlock title="Resolved inputs" data={res.input} />}
            {res.trace !== undefined && <JsonBlock title="Decision trace" data={res.trace} />}
            {res.approval !== undefined && <JsonBlock title="Approval task preview" data={res.approval} />}
            {res.effects !== undefined && <JsonBlock title="Order effects" data={res.effects} />}
          </div>
        </div>
      )}
    </div>
  )
}

/**
 * The stage key identifies the stage everywhere (graph, transitions, steps.<key>),
 * so it is renamed only when the edit is committed (Enter or leaving the field)
 * and only to a valid, unused key. While typing, the text stays local.
 */
function StageKeyInput({ value, taken, disabled, onCommit }: { value: string; taken: string[]; disabled?: boolean; onCommit: (key: string) => void }) {
  const [text, setText] = useState(value)
  useEffect(() => setText(value), [value])
  const error = !text ? 'A key is required' : taken.includes(text) ? `Another stage already uses "${text}"` : !/^[A-Za-z_]/.test(text) ? 'Start with a letter or _' : ''
  const commit = () => {
    if (text === value) return
    if (error) {
      toast.error(`Key not changed: ${error.toLowerCase()}`)
      setText(value)
      return
    }
    onCommit(text)
  }
  return (
    <div>
      <Input value={text} disabled={disabled} onChange={(e) => setText(e.target.value.replace(/[^\w]/g, '_'))} onBlur={commit}
        onKeyDown={(e) => {
          if (e.key === 'Enter') { e.preventDefault(); commit() }
          if (e.key === 'Escape') { e.stopPropagation(); setText(value) }
        }}
        aria-invalid={!!error} className={error && text !== value ? 'border-rose-400 font-mono' : 'font-mono'} />
      {text !== value && (
        <div className={`mt-1 text-[11px] ${error ? 'text-rose-600' : 'text-slate-500'}`}>
          {error || 'Press Enter or leave the field to rename; transitions follow the new key.'}
        </div>
      )}
    </div>
  )
}
