// Type specific configuration forms. Every text field that accepts data from
// the order or upstream stages uses TemplateField / KVEditor (variable picker).
import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { toast } from 'sonner'
import { Plus, Trash2 } from 'lucide-react'
import type { KV, Stage } from '@/lib/types'
import { api } from '@/lib/api'
import { Button, Field, Input, Select, Switch } from '@/components/ui'
import { KVEditor, TemplateField } from '@/components/VariablePicker'
import { RuleBuilder, emptyGroup } from '@/components/RuleBuilder'
import { defaultConfig } from './defaults'
import { BuildListButton, ListBuilderDialog, putDirective, topLevelDirectives, type MapDirective } from './ListBuilder'

type FormProps = { stage: Stage; set: (patch: Record<string, any>) => void; ro: boolean }

function Section({ title, children, hint }: { title: string; children: React.ReactNode; hint?: React.ReactNode }) {
  return (
    <div className="space-y-2">
      <div className="flex items-baseline justify-between">
        <h4 className="text-[11px] font-semibold uppercase tracking-wide text-slate-500">{title}</h4>
        {hint && <span className="text-[10.5px] text-slate-400">{hint}</span>}
      </div>
      {children}
    </div>
  )
}

export function AuthEditor({ auth, onChange, ro }: { auth: Record<string, any>; onChange: (a: Record<string, any>) => void; ro: boolean }) {
  const a = auth ?? { type: 'none' }
  return (
    <div className="space-y-2">
      <Select value={a.type ?? 'none'} disabled={ro} onChange={(e) => onChange({ ...a, type: e.target.value })} className="h-8 text-xs">
        <option value="none">No auth</option>
        <option value="bearer">Bearer token</option>
        <option value="basic">Basic auth</option>
        <option value="api_key">API key</option>
      </Select>
      {a.type === 'bearer' && <Field label="Token"><TemplateField value={a.token ?? ''} disabled={ro} placeholder="{{vars.API_TOKEN}}" onChange={(v) => onChange({ ...a, token: v })} /></Field>}
      {a.type === 'basic' && (
        <div className="grid grid-cols-2 gap-2">
          <Field label="Username"><TemplateField value={a.username ?? ''} disabled={ro} onChange={(v) => onChange({ ...a, username: v })} /></Field>
          <Field label="Password"><TemplateField value={a.password ?? ''} disabled={ro} placeholder="{{vars.PASSWORD}}" onChange={(v) => onChange({ ...a, password: v })} /></Field>
        </div>
      )}
      {a.type === 'api_key' && (
        <div className="grid grid-cols-[1fr_2fr_90px] gap-2">
          <Field label="Name"><Input value={a.key_name ?? 'X-API-Key'} disabled={ro} onChange={(e) => onChange({ ...a, key_name: e.target.value })} className="h-8 font-mono text-xs" /></Field>
          <Field label="Value"><TemplateField value={a.key_value ?? ''} disabled={ro} placeholder="{{vars.API_KEY}}" onChange={(v) => onChange({ ...a, key_value: v })} /></Field>
          <Field label="In">
            <Select value={a.in ?? 'header'} disabled={ro} onChange={(e) => onChange({ ...a, in: e.target.value })} className="h-8 text-xs">
              <option value="header">header</option><option value="query">query</option>
            </Select>
          </Field>
        </div>
      )}
      {a.type !== 'none' && <p className="text-[10.5px] text-slate-400">Tip: store credentials as secret Global Variables and reference them as {'{{vars.NAME}}'}.</p>}
    </div>
  )
}

// ---------------------------------------------------------------- REST

export function RestForm({ stage, set, ro, configKey }: FormProps & { configKey?: string }) {
  const c = configKey ? (stage.config[configKey] ?? defaultConfig('rest')) : stage.config
  const upd = (patch: Record<string, any>) => (configKey ? set({ [configKey]: { ...c, ...patch } }) : set(patch))
  return (
    <div className="space-y-5">
      <Section title="Request">
        <div className="flex gap-2">
          <Select value={c.method ?? 'GET'} disabled={ro} onChange={(e) => upd({ method: e.target.value })} className="h-8 w-28 font-mono text-xs">
            {['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].map((m) => <option key={m}>{m}</option>)}
          </Select>
          <TemplateField value={c.url ?? ''} disabled={ro} placeholder="{{vars.BASE_URL}}/api/resource/{{order.id}}" onChange={(v) => upd({ url: v })} className="min-w-0 flex-1" />
        </div>
      </Section>
      <Section title="Query parameters"><KVEditor rows={c.query ?? []} disabled={ro} onChange={(r) => upd({ query: r })} /></Section>
      <Section title="Headers"><KVEditor rows={c.headers ?? []} disabled={ro} keyPlaceholder="X-Header" onChange={(r) => upd({ headers: r })} /></Section>
      <Section title="Authentication"><AuthEditor auth={c.auth} ro={ro} onChange={(a) => upd({ auth: a })} /></Section>
      <Section title="Body" hint="JSON template keeps native types for whole-value placeholders">
        <div className="flex flex-wrap gap-1">
          {[['none', 'None'], ['json', 'JSON template'], ['mapping', 'Key-value mapper'], ['form', 'Form'], ['raw', 'Raw text']].map(([v, l]) => (
            <button key={v} type="button" disabled={ro} onClick={() => upd({ body_mode: v })}
              className={`rounded-md border px-2 py-1 text-[11px] ${(c.body_mode ?? 'none') === v ? 'border-indigo-500 bg-indigo-50 text-indigo-700' : 'border-slate-200 text-slate-600 hover:bg-slate-50'}`}>{l}</button>
          ))}
        </div>
        {(c.body_mode === 'json' || c.body_mode === 'raw') && (
          <TemplateField multiline rows={10} value={c.body ?? ''} disabled={ro} onChange={(v) => upd({ body: v })}
            placeholder={'{\n  "customer_id": "{{order.customer.id}}",\n  "score": "{{steps.credit.output.score}}"\n}'} />
        )}
        {c.body_mode === 'json' && <JsonBodyLists body={c.body ?? ''} ro={ro} onChange={(b) => upd({ body: b })} />}
        {c.body_mode === 'raw' && (
          <p className="text-[11px] text-slate-500">Repeat text per item: <code>{'{{#each steps.x.response.rows as row sep=","}}…{{row.id}}…{{/each}}'}</code></p>
        )}
        {(c.body_mode === 'mapping' || c.body_mode === 'form') && (
          <>
            <KVEditor rows={c.body_mapping ?? []} disabled={ro} keyLabel="Target field (nested: a.b[0].c)" valueLabel="Source (path / template / literal)" keyPlaceholder="customer.id" valuePlaceholder="order.customer.id" onChange={(r) => upd({ body_mapping: r })} />
            {c.body_mode === 'mapping' && <MappingLists rows={c.body_mapping ?? []} ro={ro} onChange={(r) => upd({ body_mapping: r })} />}
          </>
        )}
      </Section>
      <Section title="Response handling">
        <div className="grid grid-cols-2 gap-2">
          <Field label="Success status codes" hint="e.g. 2xx,404"><Input value={c.success_codes ?? '2xx'} disabled={ro} onChange={(e) => upd({ success_codes: e.target.value })} className="h-8 font-mono text-xs" /></Field>
          <Field label="Parse response as">
            <Select value={c.response_type ?? 'auto'} disabled={ro} onChange={(e) => upd({ response_type: e.target.value })} className="h-8 text-xs">
              <option value="auto">auto (by content-type)</option><option value="json">JSON</option><option value="xml">XML → JSON</option><option value="text">text</option>
            </Select>
          </Field>
        </div>
        <Switch checked={!!c.continue_on_error} disabled={ro} onChange={(v) => upd({ continue_on_error: v })} label={<span className="text-xs">Non-success status completes with outcome <code>failure</code> (route it) instead of failing</span>} />
        <Switch checked={!!c.insecure_skip_verify} disabled={ro} onChange={(v) => upd({ insecure_skip_verify: v })} label={<span className="text-xs">Skip TLS verification</span>} />
      </Section>
    </div>
  )
}

// ---------------------------------------------------------------- SOAP

export function SoapForm({ stage, set, ro }: FormProps) {
  const c = stage.config
  return (
    <div className="space-y-5">
      <Section title="Endpoint">
        <TemplateField value={c.endpoint ?? ''} disabled={ro} placeholder="{{vars.SOAP_URL}}/service" onChange={(v) => set({ endpoint: v })} />
        <div className="grid grid-cols-[1fr_110px] gap-2">
          <Field label="SOAPAction"><TemplateField value={c.soap_action ?? ''} disabled={ro} placeholder="http://example.com/Action" onChange={(v) => set({ soap_action: v })} /></Field>
          <Field label="Version">
            <Select value={c.version ?? '1.1'} disabled={ro} onChange={(e) => set({ version: e.target.value })} className="h-8 text-xs"><option value="1.1">SOAP 1.1</option><option value="1.2">SOAP 1.2</option></Select>
          </Field>
        </div>
      </Section>
      <Section title="Envelope template" hint="placeholders are XML-escaped automatically">
        <TemplateField multiline rows={14} value={c.envelope ?? ''} disabled={ro} onChange={(v) => set({ envelope: v })} />
      </Section>
      <Section title="Headers"><KVEditor rows={c.headers ?? []} disabled={ro} onChange={(r) => set({ headers: r })} /></Section>
      <Section title="Authentication"><AuthEditor auth={c.auth} ro={ro} onChange={(a) => set({ auth: a })} /></Section>
      <Section title="Response">
        <p className="text-xs text-slate-500">The XML response is converted to JSON (namespaces dropped, attributes as <code>@attr</code>, repeated elements as arrays). By default <code>response</code> is the content of <code>Envelope.Body</code>, so extract with e.g. <code>$.CheckCreditResponse.CreditScore</code>. SOAP Faults fail the stage.</p>
        <Switch checked={!!c.keep_envelope} disabled={ro} onChange={(v) => set({ keep_envelope: v })} label={<span className="text-xs">Expose the whole envelope instead of Body</span>} />
      </Section>
    </div>
  )
}

// ------------------------------------------------------------ Database

export function DatabaseForm({ stage, set, ro }: FormProps) {
  const c = stage.config
  const { data: conns } = useQuery({ queryKey: ['connection-names'], queryFn: api.connectionNames })
  return (
    <div className="space-y-5">
      <div className="grid grid-cols-2 gap-2">
        <Field label="Connection" hint="Settings → Connections">
          <Select value={c.connection ?? ''} disabled={ro} onChange={(e) => set({ connection: e.target.value })} className="h-8 text-xs">
            <option value="">— select —</option>
            {conns?.map((x) => <option key={x.name} value={x.name}>{x.name} ({x.driver}{x.read_only ? ', read-only' : ''})</option>)}
          </Select>
        </Field>
        <Field label="Mode">
          <Select value={c.mode ?? 'query'} disabled={ro} onChange={(e) => set({ mode: e.target.value })} className="h-8 text-xs">
            <option value="query">Query (returns rows)</option><option value="exec">Execute (insert/update/delete)</option>
          </Select>
        </Field>
      </div>
      <Section title="SQL" hint="{{placeholders}} become bound parameters — never string-concatenated">
        <TemplateField multiline rows={8} value={c.sql ?? ''} disabled={ro} onChange={(v) => set({ sql: v })} />
      </Section>
      <Section title="Explicit positional parameters" hint="only used when SQL has no placeholders ($1, $2 …)">
        <KVEditor rows={c.params ?? []} disabled={ro} keyLabel="Label" valueLabel="Value" keyPlaceholder="$1" onChange={(r) => set({ params: r })} />
      </Section>
      <div className="grid grid-cols-2 gap-2">
        <Field label="Max rows"><Input type="number" value={c.max_rows ?? 1000} disabled={ro} onChange={(e) => set({ max_rows: Number(e.target.value) })} className="h-8 text-xs" /></Field>
        <div className="pt-6"><Switch checked={!!c.fail_if_empty} disabled={ro} onChange={(v) => set({ fail_if_empty: v })} label={<span className="text-xs">Fail when no rows</span>} /></div>
      </div>
      <p className="text-xs text-slate-500">Result shape: <code>{'{ rows: [...], row_count, first: {...}, columns }'}</code>. Extract e.g. <code>$.first.tier</code>. An empty result emits outcome <code>empty</code>.</p>
    </div>
  )
}

// ------------------------------------------------------------ Decision

export function DecisionForm({ stage, set, ro }: FormProps) {
  const c = stage.config
  const branches: any[] = c.branches ?? []
  const setBranch = (i: number, patch: Record<string, any>) => set({ branches: branches.map((b, j) => (j === i ? { ...b, ...patch } : b)) })
  return (
    <div className="space-y-4">
      <p className="text-xs text-slate-500">Branches are evaluated top to bottom; the first match wins and its name becomes the outcome. Draw a transition from this stage for each branch.</p>
      {branches.map((b, i) => (
        <div key={i} className="rounded-lg border border-amber-200 bg-amber-50/40 p-3">
          <div className="mb-2 flex items-center gap-2">
            <span className="rounded bg-amber-100 px-1.5 text-[10px] font-semibold text-amber-800">#{i + 1}</span>
            <Input value={b.name} disabled={ro} onChange={(e) => setBranch(i, { name: e.target.value.replace(/[^\w-]/g, '_') })} placeholder="branch_name" className="h-8 w-44 font-mono text-xs" />
            <Input value={b.label ?? ''} disabled={ro} onChange={(e) => setBranch(i, { label: e.target.value })} placeholder="Description (optional)" className="h-8 flex-1 text-xs" />
            {!ro && <button type="button" onClick={() => set({ branches: branches.filter((_, j) => j !== i) })} className="rounded p-1 text-slate-400 hover:text-rose-600"><Trash2 className="h-4 w-4" /></button>}
          </div>
          <RuleBuilder value={b.condition ?? emptyGroup()} disabled={ro} onChange={(cond) => setBranch(i, { condition: cond })} />
        </div>
      ))}
      {!ro && <Button type="button" size="sm" variant="outline" onClick={() => set({ branches: [...branches, { name: `branch_${branches.length + 1}`, label: '', condition: emptyGroup() }] })}><Plus className="h-3.5 w-3.5" />Add branch</Button>}
      <Field label="Default branch (no rule matched)"><Input value={c.default_branch ?? 'default'} disabled={ro} onChange={(e) => set({ default_branch: e.target.value })} className="h-8 w-56 font-mono text-xs" /></Field>
    </div>
  )
}

// ------------------------------------------------------------ Approval

export function ApprovalForm({ stage, set, ro }: FormProps) {
  const c = stage.config
  const roles: string[] = c.approver_roles ?? []
  return (
    <div className="space-y-5">
      <Field label="Task title"><TemplateField value={c.title ?? ''} disabled={ro} mono={false} onChange={(v) => set({ title: v })} /></Field>
      <Field label="Instructions for the approver"><TemplateField multiline rows={4} value={c.instructions ?? ''} disabled={ro} onChange={(v) => set({ instructions: v })} /></Field>
      <Section title="Display fields" hint="summary shown in the approval inbox">
        <KVEditor rows={c.display_fields ?? []} disabled={ro} keyLabel="Label" valueLabel="Value (path / template)" keyPlaceholder="Credit score" valuePlaceholder="steps.credit_check.output.credit_score" onChange={(r: KV[]) => set({ display_fields: r })} />
      </Section>
      <Field label="Approver roles" hint="Keycloak roles; comma separated">
        <Input value={roles.join(', ')} disabled={ro} onChange={(e) => set({ approver_roles: e.target.value.split(',').map((s) => s.trim()).filter(Boolean) })} className="h-8 font-mono text-xs" placeholder="approver" />
      </Field>
      <Switch checked={!!c.require_comment} disabled={ro} onChange={(v) => set({ require_comment: v })} label={<span className="text-xs">Require a comment</span>} />
      <div className="grid grid-cols-2 gap-2">
        <Field label="Timeout (seconds, 0 = none)"><Input type="number" value={c.timeout_seconds ?? 0} disabled={ro} onChange={(e) => set({ timeout_seconds: Number(e.target.value) })} className="h-8 text-xs" /></Field>
        <Field label="On timeout">
          <Select value={c.timeout_action ?? 'reject'} disabled={ro} onChange={(e) => set({ timeout_action: e.target.value })} className="h-8 text-xs">
            <option value="reject">Auto-reject (outcome rejected)</option>
            <option value="approve">Auto-approve (outcome approved)</option>
            <option value="timeout">Follow the "timeout" transition</option>
            <option value="fail">Fail the order</option>
          </Select>
        </Field>
      </div>
      <Section title="Escalation" hint="still pending after a while? also offer it to more roles">
        <div className="grid grid-cols-2 gap-2">
          <Field label="Escalate after (seconds, 0 = never)">
            <Input type="number" min={0} value={c.escalate_after_seconds ?? 0} disabled={ro} onChange={(e) => set({ escalate_after_seconds: Number(e.target.value) })} className="h-8 text-xs" />
          </Field>
          <Field label="Escalation roles" hint="comma separated">
            <Input value={((c.escalate_roles as string[] | undefined) ?? []).join(', ')} disabled={ro}
              onChange={(e) => set({ escalate_roles: e.target.value.split(',').map((s) => s.trim()).filter(Boolean) })}
              className="h-8 font-mono text-xs" placeholder="approval_manager" />
          </Field>
        </div>
        <p className="mt-1 text-xs text-slate-500">The task stays with the original roles and is added to the escalation roles' inbox (event <code>approval.escalated</code>).</p>
      </Section>
      <p className="text-xs text-slate-500">Downstream stages can use <code>steps.{stage.key}.response.decision</code>, <code>.approved</code>, <code>.comment</code>, <code>.decided_by</code>, <code>.decided_at</code>.</p>
    </div>
  )
}

// ----------------------------------------------------------- Automatic

const actions = [
  ['map', 'Field mapping / aggregation'],
  ['set_status', 'Set business status & metadata'],
  ['webhook', 'Send notification / webhook'],
  ['delay', 'Wait for a delay'],
  ['log', 'Log a message'],
  ['fail', 'Fail the order'],
  ['noop', 'No-op (start / end marker)'],
]

export function AutomaticForm({ stage, set, ro }: FormProps) {
  const c = stage.config
  return (
    <div className="space-y-5">
      <Field label="Action">
        <Select value={c.action ?? 'noop'} disabled={ro} onChange={(e) => set({ action: e.target.value })} className="h-8 text-xs">
          {actions.map(([v, l]) => <option key={v} value={v}>{l}</option>)}
        </Select>
      </Field>
      {c.action === 'map' && (
        <Section title="Mapped fields" hint={`available as steps.${stage.key}.output.<field>`}>
          <KVEditor rows={c.mappings ?? []} disabled={ro} keyLabel="Output field" valueLabel="Source" keyPlaceholder="customer_id" valuePlaceholder="order.customer.id" onChange={(r) => set({ mappings: r })} />
          <MappingLists rows={c.mappings ?? []} ro={ro} onChange={(r) => set({ mappings: r })} />
        </Section>
      )}
      {c.action === 'set_status' && (
        <>
          <Field label="Business status" hint="free text shown on the order"><TemplateField value={c.business_status ?? ''} disabled={ro} placeholder="FULFILLED" onChange={(v) => set({ business_status: v })} /></Field>
          <Section title="Order metadata (merged)"><KVEditor rows={c.metadata ?? []} disabled={ro} onChange={(r) => set({ metadata: r })} /></Section>
        </>
      )}
      {c.action === 'delay' && (
        <Field label="Delay (seconds)" hint="template allowed"><TemplateField value={String(c.delay_seconds ?? '60')} disabled={ro} onChange={(v) => set({ delay_seconds: v })} /></Field>
      )}
      {(c.action === 'log' || c.action === 'fail') && (
        <Field label="Message"><TemplateField multiline rows={3} value={c.message ?? ''} disabled={ro} onChange={(v) => set({ message: v })} /></Field>
      )}
      {c.action === 'webhook' && <RestForm stage={stage} set={set} ro={ro} configKey="webhook" />}
    </div>
  )
}

export function ConfigForm(p: FormProps) {
  switch (p.stage.type) {
    case 'rest': return <RestForm {...p} />
    case 'soap': return <SoapForm {...p} />
    case 'database': return <DatabaseForm {...p} />
    case 'decision': return <DecisionForm {...p} />
    case 'approval': return <ApprovalForm {...p} />
    case 'automatic': return <AutomaticForm {...p} />
  }
  return <div className="text-xs text-slate-500">Custom stage type “{p.stage.type}”: edit its raw JSON config in the General tab.</div>
}

// ------------------------------------------------------------ list builder

/** Under a JSON body: "Build list" plus the lists already in the body (click to edit). */
function JsonBodyLists({ body, ro, onChange }: { body: string; ro: boolean; onChange: (b: string) => void }) {
  const [edit, setEdit] = useState<{ key: string; d?: MapDirective } | null>(null)
  const existing = topLevelDirectives(body)
  return (
    <div className="flex flex-wrap items-center gap-1.5">
      {!ro && <BuildListButton onClick={() => setEdit({ key: '' })} />}
      {existing.map(({ key, d }) => (
        <button key={key} type="button" disabled={ro} onClick={() => setEdit({ key, d })} title="Edit this list"
          className="rounded border border-indigo-200 bg-indigo-50 px-1.5 py-0.5 font-mono text-[10.5px] text-indigo-700 hover:bg-indigo-100">
          {key} ← {d.$map}
        </button>
      ))}
      <ListBuilderDialog open={!!edit} onClose={() => setEdit(null)} initialTarget={edit?.key} initial={edit?.d}
        onApply={(target, d) => {
          const r = putDirective(body, target, d)
          if (!r.ok) {
            toast.error('The body is not a JSON object, so the list could not be added. Fix the JSON or clear the body first.')
            return
          }
          onChange(r.body)
        }} />
    </div>
  )
}

/** Under a key-value body mapping: add or edit rows whose value is a list. */
function MappingLists({ rows, ro, onChange }: { rows: KV[]; ro: boolean; onChange: (r: KV[]) => void }) {
  const [edit, setEdit] = useState<{ index: number; key: string; d?: MapDirective } | null>(null)
  const lists = rows.map((r, i) => {
    try {
      const d = JSON.parse(r.value)
      return d && typeof d === 'object' && '$map' in d ? { i, key: r.key, d: d as MapDirective } : null
    } catch {
      return null
    }
  }).filter(Boolean) as { i: number; key: string; d: MapDirective }[]
  return (
    <div className="flex flex-wrap items-center gap-1.5">
      {!ro && <BuildListButton onClick={() => setEdit({ index: -1, key: '' })} />}
      {lists.map(({ i, key, d }) => (
        <button key={i} type="button" disabled={ro} onClick={() => setEdit({ index: i, key, d })} title="Edit this list"
          className="rounded border border-indigo-200 bg-indigo-50 px-1.5 py-0.5 font-mono text-[10.5px] text-indigo-700 hover:bg-indigo-100">
          {key} ← {d.$map}
        </button>
      ))}
      <ListBuilderDialog open={!!edit} onClose={() => setEdit(null)} initialTarget={edit?.key} initial={edit?.d}
        onApply={(target, d) => {
          const row: KV = { key: target, value: JSON.stringify(d) }
          onChange(edit && edit.index >= 0 ? rows.map((r, j) => (j === edit.index ? { ...r, ...row } : r)) : [...rows, row])
        }} />
    </div>
  )
}
