// Builds the list of variables available to a stage (for the picker /
// autocomplete) and the sample context used by Live Test.
import type { Stage, WorkflowVersion } from './types'

export interface VarEntry {
  path: string
  group: string
  type: string
  preview?: string
  hint?: string
}

/** Stage keys that can execute before `stageKey` (graph ancestors). */
export function upstreamOf(v: Pick<WorkflowVersion, 'transitions'>, stageKey: string): string[] {
  const incoming = new Map<string, string[]>()
  v.transitions.forEach((t) => incoming.set(t.to_stage_key, [...(incoming.get(t.to_stage_key) ?? []), t.from_stage_key]))
  const seen = new Set<string>()
  const order: string[] = []
  const queue = [...(incoming.get(stageKey) ?? [])]
  while (queue.length) {
    const k = queue.shift()!
    if (seen.has(k) || k === stageKey) continue
    seen.add(k)
    order.push(k)
    queue.push(...(incoming.get(k) ?? []))
  }
  return order
}

function typeOf(v: unknown) {
  if (v === null) return 'null'
  if (Array.isArray(v)) return 'array'
  return typeof v
}

function previewOf(v: unknown) {
  if (v === undefined) return undefined
  const s = typeof v === 'string' ? v : JSON.stringify(v)
  return s.length > 40 ? s.slice(0, 40) + '…' : s
}

export function flatten(obj: unknown, prefix: string, group: string, out: VarEntry[], depth = 0) {
  if (depth > 7) return
  out.push({ path: prefix, group, type: typeOf(obj), preview: obj !== null && typeof obj === 'object' ? undefined : previewOf(obj) })
  if (Array.isArray(obj)) {
    out.push({ path: `${prefix}.length`, group, type: 'number', preview: String(obj.length) })
    if (obj.length > 0) flatten(obj[0], `${prefix}[0]`, group, out, depth + 1)
  } else if (obj && typeof obj === 'object') {
    for (const [k, v] of Object.entries(obj)) {
      const key = /^[A-Za-z_@#][\w@#-]*$/.test(k) ? `${prefix}.${k}` : `${prefix}['${k}']`
      flatten(v, key, group, out, depth + 1)
    }
  }
}

const builtinResponses: Record<string, Record<string, unknown>> = {
  approval: { decision: 'approved', approved: true, comment: '', decided_by: 'user', decided_at: '2026-01-01T00:00:00Z' },
  decision: { branch: 'name', matched: true },
  database: { rows: [], row_count: 0, first: {}, columns: [] },
}

/** Very small JSONPath/dot evaluator for previews ($.a.b[0].c only). */
export function simpleGet(data: unknown, path: string): unknown {
  const p = path.trim().replace(/^\$\.?/, '')
  if (!p) return data
  const parts = p.match(/[^.[\]'"]+|\[\d+\]/g) ?? []
  let cur: any = data
  for (const raw of parts) {
    if (cur === undefined || cur === null) return undefined
    const m = raw.match(/^\[(\d+)\]$/)
    cur = m ? cur[Number(m[1])] : cur[raw]
  }
  return cur
}

export function outputsPreview(stage: Stage): Record<string, unknown> {
  const out: Record<string, unknown> = {}
  if (stage.type === 'automatic' && stage.config?.action === 'map') {
    for (const m of (stage.config.mappings ?? []) as { key: string; value: string }[]) if (m.key) out[m.key] = `‹${m.value}›`
  }
  for (const o of stage.outputs) {
    if (!o.name) continue
    let v = stage.sample_response !== undefined && !o.expression.includes('{{') ? simpleGet(stage.sample_response, o.expression) : undefined
    if (v === undefined) v = o.default_value
    out[o.name] = v
  }
  return out
}

export function buildVariables(v: WorkflowVersion, stage: Stage | null, globals: string[]): VarEntry[] {
  const out: VarEntry[] = []
  // order payload
  flatten(v.settings.sample_payload ?? {}, 'order', 'Order payload', out)
  // stage local inputs
  if (stage && stage.inputs.length) {
    for (const i of stage.inputs) if (i.name) out.push({ path: `input.${i.name}`, group: 'This stage inputs', type: 'any', hint: i.expression })
  }
  // upstream stages
  const ups = stage ? upstreamOf(v, stage.key) : v.stages.map((s) => s.key)
  for (const key of ups) {
    const s = v.stages.find((x) => x.key === key)
    if (!s) continue
    const group = `Stage · ${s.name}`
    const outputs = outputsPreview(s)
    for (const [name, val] of Object.entries(outputs)) {
      out.push({ path: `steps.${key}.output.${name}`, group, type: val === undefined ? 'any' : typeOf(val), preview: previewOf(val), hint: 'extracted output' })
    }
    out.push({ path: `steps.${key}.status`, group, type: 'string', preview: 'COMPLETED' })
    out.push({ path: `steps.${key}.outcome`, group, type: 'string' })
    const resp = s.sample_response ?? builtinResponses[s.type]
    if (resp !== undefined) {
      const tmp: VarEntry[] = []
      flatten(resp, `steps.${key}.response`, group, tmp)
      out.push(...tmp)
    } else {
      out.push({ path: `steps.${key}.response`, group, type: 'object', hint: 'run Live Test to discover fields' })
    }
    if (s.type === 'rest' || s.type === 'soap') out.push({ path: `steps.${key}.meta.status_code`, group, type: 'number' })
  }
  for (const g of globals) out.push({ path: `vars.${g}`, group: 'Global variables', type: 'string' })
  for (const m of ['order_id', 'reference', 'workflow_key', 'version', 'created_at', 'created_by', 'external_ref']) {
    out.push({ path: `meta.${m}`, group: 'Order meta', type: 'string' })
  }
  for (const f of ['fn.uuid', 'fn.now', 'fn.date', 'fn.unix', 'fn.unix_ms']) out.push({ path: f, group: 'Functions', type: 'string' })
  return out
}

/** Context used by Live Test: sample payload + upstream sample responses/outputs. */
export function buildSampleContext(v: WorkflowVersion, stage: Stage, lastOutputs: Record<string, Record<string, unknown>>) {
  const steps: Record<string, unknown> = {}
  for (const key of upstreamOf(v, stage.key)) {
    const s = v.stages.find((x) => x.key === key)
    if (!s) continue
    const resp = s.sample_response ?? builtinResponses[s.type] ?? {}
    const preview = outputsPreview(s)
    steps[key] = { status: 'COMPLETED', outcome: 'success', response: resp, output: { ...preview, ...(lastOutputs[key] ?? {}) } }
  }
  return { order: v.settings.sample_payload ?? {}, steps }
}
