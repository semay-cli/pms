import { useRef, useState } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Upload, Workflow as WfIcon } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { useAuth } from '@/lib/auth'
import { Badge, Button, Card, Dialog, Empty, Field, Input, PageHeader, Spinner, Textarea } from '@/components/ui'
import { fmtAgo, slugify } from '@/lib/utils'

export function Workflows() {
  const { hasRole } = useAuth()
  const nav = useNavigate()
  const qc = useQueryClient()
  const { data, isLoading } = useQuery({ queryKey: ['workflows'], queryFn: api.workflows })
  const [open, setOpen] = useState(false)
  const [form, setForm] = useState({ key: '', name: '', description: '' })
  const fileRef = useRef<HTMLInputElement>(null)

  const create = useMutation({
    mutationFn: () => api.createWorkflow({ ...form, key: form.key || slugify(form.name) }),
    onSuccess: (w) => {
      qc.invalidateQueries({ queryKey: ['workflows'] })
      toast.success(`Workflow ${w.key} created`)
      nav(`/workflows/${w.id}`)
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const onImport = async (f: File) => {
    try {
      const doc = JSON.parse(await f.text())
      const r = await api.importWorkflow(doc)
      toast.success(`Imported into ${r.workflow.key} (draft v${r.version.version})`)
      qc.invalidateQueries({ queryKey: ['workflows'] })
      nav(`/workflows/${r.workflow.id}/v/${r.version.id}`)
    } catch (e: any) {
      toast.error(`Import failed: ${e.message}`)
    }
  }

  return (
    <div className="mx-auto max-w-6xl p-6">
      <PageHeader
        title="Workflows"
        subtitle="Order types: visual, versioned graphs of REST, SOAP, database, decision, approval and automatic stages"
        actions={hasRole('workflow_admin') && (
          <>
            <input ref={fileRef} type="file" accept="application/json" className="hidden" onChange={(e) => e.target.files?.[0] && onImport(e.target.files[0])} />
            <Button variant="outline" onClick={() => fileRef.current?.click()}><Upload className="h-4 w-4" />Import</Button>
            <Button variant="primary" onClick={() => setOpen(true)}><Plus className="h-4 w-4" />New workflow</Button>
          </>
        )}
      />
      {isLoading && <Spinner />}
      {data?.length === 0 && <Card><Empty icon={<WfIcon className="h-10 w-10" />} title="No workflows yet">Create one to start designing an order process.</Empty></Card>}
      <div className="grid gap-3 md:grid-cols-2 lg:grid-cols-3">
        {data?.map((w) => (
          <Link key={w.id} to={`/workflows/${w.id}`}>
            <Card className="h-full p-4 transition hover:border-indigo-300 hover:shadow-md">
              <div className="flex items-start justify-between gap-2">
                <div className="min-w-0">
                  <div className="truncate font-semibold">{w.name}</div>
                  <div className="font-mono text-xs text-slate-500">{w.key}</div>
                </div>
                <div className="flex shrink-0 gap-1">
                  {w.published_version > 0 ? <Badge tone="green">v{w.published_version} live</Badge> : <Badge tone="slate">unpublished</Badge>}
                  {w.draft_version_id && <Badge tone="amber">draft</Badge>}
                </div>
              </div>
              <p className="mt-2 line-clamp-2 text-xs text-slate-600">{w.description || 'No description'}</p>
              <div className="mt-3 flex items-center justify-between text-[11px] text-slate-400">
                <div className="flex gap-1">{w.tags.map((t) => <span key={t} className="rounded bg-slate-100 px-1.5 text-slate-500">{t}</span>)}</div>
                <span>updated {fmtAgo(w.updated_at)}</span>
              </div>
            </Card>
          </Link>
        ))}
      </div>

      <Dialog open={open} onClose={() => setOpen(false)} title="New workflow"
        footer={<><Button variant="outline" onClick={() => setOpen(false)}>Cancel</Button><Button variant="primary" loading={create.isPending} onClick={() => create.mutate()} disabled={!form.name}>Create</Button></>}>
        <div className="space-y-3">
          <Field label="Name"><Input value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} placeholder="e.g. B2B Order Fulfillment" autoFocus /></Field>
          <Field label="Key" hint="used by the external API: workflow_key">
            <Input value={form.key} onChange={(e) => setForm({ ...form, key: e.target.value.toLowerCase() })} placeholder={slugify(form.name || 'my_workflow')} className="font-mono" />
          </Field>
          <Field label="Description"><Textarea value={form.description} onChange={(e) => setForm({ ...form, description: e.target.value })} rows={3} className="font-sans text-sm" /></Field>
        </div>
      </Dialog>
    </div>
  )
}
