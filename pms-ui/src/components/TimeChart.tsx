// Small dependency-free time-series chart (SVG): stacked bars for counts per
// step, lines for latencies and gauges. Hover shows a crosshair and one
// tooltip listing every series at that time; a table view shows the numbers.
import { useEffect, useMemo, useRef, useState } from 'react'
import { Table2 } from 'lucide-react'
import { cn } from '@/lib/utils'

export interface ChartSeries {
  label: string
  color: string
  points: [number, number | null][]
}

// Reference palette (light): categorical slots in fixed order, plus status steps.
export const SERIES = ['#257de0', '#f47230', '#00b894', '#f2a600', '#ee7fac', '#008a17', '#6a4ce2', '#ec4647']
export const STATUS = { good: '#0aac23', warning: '#fbb315', serious: '#f18a59', critical: '#dc3c3d', neutral: '#94a3b8' }

const H = 170
const PAD = { l: 44, r: 10, t: 8, b: 22 }

function niceMax(v: number) {
  if (v <= 0) return 1
  const p = Math.pow(10, Math.floor(Math.log10(v)))
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p
  return 10 * p
}

const fmtTime = (ms: number, spanMs: number) => {
  const d = new Date(ms)
  return spanMs > 36 * 3600e3
    ? d.toLocaleString(undefined, { weekday: 'short', hour: '2-digit', minute: '2-digit' })
    : d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })
}

export function fmtNum(v: number | null | undefined, unit = '') {
  if (v === null || v === undefined || Number.isNaN(v)) return '–'
  const abs = Math.abs(v)
  if (Number.isInteger(v) && abs < 1e4) return unit ? `${v} ${unit}` : String(v)
  const s = abs >= 1e6 ? `${(v / 1e6).toFixed(1)}M` : abs >= 1e4 ? `${(v / 1e3).toFixed(1)}k` : abs >= 100 ? v.toFixed(0) : abs >= 10 ? v.toFixed(1) : v.toFixed(2).replace(/\.?0+$/, '')
  return unit ? `${s} ${unit}` : s
}

export function TimeChart({ title, series, kind = 'line', unit = '', empty = 'No data in this range', className }: {
  title: string
  series: ChartSeries[]
  kind?: 'line' | 'bar'
  unit?: string
  empty?: string
  className?: string
}) {
  const wrap = useRef<HTMLDivElement>(null)
  const [w, setW] = useState(520)
  const [hover, setHover] = useState<number | null>(null)
  const [table, setTable] = useState(false)

  // track width (no ResizeObserver polyfill needed in modern browsers)
  const ro = useMemo(() => new ResizeObserver((e) => setW(Math.max(240, Math.floor(e[0].contentRect.width)))), [])
  useEffect(() => () => ro.disconnect(), [ro])
  const setRef = (el: HTMLDivElement | null) => {
    if (wrap.current) ro.unobserve(wrap.current)
    wrap.current = el
    if (el) ro.observe(el)
  }

  const xs = series[0]?.points.map((p) => p[0]) ?? []
  const n = xs.length
  // bars: an all-zero range is empty; lines (gauges): a sampled 0 is data
  const hasData = series.some((s) => s.points.some((p) => p[1] !== null && (kind === 'line' || p[1] !== 0)))
  const stackTotals = xs.map((_, i) => series.reduce((a, s) => a + (s.points[i]?.[1] ?? 0), 0))
  const rawMax = kind === 'bar' ? Math.max(0, ...stackTotals) : Math.max(0, ...series.flatMap((s) => s.points.map((p) => p[1] ?? 0)))
  const yMax = niceMax(rawMax)
  const iw = w - PAD.l - PAD.r
  const ih = H - PAD.t - PAD.b
  const slot = n > 0 ? iw / n : iw
  const x = (i: number) => PAD.l + slot * i + slot / 2
  const y = (v: number) => PAD.t + ih - (v / yMax) * ih
  const span = n > 1 ? xs[n - 1] - xs[0] : 0
  const ticks = [0, yMax / 2, yMax]
  const labelEvery = Math.max(1, Math.ceil(n / Math.max(2, Math.floor(iw / 90))))

  const onMove = (e: React.PointerEvent<SVGSVGElement>) => {
    const r = e.currentTarget.getBoundingClientRect()
    const i = Math.floor((e.clientX - r.left - PAD.l) / slot)
    setHover(i >= 0 && i < n ? i : null)
  }

  return (
    <div className={cn('min-w-0 rounded-lg border border-slate-200 bg-white p-3', className)}>
      <div className="mb-1 flex items-center gap-2">
        <div className="flex-1 text-[13px] font-medium text-slate-800">{title}</div>
        <button
          type="button"
          onClick={() => setTable((t) => !t)}
          className={cn('rounded p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700', table && 'bg-slate-100 text-slate-700')}
          title={table ? 'Show chart' : 'Show as table'}
          aria-pressed={table}
        >
          <Table2 className="h-3.5 w-3.5" />
        </button>
      </div>
      {series.length > 1 && (
        <div className="mb-1 flex flex-wrap gap-x-3 gap-y-0.5">
          {series.map((s) => (
            <span key={s.label} className="flex items-center gap-1 text-[11px] text-slate-600">
              <span className={cn('inline-block', kind === 'bar' ? 'h-2 w-2 rounded-sm' : 'h-0.5 w-3 rounded')} style={{ background: s.color }} />
              {s.label}
            </span>
          ))}
        </div>
      )}
      {table ? (
        <div className="max-h-[200px] overflow-auto">
          <table className="w-full text-[11px]">
            <thead className="sticky top-0 bg-white text-slate-500">
              <tr>
                <th className="py-1 text-left font-medium">Time</th>
                {series.map((s) => <th key={s.label} className="py-1 text-right font-medium">{s.label}</th>)}
              </tr>
            </thead>
            <tbody>
              {xs.map((t, i) => (
                <tr key={t} className="border-t border-slate-100">
                  <td className="py-0.5 text-slate-600">{fmtTime(t, span)}</td>
                  {series.map((s) => <td key={s.label} className="py-0.5 text-right tabular-nums text-slate-800">{fmtNum(s.points[i]?.[1] ?? null, unit)}</td>)}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <div ref={setRef} className="relative w-full min-w-0 overflow-hidden">
          {!hasData && <div className="pointer-events-none absolute inset-0 flex items-center justify-center text-xs text-slate-400">{empty}</div>}
          <svg width={w} height={H} onPointerMove={onMove} onPointerLeave={() => setHover(null)} role="img" aria-label={title} className="block select-none">
            {ticks.map((t) => (
              <g key={t}>
                <line x1={PAD.l} x2={w - PAD.r} y1={y(t)} y2={y(t)} stroke={t === 0 ? '#cbd5e1' : '#eef2f7'} />
                <text x={PAD.l - 6} y={y(t) + 3.5} textAnchor="end" className="fill-slate-400 text-[10px] tabular-nums">{fmtNum(t)}</text>
              </g>
            ))}
            {xs.map((t, i) => (i % labelEvery === 0 ? <text key={t} x={x(i)} y={H - 6} textAnchor="middle" className="fill-slate-400 text-[10px]">{fmtTime(t, span)}</text> : null))}
            {kind === 'bar'
              ? xs.map((_, i) => {
                  let acc = 0
                  const bw = Math.max(1, Math.min(18, slot - 2))
                  return (
                    <g key={i}>
                      {series.map((s) => {
                        const v = s.points[i]?.[1] ?? 0
                        if (v <= 0) return null
                        const y0 = y(acc)
                        acc += v
                        const y1 = y(acc)
                        const h = Math.max(1, y0 - y1 - (acc - v > 0 ? 2 : 0)) // 2px surface gap between segments
                        return <rect key={s.label} x={x(i) - bw / 2} y={y1} width={bw} height={h} rx={Math.min(2, bw / 2)} fill={s.color} />
                      })}
                    </g>
                  )
                })
              : series.map((s) => {
                  let d = ''
                  let open = false
                  s.points.forEach((p, i) => {
                    if (p[1] === null) {
                      open = false
                      return
                    }
                    d += `${open ? 'L' : 'M'}${x(i).toFixed(1)},${y(p[1]).toFixed(1)}`
                    open = true
                  })
                  return <path key={s.label} d={d} fill="none" stroke={s.color} strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" />
                })}
            {hover !== null && (
              <g pointerEvents="none">
                <line x1={x(hover)} x2={x(hover)} y1={PAD.t} y2={PAD.t + ih} stroke="#94a3b8" strokeDasharray="2 2" />
                {kind === 'line' &&
                  series.map((s) => {
                    const v = s.points[hover]?.[1]
                    return v === null || v === undefined ? null : <circle key={s.label} cx={x(hover)} cy={y(v)} r={4} fill={s.color} stroke="#fff" strokeWidth={2} />
                  })}
              </g>
            )}
          </svg>
          {hover !== null && (
            <div
              className="pointer-events-none absolute top-1 z-10 min-w-[130px] rounded-md border border-slate-200 bg-white px-2.5 py-1.5 text-[11px] shadow-md"
              style={x(hover) > w / 2 ? { right: w - x(hover) + 10 } : { left: x(hover) + 10 }}
            >
              <div className="mb-0.5 text-slate-500">{fmtTime(xs[hover], span)}</div>
              {series.map((s) => (
                <div key={s.label} className="flex items-center gap-1.5">
                  <span className="inline-block h-2 w-2 rounded-sm" style={{ background: s.color }} />
                  <span className="font-semibold tabular-nums text-slate-900">{fmtNum(s.points[hover]?.[1] ?? null, unit)}</span>
                  <span className="text-slate-600">{s.label}</span>
                </div>
              ))}
              {kind === 'bar' && series.length > 1 && <div className="mt-0.5 border-t border-slate-100 pt-0.5 text-slate-600">Total <span className="font-semibold tabular-nums text-slate-900">{fmtNum(stackTotals[hover], unit)}</span></div>}
            </div>
          )}
        </div>
      )}
    </div>
  )
}
