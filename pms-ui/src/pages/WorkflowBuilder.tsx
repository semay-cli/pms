import { useCallback, useEffect, useMemo, useState } from 'react'
import { useNavigate, useParams } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ReactFlow, ReactFlowProvider, Background, Controls, MiniMap, MarkerType, useReactFlow,
  type Connection, type Edge, type EdgeChangeset, type NodeChangeset,
} from '@xyflow/react'
import { AlertTriangle, ArrowLeft, CheckCircle2, CopyPlus, Download, FlaskConical, Rocket, Save, Settings2, Trash2, Archive, ArchiveRestore, Pencil, RotateCcw, X } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { useAuth } from '@/lib/auth'
import type { Issue, Stage, Transition, VersionRevision, WorkflowVersion } from '@/lib/types'
import { download, pretty, tryParse } from '@/lib/utils'
import { Badge, Button, Dialog, Field, Input, Select, Spinner, Textarea } from '@/components/ui'
import { StageIcon, StatusBadge, stageMeta } from '@/components/common'
import { nodeTypes, type StageFlowNode } from '@/builder/StageNode'
import { StageDrawer } from '@/builder/StageDrawer'
import { newStage, outcomesFor, triggerTone, uniqueKey } from '@/builder/defaults'

export function WorkflowBuilder() {
  return (
    <ReactFlowProvider>
      <BuilderInner />
    </ReactFlowProvider>
  )
}

function BuilderInner() {
  const { id = '', versionId } = useParams()
  const nav = useNavigate()
  const qc = useQueryClient()
  const { hasRole } = useAuth()
  const isAdmin = hasRole('workflow_admin')
  const rf = useReactFlow()

  const { data: wf } = useQuery({ queryKey: ['workflow', id], queryFn: () => api.workflow(id) })
  const { data: versions } = useQuery({ queryKey: ['versions', id], queryFn: () => api.versions(id) })
  const { data: globals } = useQuery({ queryKey: ['variables'], queryFn: api.variables, enabled: isAdmin })
  const globalKeys = useMemo(() => (globals ?? []).map((g) => g.key), [globals])

  const selectedVersionId = versionId || wf?.draft_version_id || versions?.find((v) => v.status === 'published')?.id || versions?.[0]?.id
  const { data: loaded, isLoading } = useQuery({ queryKey: ['version', selectedVersionId], queryFn: () => api.version(selectedVersionId!), enabled: !!selectedVersionId })

  const [draft, setDraft] = useState<WorkflowVersion | null>(null)
  const [dirty, setDirty] = useState(false)
  const [selected, setSelected] = useState<string | null>(null)
  const [openStage, setOpenStage] = useState<string | null>(null)
  const [edgeEdit, setEdgeEdit] = useState<number | null>(null)
  const [issues, setIssues] = useState<Issue[]>([])
  const [settingsOpen, setSettingsOpen] = useState(false)
  const [busy, setBusy] = useState('')
  const [lastOutputs, setLastOutputsState] = useState<Record<string, Record<string, unknown>>>({})
  // live edit: change a published/archived version in place, without a draft
  const [liveEdit, setLiveEdit] = useState(false)
  const [liveSaveOpen, setLiveSaveOpen] = useState(false)
  const [historyOpen, setHistoryOpen] = useState(false)

  useEffect(() => {
    if (loaded) {
      setDraft(structuredClone(loaded))
      setDirty(false)
      setIssues([])
      setLiveEdit(false)
    }
  }, [loaded])

  const ro = !isAdmin || (draft?.status !== 'draft' && !liveEdit)
  const update = useCallback((fn: (d: WorkflowVersion) => WorkflowVersion) => {
    setDraft((d) => (d ? fn(d) : d))
    setDirty(true)
  }, [])

  // ---------------------------------------------------------------- graph
  const issueCount = useMemo(() => {
    const m: Record<string, number> = {}
    issues.filter((i) => i.level === 'error' && i.stage_key).forEach((i) => (m[i.stage_key!] = (m[i.stage_key!] ?? 0) + 1))
    return m
  }, [issues])

  const nodes: StageFlowNode[] = useMemo(() => (draft?.stages ?? []).map((s) => ({
    id: s.key,
    type: 'stage',
    position: s.position ?? { x: 0, y: 0 },
    selected: selected === s.key,
    data: { stage: s, isStart: draft?.start_stage_key === s.key, isCompensation: draft?.settings.compensation_stage_key === s.key, issues: issueCount[s.key] ?? 0 },
    draggable: !ro,
  })), [draft, selected, issueCount, ro])

  const edges: Edge[] = useMemo(() => (draft?.transitions ?? []).map((t, i) => {
    const color = triggerTone(t.trigger)
    return {
      id: `e${i}`, source: t.from_stage_key, target: t.to_stage_key,
      label: t.label || t.trigger, type: 'smoothstep',
      style: { stroke: color, strokeWidth: 1.6, strokeDasharray: t.trigger === 'failure' ? '5 4' : undefined },
      labelStyle: { fill: color, fontSize: 10.5, fontWeight: 600 },
      labelBgStyle: { fill: '#fff' }, labelBgPadding: [4, 2] as [number, number], labelBgBorderRadius: 4,
      markerEnd: { type: MarkerType.ArrowClosed, color, width: 16, height: 16 },
    }
  }), [draft])

  const onNodesChange = useCallback((changes: NodeChangeset<StageFlowNode>) => {
    for (const c of changes.getByType('select')) if (c.selected) setSelected(c.id)
    if (ro) return
    for (const c of changes.getByType('remove')) deleteStage(c.id)
    const moved = new Map<string, { x: number; y: number }>()
    for (const c of changes.getByType('position')) if (c.position) moved.set(c.id, c.position)
    if (moved.size) update((d) => ({ ...d, stages: d.stages.map((s) => ({ ...s, position: moved.get(s.key) ?? s.position })) }))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ro, update])

  const onEdgesChange = useCallback((changes: EdgeChangeset<Edge>) => {
    if (ro) return
    const removed = new Set(changes.getByType('remove').map((c) => Number(c.id.slice(1))))
    if (removed.size) update((d) => ({ ...d, transitions: d.transitions.filter((_, i) => !removed.has(i)) }))
  }, [ro, update])

  const onConnect = useCallback((c: Connection) => {
    if (ro || !draft || !c.source || !c.target) return
    const src = draft.stages.find((s) => s.key === c.source)
    const used = new Set(draft.transitions.filter((t) => t.from_stage_key === c.source).map((t) => t.trigger))
    const trigger = outcomesFor(src).find((o) => !used.has(o) && o !== '*') ?? 'success'
    update((d) => ({ ...d, transitions: [...d.transitions, { from_stage_key: c.source!, to_stage_key: c.target!, trigger, label: '', priority: 0 }] }))
    setEdgeEdit(draft.transitions.length)
  }, [draft, ro, update])

  function addStage(type: string) {
    if (!draft || ro) return
    const key = uniqueKey(draft, type === 'automatic' ? 'step' : type)
    const center = rf.screenToFlowPosition({ x: window.innerWidth / 2, y: window.innerHeight / 2 })
    const st = newStage(type, key, `${stageMeta[type]?.label ?? type} ${draft.stages.length + 1}`, { x: center.x - 100 + Math.random() * 40, y: center.y - 40 + Math.random() * 40 })
    update((d) => ({ ...d, stages: [...d.stages, st], start_stage_key: d.start_stage_key || key }))
    setSelected(key)
    setOpenStage(key)
  }

  function deleteStage(key: string) {
    update((d) => ({
      ...d,
      stages: d.stages.filter((s) => s.key !== key),
      transitions: d.transitions.filter((t) => t.from_stage_key !== key && t.to_stage_key !== key),
      start_stage_key: d.start_stage_key === key ? '' : d.start_stage_key,
    }))
    setOpenStage(null)
    setSelected(null)
  }

  function updateStage(oldKey: string, s: Stage) {
    update((d) => {
      const renamed = oldKey !== s.key
      return {
        ...d,
        stages: d.stages.map((x) => (x.key === oldKey ? s : x)),
        transitions: renamed ? d.transitions.map((t) => ({ ...t, from_stage_key: t.from_stage_key === oldKey ? s.key : t.from_stage_key, to_stage_key: t.to_stage_key === oldKey ? s.key : t.to_stage_key })) : d.transitions,
        start_stage_key: renamed && d.start_stage_key === oldKey ? s.key : d.start_stage_key,
      }
    })
    if (oldKey !== s.key) setOpenStage(s.key)
  }

  // -------------------------------------------------------------- actions
  async function save(silent = false) {
    if (!draft) return false
    setBusy('save')
    try {
      const r = await api.saveVersion(draft.id, draft)
      setDraft(r.version)
      setIssues(r.issues)
      setDirty(false)
      qc.setQueryData(['version', draft.id], r.version)
      if (!silent) toast.success('Draft saved')
      return true
    } catch (e: any) {
      toast.error(e.message)
      return false
    } finally {
      setBusy('')
    }
  }
  async function validate() {
    if (!draft) return
    if (dirty && !(await save(true))) return
    const r = await api.validateVersion(draft.id)
    setIssues(r.issues)
    toast[r.issues.some((i) => i.level === 'error') ? 'error' : 'success'](r.issues.length ? `${r.issues.length} issue(s)` : 'No issues found')
  }
  async function publish() {
    if (!draft) return
    if (dirty && !(await save(true))) return
    setBusy('publish')
    try {
      const r = await api.publishVersion(draft.id)
      toast.success(`v${r.version.version} published — new orders use it immediately`)
      qc.invalidateQueries({ queryKey: ['workflow', id] })
      qc.invalidateQueries({ queryKey: ['versions', id] })
      qc.invalidateQueries({ queryKey: ['version', draft.id] })
    } catch (e: any) {
      if (e.body?.issues) setIssues(e.body.issues)
      toast.error(e.message)
    } finally {
      setBusy('')
    }
  }
  async function newDraft() {
    if (!draft) return
    try {
      const v = await api.createVersion(id, draft.id)
      toast.success(`Draft v${v.version} created from v${draft.version}`)
      qc.invalidateQueries({ queryKey: ['workflow', id] })
      qc.invalidateQueries({ queryKey: ['versions', id] })
      nav(`/workflows/${id}/v/${v.id}`)
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  async function deleteDraft() {
    if (!draft || !confirmAction(`Delete draft v${draft.version}?`)) return
    try {
      await api.deleteVersion(draft.id)
      toast.success('Draft deleted')
      qc.invalidateQueries({ queryKey: ['workflow', id] })
      qc.invalidateQueries({ queryKey: ['versions', id] })
      nav(`/workflows/${id}`)
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  async function archive() {
    if (!draft) return
    await api.archiveVersion(draft.id).then(() => toast.success(`v${draft.version} archived — it no longer starts new orders; running orders finish normally`)).catch((e) => toast.error(e.message))
    qc.invalidateQueries({ queryKey: ['workflow', id] })
    qc.invalidateQueries({ queryKey: ['versions', id] })
    qc.invalidateQueries({ queryKey: ['version', draft.id] })
  }
  async function restore() {
    if (!draft) return
    await api.restoreVersion(draft.id)
      .then(() => {
        const newer = versions?.some((v) => v.status === 'published' && v.version > draft.version)
        toast.success(newer
          ? `v${draft.version} restored. A newer published version is still the default; callers must request version ${draft.version} explicitly`
          : `v${draft.version} restored — new orders use it again`)
      })
      .catch((e) => toast.error(e.message))
    qc.invalidateQueries({ queryKey: ['workflow', id] })
    qc.invalidateQueries({ queryKey: ['versions', id] })
    qc.invalidateQueries({ queryKey: ['version', draft.id] })
  }
  function startLiveEdit() {
    setLiveEdit(true)
    toast.info(`Editing v${draft?.version} live. Nothing changes until you click "Save live"`)
  }
  function discardLive() {
    if (dirty && !confirmAction('Discard your live changes?')) return
    if (loaded) setDraft(structuredClone(loaded))
    setDirty(false)
    setIssues([])
    setLiveEdit(false)
  }
  async function saveLive(note: string) {
    if (!draft) return
    setBusy('live')
    try {
      const r = await api.saveVersionLive(draft.id, draft, draft.revision, note)
      setDraft(r.version)
      setIssues(r.issues)
      setDirty(false)
      setLiveEdit(false)
      setLiveSaveOpen(false)
      qc.setQueryData(['version', draft.id], r.version)
      qc.invalidateQueries({ queryKey: ['revisions', draft.id] })
      toast.success(`v${r.version.version} updated live (revision ${r.version.revision}). ` +
        (r.active_orders ? `${r.active_orders} running order(s) use it from their next stage.` : 'New orders use it immediately.'))
    } catch (e: any) {
      if (e.body?.issues) setIssues(e.body.issues)
      toast.error(e.message)
    } finally {
      setBusy('')
    }
  }
  async function loadRevision(rev: number) {
    if (!draft) return
    try {
      const r = await api.versionRevision(draft.id, rev)
      if (!r.definition) return
      const d = r.definition
      update((cur) => ({ ...cur, start_stage_key: d.start_stage_key, settings: d.settings, changelog: d.changelog, stages: d.stages ?? [], transitions: d.transitions ?? [] }))
      setLiveEdit(true)
      setHistoryOpen(false)
      toast.info(`Revision ${rev} loaded into the editor. Review it, then "Save live" to roll back`)
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  async function testRun() {
    if (!draft || !wf) return
    if (liveEdit && dirty) {
      toast.error('Save or discard your live changes before a test run')
      return
    }
    if (dirty && !(await save(true))) return
    try {
      const r = await api.initiate({ workflow_key: wf.key, version: draft.version, payload: draft.settings.sample_payload ?? {}, allow_draft: draft.status === 'draft', metadata: { test_run: true } })
      toast.success(`Test order ${r.reference} started`)
      nav(`/orders/${r.order_id}`)
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  async function exportJson() {
    if (!draft) return
    const doc = await api.exportVersion(draft.id)
    download(`${wf?.key}-v${draft.version}.json`, doc)
  }

  const setLastOutputs = useCallback((k: string, o: Record<string, unknown>) => setLastOutputsState((m) => ({ ...m, [k]: o })), [])

  if (isLoading || !draft || !wf) return <div className="p-6"><Spinner /></div>
  const stageOpen = openStage ? draft.stages.find((s) => s.key === openStage) : null
  const errors = issues.filter((i) => i.level === 'error')

  return (
    <div className="flex h-full flex-col">
      {/* toolbar */}
      <div className="flex flex-wrap items-center gap-2 border-b border-slate-200 bg-white px-4 py-2.5">
        <Button variant="ghost" size="icon" onClick={() => nav('/workflows')}><ArrowLeft className="h-4 w-4" /></Button>
        <div className="mr-2 min-w-0">
          <div className="truncate text-sm font-semibold">{wf.name}</div>
          <div className="font-mono text-[11px] text-slate-500">{wf.key}</div>
        </div>
        <Select value={draft.id} onChange={(e) => nav(`/workflows/${id}/v/${e.target.value}`)} className="h-8 w-auto text-xs">
          {versions?.map((v) => <option key={v.id} value={v.id}>v{v.version} · {v.status}</option>)}
        </Select>
        <StatusBadge status={draft.status} />
        {draft.status !== 'draft' && draft.revision > 1 && (
          <span title={`Edited live${draft.edited_by ? ` by ${draft.edited_by}` : ''}${draft.edited_at ? ` on ${new Date(draft.edited_at).toLocaleString()}` : ''}`}>
            <Badge tone="violet">rev {draft.revision}</Badge>
          </span>
        )}
        {liveEdit && <Badge tone="amber">live edit</Badge>}
        {dirty && <Badge tone="amber">unsaved</Badge>}
        <div className="ml-auto flex flex-wrap items-center gap-1.5">
          {isAdmin && <Button size="sm" variant="outline" onClick={() => setSettingsOpen(true)}><Settings2 className="h-3.5 w-3.5" />Settings</Button>}
          {isAdmin && draft.status === 'draft' && (
            <>
              <Button size="sm" variant="outline" onClick={validate}><CheckCircle2 className="h-3.5 w-3.5" />Validate</Button>
              <Button size="sm" variant="outline" loading={busy === 'save'} onClick={() => save()}><Save className="h-3.5 w-3.5" />Save draft</Button>
              <Button size="sm" variant="ghost" onClick={deleteDraft} title="Delete draft"><Trash2 className="h-3.5 w-3.5" /></Button>
            </>
          )}
          {isAdmin && draft.status !== 'archived' && <Button size="sm" variant="outline" onClick={testRun} title="Start an order with the sample payload"><FlaskConical className="h-3.5 w-3.5" />Test run</Button>}
          {isAdmin && <Button size="sm" variant="ghost" onClick={exportJson} title="Export JSON"><Download className="h-3.5 w-3.5" /></Button>}
          {isAdmin && draft.status !== 'draft' && <Button size="sm" variant="ghost" onClick={() => setHistoryOpen(true)} title="Live edit history"><RotateCcw className="h-3.5 w-3.5" /></Button>}
          {isAdmin && !liveEdit && draft.status === 'published' && <Button size="sm" variant="ghost" onClick={archive} title="Archive version (stops new orders on it; running orders finish)"><Archive className="h-3.5 w-3.5" /></Button>}
          {isAdmin && !liveEdit && draft.status === 'archived' && <Button size="sm" variant="outline" onClick={restore} title="Publish this version again so it can start new orders"><ArchiveRestore className="h-3.5 w-3.5" />Restore</Button>}
          {isAdmin && !liveEdit && draft.status !== 'draft' && <Button size="sm" variant="outline" onClick={startLiveEdit} title="Change this version in place, without creating a draft"><Pencil className="h-3.5 w-3.5" />Edit live</Button>}
          {isAdmin && liveEdit && <Button size="sm" variant="ghost" onClick={discardLive}><X className="h-3.5 w-3.5" />Discard</Button>}
          {isAdmin && liveEdit && <Button size="sm" variant="primary" disabled={!dirty} onClick={() => setLiveSaveOpen(true)}><Save className="h-3.5 w-3.5" />Save live</Button>}
          {isAdmin && !liveEdit && draft.status !== 'draft' && !wf.draft_version_id && <Button size="sm" variant="primary" onClick={newDraft}><CopyPlus className="h-3.5 w-3.5" />Edit as new version</Button>}
          {isAdmin && draft.status === 'draft' && <Button size="sm" variant="primary" loading={busy === 'publish'} onClick={publish}><Rocket className="h-3.5 w-3.5" />Publish</Button>}
        </div>
      </div>

      {liveEdit && (
        <div className="flex items-center gap-2 border-b border-amber-200 bg-amber-50 px-4 py-1.5 text-xs text-amber-900">
          <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
          <span>
            Editing <b>published v{draft.version}</b> in place. When you save, new orders
            {draft.active_orders ? <> and the <b>{draft.active_orders} running order(s)</b> on this version</> : null} use the change from their next stage.
            The previous definition is kept in the history so you can roll back.
          </span>
        </div>
      )}
      <LiveSaveDialog open={liveSaveOpen} draft={draft} busy={busy === 'live'} onClose={() => setLiveSaveOpen(false)} onSave={saveLive} />
      {historyOpen && <HistoryDialog draft={draft} onClose={() => setHistoryOpen(false)} onLoad={loadRevision} />}

      <div className="relative flex min-h-0 flex-1">
        {/* palette */}
        {!ro && (
          <div className="w-48 shrink-0 space-y-1 border-r border-slate-200 bg-white p-3">
            <div className="mb-2 text-[10px] font-semibold uppercase tracking-wide text-slate-400">Add stage</div>
            {Object.entries(stageMeta).map(([t, m]) => (
              <button key={t} onClick={() => addStage(t)} className="flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-xs text-slate-700 hover:bg-slate-100">
                <StageIcon type={t} className="h-6 w-6" />{m.label}
              </button>
            ))}
            <div className="pt-4 text-[10.5px] leading-relaxed text-slate-400">
              Drag from a node's right handle to another node to connect. Click an edge to set its trigger (outcome). Press <kbd>Del</kbd> to remove the selection.
            </div>
          </div>
        )}
        <div className="relative flex-1">
          <ReactFlow
            nodes={nodes}
            edges={edges}
            nodeTypes={nodeTypes}
            onNodesChange={onNodesChange}
            onEdgesChange={onEdgesChange}
            onConnect={onConnect}
            onNodeClick={(_, n) => { setSelected(n.id); setOpenStage(n.id) }}
            onEdgeClick={(_, e) => setEdgeEdit(Number(e.id.slice(1)))}
            onPaneClick={() => setSelected(null)}
            nodesConnectable={!ro}
            deleteKeyCode={ro ? null : ['Delete', 'Backspace']}
            fitView
            fitViewOptions={{ padding: 0.2 }}
            minZoom={0.2}
          >
            <Background gap={18} color="#e2e8f0" />
            <Controls showInteractive={false} />
            <MiniMap pannable zoomable className="!bg-white" nodeColor={() => '#c7d2fe'} />
          </ReactFlow>
          {draft.stages.length === 0 && (
            <div className="pointer-events-none absolute inset-0 flex items-center justify-center">
              <div className="rounded-xl border border-dashed border-slate-300 bg-white/80 px-6 py-5 text-center text-sm text-slate-500">
                Empty workflow. Add a stage from the palette on the left.
              </div>
            </div>
          )}
          {issues.length > 0 && (
            <div className="absolute bottom-3 left-3 max-h-48 w-[420px] overflow-y-auto rounded-lg border border-slate-200 bg-white p-2.5 shadow-lg">
              <div className="mb-1 flex items-center justify-between text-xs font-semibold">
                <span className="flex items-center gap-1"><AlertTriangle className="h-3.5 w-3.5 text-amber-600" />{errors.length} error(s), {issues.length - errors.length} warning(s)</span>
                <button className="text-slate-400 hover:text-slate-700" onClick={() => setIssues([])}>dismiss</button>
              </div>
              {issues.map((i, n) => (
                <button key={n} onClick={() => i.stage_key && setOpenStage(i.stage_key)} className="block w-full rounded px-1 py-0.5 text-left text-[11px] hover:bg-slate-50">
                  <span className={i.level === 'error' ? 'text-rose-600' : 'text-amber-600'}>{i.level}</span>{' '}
                  {i.stage_key && <code className="text-slate-500">{i.stage_key}</code>} {i.message}
                </button>
              ))}
            </div>
          )}
        </div>
      </div>

      {stageOpen && (
        <StageDrawer
          // stable across a rename of the open stage (its key changes, its position doesn't)
          key={`${draft.id}:${draft.stages.indexOf(stageOpen)}`}
          version={draft}
          stage={stageOpen}
          ro={ro}
          globals={globalKeys}
          onChange={(s) => updateStage(stageOpen.key, s)}
          onClose={() => setOpenStage(null)}
          onDelete={() => deleteStage(stageOpen.key)}
          lastOutputs={lastOutputs}
          setLastOutputs={setLastOutputs}
        />
      )}
      {edgeEdit !== null && draft.transitions[edgeEdit] && (
        <EdgeDialog
          t={draft.transitions[edgeEdit]}
          source={draft.stages.find((s) => s.key === draft.transitions[edgeEdit].from_stage_key)}
          ro={ro}
          onClose={() => setEdgeEdit(null)}
          onSave={(t) => { update((d) => ({ ...d, transitions: d.transitions.map((x, i) => (i === edgeEdit ? t : x)) })); setEdgeEdit(null) }}
          onDelete={() => { update((d) => ({ ...d, transitions: d.transitions.filter((_, i) => i !== edgeEdit) })); setEdgeEdit(null) }}
        />
      )}
      {settingsOpen && (
        <SettingsDialog
          draft={draft}
          ro={ro}
          wf={wf}
          onClose={() => setSettingsOpen(false)}
          onApply={(patch) => { update((d) => ({ ...d, ...patch })); setSettingsOpen(false) }}
          onWorkflowSaved={() => qc.invalidateQueries({ queryKey: ['workflow', id] })}
        />
      )}
    </div>
  )
}

function confirmAction(msg: string) {
  // native confirm is acceptable for destructive admin actions
  return window.confirm(msg)
}

function EdgeDialog({ t, source, ro, onClose, onSave, onDelete }: { t: Transition; source?: Stage; ro: boolean; onClose: () => void; onSave: (t: Transition) => void; onDelete: () => void }) {
  const [v, setV] = useState(t)
  const outcomes = outcomesFor(source)
  return (
    <Dialog open onClose={onClose} title={<span>Transition <code className="text-xs">{t.from_stage_key} → {t.to_stage_key}</code></span>}
      footer={!ro && (<>
        <Button variant="ghost" className="mr-auto text-rose-600" onClick={onDelete}><Trash2 className="h-4 w-4" />Delete</Button>
        <Button variant="outline" onClick={onClose}>Cancel</Button>
        <Button variant="primary" onClick={() => onSave(v)}>Apply</Button>
      </>)}>
      <div className="space-y-3">
        <Field label="Trigger (source outcome)" hint="* = any outcome">
          <div className="flex flex-wrap gap-1">
            {outcomes.map((o) => (
              <button key={o} type="button" disabled={ro} onClick={() => setV({ ...v, trigger: o })}
                className={`rounded-md border px-2 py-1 font-mono text-[11px] ${v.trigger === o ? 'border-indigo-500 bg-indigo-50 text-indigo-700' : 'border-slate-200 text-slate-600'}`}>{o}</button>
            ))}
          </div>
          <Input className="mt-2 h-8 font-mono text-xs" value={v.trigger} disabled={ro} onChange={(e) => setV({ ...v, trigger: e.target.value })} placeholder="custom outcome" />
        </Field>
        <Field label="Label (optional)"><Input value={v.label} disabled={ro} onChange={(e) => setV({ ...v, label: e.target.value })} /></Field>
        <Field label="Priority" hint="lower wins when several match"><Input type="number" value={v.priority} disabled={ro} onChange={(e) => setV({ ...v, priority: Number(e.target.value) })} className="w-28" /></Field>
        <p className="text-[11px] text-slate-500">Routing: exact trigger match → <code>*</code> → <code>success</code> (for non-negative outcomes). With no match the order completes, or fails for <code>failure</code>/<code>rejected</code>/<code>timeout</code>.</p>
      </div>
    </Dialog>
  )
}

function SettingsDialog({ draft, wf, ro, onClose, onApply, onWorkflowSaved }: {
  draft: WorkflowVersion; wf: { id: string; name: string; description: string; tags: string[] }; ro: boolean
  onClose: () => void; onApply: (p: Partial<WorkflowVersion>) => void; onWorkflowSaved: () => void
}) {
  const [start, setStart] = useState(draft.start_stage_key)
  const [comp, setComp] = useState(draft.settings.compensation_stage_key ?? '')
  const [sample, setSample] = useState(pretty(draft.settings.sample_payload ?? {}))
  const [required, setRequired] = useState((draft.settings.required_fields ?? []).join(', '))
  const [maxSteps, setMaxSteps] = useState(draft.settings.max_steps ?? 0)
  const [changelog, setChangelog] = useState(draft.changelog)
  const [name, setName] = useState(wf.name)
  const [desc, setDesc] = useState(wf.description)
  const [tags, setTags] = useState(wf.tags.join(', '))
  const parsed = tryParse(sample)

  const apply = async () => {
    if (!parsed.ok) return toast.error('Sample payload is not valid JSON')
    try {
      await api.updateWorkflow(wf.id, { name, description: desc, tags: tags.split(',').map((s) => s.trim()).filter(Boolean) })
      onWorkflowSaved()
    } catch (e: any) {
      toast.error(e.message)
    }
    if (ro) return onClose()
    onApply({
      start_stage_key: start, changelog,
      settings: { ...draft.settings, compensation_stage_key: comp || undefined, sample_payload: parsed.value ?? {}, required_fields: required.split(',').map((s) => s.trim()).filter(Boolean), max_steps: maxSteps || undefined },
    })
  }
  return (
    <Dialog open wide onClose={onClose} title="Workflow & version settings"
      footer={<><Button variant="outline" onClick={onClose}>Close</Button><Button variant="primary" onClick={apply}>Apply</Button></>}>
      <div className="grid gap-4 md:grid-cols-2">
        <div className="space-y-3">
          <Field label="Workflow name"><Input value={name} onChange={(e) => setName(e.target.value)} /></Field>
          <Field label="Description"><Textarea rows={3} value={desc} onChange={(e) => setDesc(e.target.value)} className="font-sans text-sm" /></Field>
          <Field label="Tags" hint="comma separated"><Input value={tags} onChange={(e) => setTags(e.target.value)} /></Field>
          <hr className="border-slate-100" />
          <Field label="Start stage">
            <Select value={start} disabled={ro} onChange={(e) => setStart(e.target.value)}>
              <option value="">— select —</option>
              {draft.stages.map((s) => <option key={s.key} value={s.key}>{s.name} ({s.key})</option>)}
            </Select>
          </Field>
          <Field label="Compensation stage" hint="runs on cancel with compensate=true">
            <Select value={comp} disabled={ro} onChange={(e) => setComp(e.target.value)}>
              <option value="">— none —</option>
              {draft.stages.map((s) => <option key={s.key} value={s.key}>{s.name} ({s.key})</option>)}
            </Select>
          </Field>
          <Field label="Required payload fields" hint="validated at /initiate"><Input value={required} disabled={ro} onChange={(e) => setRequired(e.target.value)} placeholder="order_id, customer.id" className="font-mono text-xs" /></Field>
          <Field label="Max steps per run" hint="loop guard, default 500"><Input type="number" value={maxSteps} disabled={ro} onChange={(e) => setMaxSteps(Number(e.target.value))} className="w-32" /></Field>
          <Field label="Changelog"><Input value={changelog} disabled={ro} onChange={(e) => setChangelog(e.target.value)} /></Field>
        </div>
        <div>
          <Field label="Sample order payload" hint="drives the variable picker & test runs">
            <Textarea rows={24} value={sample} disabled={ro} onChange={(e) => setSample(e.target.value)} />
          </Field>
          {!parsed.ok && <div className="mt-1 text-[11px] text-rose-600">{parsed.error}</div>}
        </div>
      </div>
    </Dialog>
  )
}

function LiveSaveDialog({ open, draft, busy, onClose, onSave }: { open: boolean; draft: WorkflowVersion; busy: boolean; onClose: () => void; onSave: (note: string) => void }) {
  const [note, setNote] = useState('')
  useEffect(() => { if (open) setNote('') }, [open])
  return (
    <Dialog open={open} onClose={onClose} title={`Save live changes to v${draft.version}`}
      footer={<>
        <Button variant="ghost" onClick={onClose}>Cancel</Button>
        <Button variant="primary" loading={busy} onClick={() => onSave(note)}><Save className="h-3.5 w-3.5" />Save live (revision {draft.revision + 1})</Button>
      </>}>
      <div className="space-y-3 text-sm text-slate-700">
        <p>This changes the published version in place. No draft or new version number is created.</p>
        <ul className="list-disc space-y-1 pl-5 text-xs text-slate-600">
          <li>New orders use the change immediately.</li>
          <li>{draft.active_orders
            ? <><b>{draft.active_orders} running order(s)</b> on v{draft.version} use it from their next stage. Stages they are on cannot be removed or change type.</>
            : <>No orders are running on this version right now.</>}</li>
          <li>The server refuses the change if the workflow has validation errors.</li>
          <li>The current definition (revision {draft.revision}) is kept in the history.</li>
        </ul>
        <Field label="What changed and why" hint="shown in the history and in the running orders' audit trail">
          <Input value={note} onChange={(e) => setNote(e.target.value)} placeholder="e.g. fix privileges endpoint URL" />
        </Field>
      </div>
    </Dialog>
  )
}

function HistoryDialog({ draft, onClose, onLoad }: { draft: WorkflowVersion; onClose: () => void; onLoad: (rev: number) => void }) {
  const { data, isLoading } = useQuery({ queryKey: ['revisions', draft.id], queryFn: () => api.versionRevisions(draft.id) })
  return (
    <Dialog open onClose={onClose} title={`Live edit history · v${draft.version}`} wide>
      <div className="space-y-2 text-sm">
        <div className="rounded-md border border-slate-200 px-3 py-2">
          <div className="font-medium">Revision {draft.revision} <span className="text-xs font-normal text-slate-500">(current)</span></div>
          <div className="text-xs text-slate-500">{draft.edited_at ? `edited by ${draft.edited_by ?? '?'} · ${new Date(draft.edited_at).toLocaleString()}` : 'as published'}</div>
        </div>
        {isLoading && <Spinner />}
        {!isLoading && !data?.length && <p className="text-xs text-slate-500">No live edits yet. Revision 1 is the version as published.</p>}
        {data?.map((r: VersionRevision) => (
          <div key={r.id} className="flex items-start justify-between gap-3 rounded-md border border-slate-200 px-3 py-2">
            <div className="min-w-0">
              <div className="font-medium">Revision {r.revision}</div>
              <div className="text-xs text-slate-500">replaced by {r.replaced_by} · {new Date(r.replaced_at).toLocaleString()}</div>
              {r.note && <div className="mt-0.5 text-xs text-slate-700">“{r.note}” <span className="text-slate-400">(note of the edit that replaced it)</span></div>}
            </div>
            <Button size="sm" variant="outline" onClick={() => onLoad(r.revision)} title="Load this definition into the editor (then Save live to roll back)"><RotateCcw className="h-3.5 w-3.5" />Load</Button>
          </div>
        ))}
      </div>
    </Dialog>
  )
}
