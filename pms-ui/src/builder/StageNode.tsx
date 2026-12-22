import { Handle, Position, type Node, type NodeProps } from '@xyflow/react'
import { AlertTriangle, Flag, ShieldAlert, Undo2 } from 'lucide-react'
import type { Stage } from '@/lib/types'
import { cn } from '@/lib/utils'
import { StageIcon, metaFor } from '@/components/common'

export type StageNodeData = {
  stage: Stage
  isStart: boolean
  isCompensation: boolean
  issues: number
  // tracker mode
  status?: string
  attempts?: number
  current?: boolean
}

export type StageFlowNode = Node<StageNodeData, 'stage'>

const statusRing: Record<string, string> = {
  COMPLETED: 'ring-2 ring-emerald-400 bg-emerald-50/60',
  FAILED: 'ring-2 ring-rose-400 bg-rose-50/60',
  RUNNING: 'ring-2 ring-sky-400 bg-sky-50/60 animate-pulse',
  RETRYING: 'ring-2 ring-amber-400 bg-amber-50/60',
  WAITING_APPROVAL: 'ring-2 ring-amber-400 bg-amber-50/70',
  WAITING: 'ring-2 ring-violet-400 bg-violet-50/60',
  CANCELLED: 'ring-2 ring-slate-300 bg-slate-100 opacity-70',
  SKIPPED: 'ring-2 ring-dashed ring-slate-300 bg-slate-50',
}

export function StageNode({ data, selected }: NodeProps<StageFlowNode>) {
  const { stage, isStart, isCompensation, issues, status, attempts, current } = data
  const m = metaFor(stage.type)
  return (
    <div
      className={cn(
        'w-[210px] rounded-xl border bg-white px-3 py-2.5 shadow-sm transition',
        selected ? 'border-indigo-500 shadow-md ring-2 ring-indigo-500/20' : 'border-slate-200',
        status && statusRing[status],
        current && !status?.startsWith('WAIT') && 'ring-2 ring-indigo-400',
        status === undefined && data.status === undefined && 'hover:border-slate-300',
      )}
    >
      <Handle type="target" position={Position.Left} className="!h-2.5 !w-2.5 !border-2 !border-white !bg-slate-400" />
      <div className="flex items-start gap-2">
        <StageIcon type={stage.type} />
        <div className="min-w-0 flex-1">
          <div className="truncate text-[13px] font-semibold leading-tight text-slate-900">{stage.name || stage.key}</div>
          <div className="truncate font-mono text-[10px] text-slate-400">{stage.key}</div>
        </div>
      </div>
      <div className="mt-2 flex flex-wrap items-center gap-1">
        <span className={cn('rounded px-1.5 py-px text-[9.5px] font-medium', m.bg, m.color)}>{m.label}</span>
        {isStart && <span className="flex items-center gap-0.5 rounded bg-indigo-600 px-1.5 py-px text-[9.5px] font-medium text-white"><Flag className="h-2.5 w-2.5" />start</span>}
        {isCompensation && <span className="flex items-center gap-0.5 rounded bg-slate-700 px-1.5 py-px text-[9.5px] font-medium text-white"><Undo2 className="h-2.5 w-2.5" />compensation</span>}
        {stage.outputs.length > 0 && <span className="rounded bg-slate-100 px-1.5 py-px text-[9.5px] text-slate-500">{stage.outputs.length} out</span>}
        {stage.retryable !== false && stage.retry_policy.max_retries > 0 && <span className="rounded bg-slate-100 px-1.5 py-px text-[9.5px] text-slate-500">retry ×{stage.retry_policy.max_retries}</span>}
        {stage.retryable === false && <span title="Not retryable: no automatic or manual retries" className="rounded bg-amber-100 px-1.5 py-px text-[9.5px] text-amber-800">no retry</span>}
        {stage.skippable === false && <span title="Operators cannot skip this stage" className="rounded bg-amber-100 px-1.5 py-px text-[9.5px] text-amber-800">no skip</span>}
        {issues > 0 && <span className="flex items-center gap-0.5 rounded bg-rose-100 px-1.5 py-px text-[9.5px] text-rose-700"><AlertTriangle className="h-2.5 w-2.5" />{issues}</span>}
        {status && <span className="ml-auto rounded bg-white/80 px-1.5 py-px text-[9.5px] font-semibold text-slate-700 ring-1 ring-slate-200">{status.replace('_', ' ')}{attempts && attempts > 1 ? ` ×${attempts}` : ''}</span>}
        {status === 'WAITING_APPROVAL' && <ShieldAlert className="h-3.5 w-3.5 text-amber-600" />}
      </div>
      <Handle type="source" position={Position.Right} className="!h-2.5 !w-2.5 !border-2 !border-white !bg-indigo-500" />
    </div>
  )
}

export const nodeTypes = { stage: StageNode }
