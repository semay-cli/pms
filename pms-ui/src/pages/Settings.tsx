import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Database, KeyRound, Pencil, Plus, RadioTower, Trash2, Zap } from 'lucide-react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { useAuth } from '@/lib/auth'
import type { Connection, Variable } from '@/lib/types'
import { Badge, Button, Card, CardHeader, Dialog, Field, Input, PageHeader, Select, Switch, Tabs } from '@/components/ui'
import { JsonBlock } from '@/components/common'

export function Settings() {
  const [tab, setTab] = useState<'connections' | 'variables' | 'system'>('connections')
  return (
    <div className="mx-auto max-w-5xl p-6">
      <PageHeader title="Settings" subtitle="Integration settings shared by all workflows — no restart needed" />
      <Tabs value={tab} onChange={setTab} className="mb-4" tabs={[
        { value: 'connections', label: 'Database connections' },
        { value: 'variables', label: 'Global variables & secrets' },
        { value: 'system', label: 'System & queues' },
      ]} />
      {tab === 'connections' && <Connections />}
      {tab === 'variables' && <Variables />}
      {tab === 'system' && <SystemPanel />}
    </div>
  )
}

function Connections() {
  const qc = useQueryClient()
  const { data } = useQuery({ queryKey: ['connections'], queryFn: api.connections })
  const [edit, setEdit] = useState<Partial<Connection> | null>(null)
  const save = async () => {
    try {
      await api.saveConnection(edit!)
      toast.success('Connection saved')
      setEdit(null)
      qc.invalidateQueries({ queryKey: ['connections'] })
      qc.invalidateQueries({ queryKey: ['connection-names'] })
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  return (
    <Card>
      <CardHeader title="Database connections" subtitle="Used by Database stages. Point them at any Postgres/MySQL database — e.g. a dedicated schema per integration."
        actions={<Button size="sm" variant="primary" onClick={() => setEdit({ driver: 'postgres', read_only: false })}><Plus className="h-3.5 w-3.5" />Add</Button>} />
      <div className="divide-y divide-slate-100">
        {data?.map((c) => (
          <div key={c.id} className="flex items-center gap-3 px-5 py-3">
            <Database className="h-4 w-4 text-emerald-600" />
            <div className="min-w-0 flex-1">
              <div className="flex items-center gap-2 text-sm font-medium">{c.name} <Badge>{c.driver}</Badge>{c.read_only && <Badge tone="blue">read-only</Badge>}</div>
              <div className="truncate font-mono text-[11px] text-slate-500">{c.dsn}</div>
              {c.description && <div className="text-xs text-slate-500">{c.description}</div>}
            </div>
            <Button size="sm" variant="outline" onClick={() => api.testConnection(c.id).then((r) => (r.ok ? toast.success(`${c.name}: connection OK`) : toast.error(r.error)))}><Zap className="h-3.5 w-3.5" />Test</Button>
            <Button size="icon" variant="ghost" onClick={() => setEdit({ ...c, dsn: '' })}><Pencil className="h-3.5 w-3.5" /></Button>
            <Button size="icon" variant="ghost" onClick={() => window.confirm(`Delete ${c.name}?`) && api.deleteConnection(c.id).then(() => qc.invalidateQueries({ queryKey: ['connections'] }))}><Trash2 className="h-3.5 w-3.5" /></Button>
          </div>
        ))}
      </div>
      {edit && (
        <Dialog open onClose={() => setEdit(null)} title={edit.id ? 'Edit connection' : 'New connection'}
          footer={<><Button variant="outline" onClick={() => setEdit(null)}>Cancel</Button><Button variant="primary" onClick={save}>Save</Button></>}>
          <div className="space-y-3">
            <Field label="Name" hint="referenced by stages"><Input value={edit.name ?? ''} onChange={(e) => setEdit({ ...edit, name: e.target.value })} className="font-mono" /></Field>
            <Field label="Driver"><Select value={edit.driver} onChange={(e) => setEdit({ ...edit, driver: e.target.value as 'postgres' | 'mysql' })}><option value="postgres">PostgreSQL</option><option value="mysql">MySQL</option></Select></Field>
            <Field label="DSN" hint={edit.id ? 'leave blank to keep current' : undefined}>
              <Input value={edit.dsn ?? ''} onChange={(e) => setEdit({ ...edit, dsn: e.target.value })} className="font-mono text-xs"
                placeholder={edit.driver === 'mysql' ? 'user:pass@tcp(host:3306)/db' : 'host=localhost user=u password=p dbname=db sslmode=disable search_path=my_schema'} />
            </Field>
            <Field label="Description"><Input value={edit.description ?? ''} onChange={(e) => setEdit({ ...edit, description: e.target.value })} /></Field>
            <Switch checked={!!edit.read_only} onChange={(v) => setEdit({ ...edit, read_only: v })} label={<span className="text-xs">Read-only (blocks exec mode)</span>} />
          </div>
        </Dialog>
      )}
    </Card>
  )
}

function Variables() {
  const qc = useQueryClient()
  const { data } = useQuery({ queryKey: ['variables'], queryFn: api.variables })
  const [edit, setEdit] = useState<Partial<Variable> | null>(null)
  const save = async () => {
    try {
      await api.saveVariable(edit!)
      toast.success('Variable saved')
      setEdit(null)
      qc.invalidateQueries({ queryKey: ['variables'] })
    } catch (e: any) {
      toast.error(e.message)
    }
  }
  return (
    <Card>
      <CardHeader title="Global variables" subtitle={<>Referenced in any template as <code>{'{{vars.KEY}}'}</code> — base URLs, API keys, tenant ids… Secrets are write-only in the UI.</>}
        actions={<Button size="sm" variant="primary" onClick={() => setEdit({ is_secret: false })}><Plus className="h-3.5 w-3.5" />Add</Button>} />
      <table className="w-full text-sm">
        <tbody className="divide-y divide-slate-100">
          {data?.map((v) => (
            <tr key={v.id}>
              <td className="px-5 py-2.5 font-mono text-xs font-medium">{v.is_secret ? <KeyRound className="mr-1 inline h-3.5 w-3.5 text-amber-600" /> : null}{v.key}</td>
              <td className="px-3 py-2.5 font-mono text-xs text-slate-600">{v.is_secret ? '••••••••' : v.value}</td>
              <td className="px-3 py-2.5 text-xs text-slate-500">{v.description}</td>
              <td className="px-5 py-2.5 text-right">
                <Button size="icon" variant="ghost" onClick={() => setEdit(v)}><Pencil className="h-3.5 w-3.5" /></Button>
                <Button size="icon" variant="ghost" onClick={() => window.confirm(`Delete ${v.key}?`) && api.deleteVariable(v.id).then(() => qc.invalidateQueries({ queryKey: ['variables'] }))}><Trash2 className="h-3.5 w-3.5" /></Button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {edit && (
        <Dialog open onClose={() => setEdit(null)} title={edit.id ? 'Edit variable' : 'New variable'}
          footer={<><Button variant="outline" onClick={() => setEdit(null)}>Cancel</Button><Button variant="primary" onClick={save}>Save</Button></>}>
          <div className="space-y-3">
            <Field label="Key"><Input value={edit.key ?? ''} onChange={(e) => setEdit({ ...edit, key: e.target.value.toUpperCase().replace(/[^\w]/g, '_') })} className="font-mono" /></Field>
            <Field label="Value" hint={edit.id && edit.is_secret ? 'leave blank to keep current' : undefined}>
              <Input type={edit.is_secret ? 'password' : 'text'} value={edit.value ?? ''} onChange={(e) => setEdit({ ...edit, value: e.target.value })} className="font-mono" />
            </Field>
            <Field label="Description"><Input value={edit.description ?? ''} onChange={(e) => setEdit({ ...edit, description: e.target.value })} /></Field>
            <Switch checked={!!edit.is_secret} onChange={(v) => setEdit({ ...edit, is_secret: v })} label={<span className="text-xs">Secret (masked in UI)</span>} />
          </div>
        </Dialog>
      )}
    </Card>
  )
}

function SystemPanel() {
  const { config, principal } = useAuth()
  const qc = useQueryClient()
  const { data: broker } = useQuery({ queryKey: ['broker'], queryFn: api.brokerStats, refetchInterval: 3000 })
  const { data: dlq } = useQuery({ queryKey: ['dlq'], queryFn: api.dlq, refetchInterval: 5000 })
  return (
    <div className="space-y-4">
      <Card>
        <CardHeader title={<span className="flex items-center gap-2"><RadioTower className="h-4 w-4 text-indigo-600" />Message broker</span>} subtitle="Work queue, dead-letter queue and consumers" />
        <div className="p-4"><JsonBlock data={broker} /></div>
      </Card>
      <Card>
        <CardHeader title={`Dead-letter queue (${dlq?.length ?? 0})`} subtitle="Messages that could not be processed after redeliveries. Replay moves them back to the work queue."
          actions={<Button size="sm" variant="outline" disabled={!dlq?.length} onClick={() => api.replayDlq().then((r) => { toast.success(`Replayed ${r.replayed}`); qc.invalidateQueries({ queryKey: ['dlq'] }) })}>Replay all</Button>} />
        <div className="p-4"><JsonBlock data={dlq} /></div>
      </Card>
      <Card>
        <CardHeader title="Runtime configuration" />
        <div className="grid gap-4 p-4 md:grid-cols-2">
          <JsonBlock title="Public config" data={config} />
          <JsonBlock title="Current principal" data={principal} />
        </div>
      </Card>
    </div>
  )
}
