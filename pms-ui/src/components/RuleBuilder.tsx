// No-code condition builder: nested AND/OR groups of (variable operator value).
import { Plus, Trash2, FolderPlus } from 'lucide-react'
import type { Condition } from '@/lib/types'
import { cn } from '@/lib/utils'
import { Button, Input, Select } from './ui'
import { TemplateField, VariablePicker } from './VariablePicker'

export const OPERATORS: { value: string; label: string; unary?: boolean }[] = [
  { value: 'eq', label: '== equals' },
  { value: 'neq', label: '!= not equals' },
  { value: 'gt', label: '> greater than' },
  { value: 'gte', label: '>= greater or equal' },
  { value: 'lt', label: '< less than' },
  { value: 'lte', label: '<= less or equal' },
  { value: 'contains', label: 'contains' },
  { value: 'not_contains', label: 'does not contain' },
  { value: 'starts_with', label: 'starts with' },
  { value: 'ends_with', label: 'ends with' },
  { value: 'in', label: 'in list (a,b,c)' },
  { value: 'not_in', label: 'not in list' },
  { value: 'matches', label: 'matches regex' },
  { value: 'exists', label: 'exists', unary: true },
  { value: 'not_exists', label: 'does not exist', unary: true },
  { value: 'empty', label: 'is empty', unary: true },
  { value: 'not_empty', label: 'is not empty', unary: true },
  { value: 'is_true', label: 'is true', unary: true },
  { value: 'is_false', label: 'is false', unary: true },
]

export const emptyGroup = (): Condition => ({ type: 'group', logic: 'AND', conditions: [{ type: 'rule', left: '', operator: 'eq', right: '' }] })

export function RuleBuilder({ value, onChange, disabled, depth = 0 }: { value: Condition; onChange: (c: Condition) => void; disabled?: boolean; depth?: number }) {
  const group: Condition = value?.type === 'group' || value?.conditions ? value : { type: 'group', logic: 'AND', conditions: value?.left ? [value] : [] }
  const conds = group.conditions ?? []
  const setChild = (i: number, c: Condition) => onChange({ ...group, conditions: conds.map((x, j) => (j === i ? c : x)) })
  const remove = (i: number) => onChange({ ...group, conditions: conds.filter((_, j) => j !== i) })

  return (
    <div className={cn('rounded-lg border p-2.5', depth === 0 ? 'border-slate-200 bg-slate-50/60' : 'border-dashed border-slate-300 bg-white')}>
      <div className="mb-2 flex items-center gap-2">
        <div className="inline-flex overflow-hidden rounded-md border border-slate-300 text-[11px] font-semibold">
          {(['AND', 'OR'] as const).map((l) => (
            <button
              key={l}
              type="button"
              disabled={disabled}
              onClick={() => onChange({ ...group, logic: l })}
              className={cn('px-2 py-0.5', (group.logic ?? 'AND') === l ? 'bg-slate-800 text-white' : 'bg-white text-slate-600')}
            >
              {l}
            </button>
          ))}
        </div>
        <label className="flex items-center gap-1 text-[11px] text-slate-500">
          <input type="checkbox" disabled={disabled} checked={!!group.not} onChange={(e) => onChange({ ...group, not: e.target.checked })} /> NOT
        </label>
        <span className="text-[11px] text-slate-400">{(group.logic ?? 'AND') === 'AND' ? 'all of' : 'any of'} the following</span>
      </div>
      <div className="space-y-1.5">
        {conds.map((c, i) =>
          c.type === 'group' || c.conditions ? (
            <div key={i} className="flex items-start gap-1">
              <div className="flex-1"><RuleBuilder value={c} onChange={(n) => setChild(i, n)} disabled={disabled} depth={depth + 1} /></div>
              {!disabled && <button type="button" onClick={() => remove(i)} className="mt-2 rounded p-1 text-slate-400 hover:text-rose-600"><Trash2 className="h-3.5 w-3.5" /></button>}
            </div>
          ) : (
            <RuleRow key={i} rule={c} onChange={(n) => setChild(i, n)} onRemove={() => remove(i)} disabled={disabled} />
          ),
        )}
      </div>
      {!disabled && (
        <div className="mt-2 flex gap-1">
          <Button type="button" size="sm" variant="ghost" onClick={() => onChange({ ...group, conditions: [...conds, { type: 'rule', left: '', operator: 'eq', right: '' }] })}><Plus className="h-3.5 w-3.5" />Rule</Button>
          {depth < 3 && <Button type="button" size="sm" variant="ghost" onClick={() => onChange({ ...group, conditions: [...conds, emptyGroup()] })}><FolderPlus className="h-3.5 w-3.5" />Group</Button>}
        </div>
      )}
    </div>
  )
}

function RuleRow({ rule, onChange, onRemove, disabled }: { rule: Condition; onChange: (c: Condition) => void; onRemove: () => void; disabled?: boolean }) {
  const op = OPERATORS.find((o) => o.value === rule.operator)
  return (
    <div className="grid grid-cols-[minmax(0,5fr)_minmax(0,3fr)_minmax(0,5fr)_24px] items-start gap-1.5 rounded-md bg-white p-1.5 ring-1 ring-slate-200">
      <div className="flex items-start gap-1">
        <Input value={rule.left ?? ''} disabled={disabled} placeholder="steps.x.output.y" onChange={(e) => onChange({ ...rule, type: 'rule', left: e.target.value })} className="h-8 font-mono text-xs" spellCheck={false} />
        {!disabled && <VariablePicker onPick={(p) => onChange({ ...rule, type: 'rule', left: p })} className="mt-0.5" />}
      </div>
      <Select value={rule.operator ?? 'eq'} disabled={disabled} onChange={(e) => onChange({ ...rule, operator: e.target.value })} className="h-8 text-xs">
        {OPERATORS.map((o) => <option key={o.value} value={o.value}>{o.label}</option>)}
      </Select>
      {op?.unary ? (
        <div className="pt-2 text-[11px] text-slate-400">no value needed</div>
      ) : (
        <div className="flex items-start gap-1">
          <Select value={rule.right_type ?? 'value'} disabled={disabled} onChange={(e) => onChange({ ...rule, right_type: e.target.value as 'value' | 'path' })} className="h-8 w-[74px] shrink-0 px-1 text-[11px]">
            <option value="value">value</option>
            <option value="path">field</option>
          </Select>
          <TemplateField value={rule.right ?? ''} disabled={disabled} mode={rule.right_type === 'path' ? 'path' : 'template'} placeholder={rule.right_type === 'path' ? 'steps.x.output.limit' : 'literal e.g. 700'} onChange={(v) => onChange({ ...rule, right: v })} className="flex-1" />
        </div>
      )}
      {!disabled && <button type="button" onClick={onRemove} className="mt-1.5 rounded p-0.5 text-slate-400 hover:text-rose-600"><Trash2 className="h-3.5 w-3.5" /></button>}
    </div>
  )
}
