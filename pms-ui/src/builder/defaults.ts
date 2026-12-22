import type { Stage, WorkflowVersion } from '@/lib/types'
import { emptyGroup } from '@/components/RuleBuilder'

export const SOAP_TEMPLATE = `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:ns="http://example.com/ns">
  <soapenv:Header/>
  <soapenv:Body>
    <ns:Request>
      <ns:Id>{{order.id}}</ns:Id>
    </ns:Request>
  </soapenv:Body>
</soapenv:Envelope>`

export function defaultConfig(type: string): Record<string, any> {
  switch (type) {
    case 'rest':
      return { method: 'GET', url: '', query: [], headers: [], auth: { type: 'none' }, body_mode: 'none', body: '', body_mapping: [], success_codes: '2xx', response_type: 'auto' }
    case 'soap':
      return { endpoint: '', soap_action: '', version: '1.1', headers: [], auth: { type: 'none' }, envelope: SOAP_TEMPLATE }
    case 'database':
      return { connection: '', mode: 'query', sql: 'SELECT *\nFROM my_table\nWHERE id = {{order.id}}', params: [], max_rows: 1000, fail_if_empty: false }
    case 'decision':
      return { branches: [{ name: 'branch_1', label: '', condition: emptyGroup() }], default_branch: 'default' }
    case 'approval':
      return { title: 'Approve {{meta.reference}}', instructions: '', approver_roles: ['approver'], display_fields: [], require_comment: false, timeout_seconds: 0, timeout_action: 'reject' }
    case 'automatic':
      return { action: 'map', mappings: [], business_status: '', metadata: [], delay_seconds: '60', message: '', webhook: defaultConfig('rest') }
  }
  return {}
}

export function newStage(type: string, key: string, name: string, position: { x: number; y: number }): Stage {
  return {
    key, name, type, description: '', config: defaultConfig(type),
    retry_policy: { max_retries: type === 'rest' || type === 'soap' ? 2 : 0, backoff_ms: 1000, backoff_multiplier: 2, max_backoff_ms: 30000 },
    timeout_ms: 0, position, inputs: [], outputs: [],
  }
}

/** Outcomes a stage can emit (= transition triggers). */
export function outcomesFor(stage: Stage | undefined): string[] {
  if (!stage) return ['success']
  switch (stage.type) {
    case 'decision': {
      const names = ((stage.config.branches ?? []) as { name: string }[]).map((b) => b.name).filter(Boolean)
      return [...names, stage.config.default_branch || 'default', '*']
    }
    case 'approval':
      return ['approved', 'rejected', 'timeout', '*']
    case 'database':
      return ['success', 'empty', 'failure', '*']
    default:
      return ['success', 'failure', '*']
  }
}

export function triggerTone(trigger: string) {
  if (trigger === 'failure' || trigger === 'rejected' || trigger === 'timeout') return '#e11d48'
  if (trigger === 'approved') return '#059669'
  if (trigger === 'success' || trigger === '*') return '#64748b'
  return '#d97706' // decision branch
}

export function uniqueKey(v: WorkflowVersion, base: string) {
  let k = base
  let i = 2
  while (v.stages.some((s) => s.key === k)) k = `${base}_${i++}`
  return k
}
