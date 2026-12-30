// k6 load test: order intake and end-to-end completion.
//
//   k6 run deploy/loadtest/initiate.js                                  # defaults below
//   k6 run -e PMS_API_URL=https://pms.staging.example.com -e TOKEN=... \
//          -e WORKFLOW=list_building -e RATE=200 -e DURATION=10m deploy/loadtest/initiate.js
//
// Run it against a staging stack seeded with the demo workflows
// (SEED_DEMO=true) and the mock services, never against production.
// Thresholds encode the SLOs; k6 exits non-zero when one is missed.
import http from 'k6/http'
import { check, sleep } from 'k6'
import { Counter, Trend } from 'k6/metrics'

const API = __ENV.PMS_API_URL || 'http://localhost:8080'
const WORKFLOW = __ENV.WORKFLOW || 'list_building'
const RATE = Number(__ENV.RATE || 50) // initiates per second
const DURATION = __ENV.DURATION || '5m'
const headers = { 'Content-Type': 'application/json', 'X-Channel': __ENV.CHANNEL || 'api' }
if (__ENV.TOKEN) headers.Authorization = `Bearer ${__ENV.TOKEN}`

// unique per request, so every initiate creates a new order
const key = () => `lt-${__VU}-${__ITER}-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`

const completion = new Trend('order_completion_ms', true)
const notFinished = new Counter('orders_not_finished')

export const options = {
  scenarios: {
    intake: {
      executor: 'constant-arrival-rate', rate: RATE, timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: Math.max(20, RATE * 2), maxVUs: Math.max(100, RATE * 10), exec: 'initiate',
    },
    // a few VUs follow orders to completion to measure end-to-end latency
    follow: { executor: 'constant-vus', vus: 5, duration: DURATION, exec: 'follow' },
  },
  thresholds: {
    'http_req_failed{scenario:intake}': ['rate<0.01'],          // < 1% errors (429/503 count as errors)
    'http_req_duration{scenario:intake}': ['p(95)<300', 'p(99)<1000'],
    order_completion_ms: ['p(95)<5000'],
    orders_not_finished: ['count<5'],
  },
}

function payload() {
  return JSON.stringify({ workflow_key: WORKFLOW, payload: { region: 'EMEA', customer: { id: 'CUST-001', name: 'Load Test' } } })
}

export function initiate() {
  const res = http.post(`${API}/api/v1/orders/initiate`, payload(), { headers: { ...headers, 'Idempotency-Key': key() } })
  check(res, { 'accepted': (r) => r.status === 202 || r.status === 200 })
}

export function follow() {
  const res = http.post(`${API}/api/v1/orders/initiate`, payload(), { headers: { ...headers, 'Idempotency-Key': key() } })
  if (res.status !== 202 && res.status !== 200) return sleep(1)
  const id = res.json('order_id')
  const start = Date.now()
  for (let i = 0; i < 60; i++) {
    sleep(0.5)
    const o = http.get(`${API}/api/v1/orders/${id}`, { headers, tags: { name: 'order_status' } })
    const st = o.status === 200 ? o.json('order.status') : ''
    if (['COMPLETED', 'FAILED', 'CANCELLED'].includes(st)) {
      completion.add(Date.now() - start)
      return
    }
  }
  notFinished.add(1)
}
