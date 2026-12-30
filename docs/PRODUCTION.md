# Production: traffic, reliability, security and operations

What the engine does to stay correct and responsive under real traffic, and what to configure. Start with
[§1 checklist](#1-go-live-checklist); every later section explains one area. Multi-instance basics (advisory locks,
crash takeover, graceful drain) are in [OPERATIONS §6](OPERATIONS.md#6-running-several-instances).

| Area | Section | Code |
|---|---|---|
| Go-live checklist | [§1](#1-go-live-checklist) | |
| Transactional outbox | [§2](#2-transactional-outbox) | `engine/engine.go` (`txOut`, `flush`), `engine/outbox.go`, `store/outbox.go` |
| Sweeper: lost timers, escalation, stalled orders | [§3](#3-sweeper) | `engine/sweeper.go`, `store/sweep.go` |
| Health probes and drain | [§4](#4-health-probes) | `api/protect.go` |
| Backpressure: body limits, rate limit, load shedding | [§5](#5-backpressure) | `api/protect.go`, `store/ratelimit.go` |
| Outbound calls: SSRF guard, bulkheads, circuit breakers | [§6](#6-outbound-calls) | `executor/outbound.go` |
| Secrets: encryption at rest, redaction | [§7](#7-secrets) | `store/crypto.go`, `engine/redact.go`, `executor/rest.go` (`maskHTTP`) |
| Metrics, tracing, alerts | [§8](#8-metrics-tracing-and-alerts) | `telemetry/prometheus.go`, `executor/trace.go`, `deploy/prometheus/alerts.yml` |
| Audit log | [§9](#9-audit-log) | `api/audit.go`, `store/audit.go` |
| Webhooks | [§10](#10-webhooks) | `webhook/`, `api/webhooks.go`, `store/webhooks.go` |
| Bulk order actions | [§11](#11-bulk-order-actions) | `api/bulk.go` |
| Approval escalation | [§12](#12-approval-escalation) | `executor/logic.go`, `engine/sweeper.go` |
| Promoting workflows between environments | [§13](#13-promoting-workflows) | `api/promote.go` |
| Database: pools, PgBouncer, replica, retention, backups | [§14](#14-database) | `db/db.go`, `cmd/server/main.go` |
| Migrations without downtime | [§15](#15-migrations-without-downtime) | `db/migrations` |
| Kubernetes (Helm), CI, load testing | [§16](#16-deployment-artifacts) | `deploy/helm/pms`, `.github/workflows/ci.yml`, `deploy/loadtest` |

Schema: migration `0006_production.sql` (tables `outbox`, `rate_limits`, `audit_log`, `webhooks`, `webhook_deliveries`;
approval escalation columns; order indexes).

---

## 1. Go-live checklist

| Setting | Why |
|---|---|
| `APP_ENV=production` | Turns on the production defaults: API docs off, `OUTBOUND_BLOCK_PRIVATE=true`, warnings for unsafe settings |
| `KEYCLOAK_ENABLED=true`, `AUTH_COOKIE_SECURE=true` | With auth off every request runs as the dev admin |
| `SECRETS_KEY` (`openssl rand -base64 32`) | Encrypts secret variables, connection DSNs and webhook secrets in the database ([§7](#7-secrets)). Keep it in your secret manager; losing it means re-entering every secret |
| `BROKER=rabbitmq` | The memory broker is single-instance only |
| `OUTBOUND_ALLOW_HOSTS` | The internal hosts that stages may call (they are blocked otherwise) |
| `RATE_LIMIT_INITIATE_PER_MIN`, `MAX_QUEUE_DEPTH` | Protect the engine from a runaway client and from overload ([§5](#5-backpressure)) |
| `DB_POOL_MAX` × instances < Postgres `max_connections` | Or put PgBouncer in front ([§14](#14-database)) |
| `ORDER_RETENTION` | Finished orders are kept forever by default |
| `METRICS_TOKEN` or block `/metrics` at the ingress | `/metrics` is unauthenticated otherwise |
| Scrape `/metrics`, load `deploy/prometheus/alerts.yml` | Dead letters, stuck outbox, stalled orders, 5xx rate, open breakers, failing webhooks |
| Orchestrator kill grace > `SHUTDOWN_TIMEOUT` + `READINESS_DRAIN_DELAY` | Running stages finish during a deploy (Helm default 45s) |
| Backups with point-in-time recovery | [§14](#14-database) |
| A k6 run at the expected peak on staging | [§16](#16-deployment-artifacts) |

---

## 2. Transactional outbox

**Problem.** The engine commits state, then publishes the messages that move the order on. A crash, or a broker outage,
between the commit and the publish lost the message: the order stayed `RUNNING` with nothing to wake it.

**Now.** Every engine transaction goes through `Engine.txOut`, which writes the messages and events into the `outbox`
table **in the same transaction** as the state change. After the commit, `flush` publishes them right away and deletes
the rows, so the normal path costs one insert and one delete per message. If the publish fails, the rows stay.
A relay on every instance (`RunOutboxRelay`, every 2s) picks up rows older than 10s with `FOR UPDATE SKIP LOCKED`,
leases them for 30s and publishes them. Delayed messages keep their delay (`available_at`).

* Delivery is **at least once**: a crash after the publish and before the delete republishes. Consumers were already
  idempotent (`trigger_msg_id`, `run_seq`; AGENTS.md invariants 3 and 4).
* The rows are visible: `/api/v1/health/ready` → `outbox.pending`, `outbox.oldest_age_s`, metric `pms_outbox_oldest_seconds`.
  A growing age means the broker is unreachable (alert `PMSOutboxStuck`).

---

## 3. Sweeper

One instance at a time (advisory try-lock `pms:sweeper`) runs every `SWEEP_INTERVAL` (default 1m):

| Job | What |
|---|---|
| Lost approval timers | An approval whose `due_at` is more than a minute past and is still pending gets its timeout applied, as if the delayed timeout message had arrived (it can be lost if the broker's delayed queue is purged) |
| Escalation | [§12](#12-approval-escalation) |
| Stalled orders | An active order (`RUNNING`, `WAITING`) untouched for longer than `STUCK_AFTER` (default 15m) with no pending outbox message gets the event `order.stalled` once, and counts in the gauge `pms_orders_stalled`. Find them with the Orders page *Stalled* switch or `GET /orders?stalled_minutes=15`; act with [bulk actions](#11-bulk-order-actions) |

Each action increments `pms_sweeper_actions_total{action=…}`.

---

## 4. Health probes

| Endpoint | Meaning | Use as |
|---|---|---|
| `GET /api/v1/health/live` | The process is up | liveness and startup probe |
| `GET /api/v1/health/ready` | DB answers, broker connected, not draining; reports outbox backlog and open circuit breakers. 503 when not ready | readiness probe, load balancer health check |
| `GET /api/v1/health` | Legacy combined check (unchanged) | |

On SIGTERM the instance first reports **not ready** for `READINESS_DRAIN_DELAY` (5s) so load balancers stop sending
traffic, then stops accepting work and lets running stages finish (`SHUTDOWN_TIMEOUT`).
Workers (`APP_MODE=worker`) serve the two probes and `/metrics` on `HTTP_ADDR` and nothing else.

---

## 5. Backpressure

| Control | Default | Behaviour |
|---|---|---|
| `HTTP_BODY_LIMIT_MB` | 20 | Any request body above it: 413 |
| `INITIATE_BODY_LIMIT_KB` | 1024 | `POST /orders/initiate` body above it: 413 |
| `HTTP_READ_TIMEOUT` / `HTTP_WRITE_TIMEOUT` / `HTTP_IDLE_TIMEOUT` | 60s / 60s / 120s | Slow clients can't hold connections forever |
| `RATE_LIMIT_INITIATE_PER_MIN` | 0 (off) | Initiates per minute **per channel and per caller**, counted in Postgres so the limit holds across instances. Over it: 429 with `Retry-After`. If the counter can't be read the request passes (fail-open) |
| `MAX_QUEUE_DEPTH` | 0 (off) | When the work queue holds more messages than this, initiates are refused with 503 and `Retry-After: 5` (load shedding). Operations on existing orders still run, so the backlog drains |

Shed requests count in `pms_http_shed_total{reason=rate_limit|queue_depth}`. Clients should retry 429 and 503 with the same
`Idempotency-Key`.

---

## 6. Outbound calls

All REST/SOAP stages and webhooks go through one transport (`executor.Outbound`):

* **SSRF guard.** With `OUTBOUND_BLOCK_PRIVATE=true` (the production default) calls to loopback, private, link-local,
  CGNAT and unique-local addresses are refused. The check runs on the **resolved IP at dial time**, so DNS tricks and
  redirects can't bypass it. Cloud metadata addresses (`169.254.169.254`, `fd00:ec2::254`) are always refused.
  `OUTBOUND_ALLOW_HOSTS` lists exceptions as host names or CIDRs (`erp.internal,10.20.0.0/16`). Note: local mocks on
  `localhost` need `OUTBOUND_ALLOW_HOSTS=localhost,127.0.0.1` when you run in production mode.
* **Bulkhead.** At most `OUTBOUND_MAX_PER_HOST` (32) concurrent calls per host and instance, so one slow partner can't
  take every worker.
* **Circuit breaker.** After `BREAKER_FAILURES` (5) consecutive failures (connection errors or 5xx) calls to that host
  fail fast for `BREAKER_COOLDOWN` (30s). Then one probe call is let through: success closes the breaker. A fast failure is
  a normal stage failure, so the stage's retry policy applies (with ±20% jitter on the delay, so retries don't arrive in waves).
  Open breakers show in `/health/ready`, the Monitoring page and `pms_breakers_open`.
* **Database stages.** A database stage whose connection points at the engine's own database (same host, port and
  database) may not reference the engine schema, change `search_path` or call `set_config`, unless `ALLOW_INTERNAL_SQL=true`.

---

## 7. Secrets

* **At rest.** With `SECRETS_KEY` set (32 bytes, base64), secret variables, connection DSNs and webhook signing secrets are
  stored AES-256-GCM encrypted (`enc:v1:` prefix). On start-up, one instance (under a lock) encrypts values still in plain text.
  Without the key they stay plain text (warning in production). An encrypted value can't be read without the key: the API
  reports an error instead of returning ciphertext.
* **In results.** The values of secret variables are replaced by `••••(secret)` in stored stage requests, responses,
  inputs, errors and in the live-test panel, including JSON- and URL-escaped forms. Values shorter than 4 characters are not
  redacted (they would match everywhere): use real secrets.
* **In URLs.** Query parameters that look like credentials (`token`, `key`, `secret`, `password`, `signature`, …) and URL
  user-info are masked in stored requests.

---

## 8. Metrics, tracing and alerts

**Prometheus.** `GET /metrics` (on every instance, `METRICS_ENABLED=true`) exposes the same series as the Monitoring page,
cumulative, with histograms in seconds and an `instance_name` label:

| Series | Labels |
|---|---|
| `pms_http_requests_seconds` (histogram) | `method`, `route`, `status` (2xx…5xx) |
| `pms_stage_executions_seconds` (histogram) | `workflow`, `stage`, `type`, `result` |
| `pms_engine_messages_seconds` (histogram) | `type`, `result` |
| `pms_order_events_total` | `event`, `workflow`, `channel` |
| `pms_sweeper_actions_total`, `pms_http_shed_total`, `pms_breaker_opened_total`, `pms_webhook_deliveries_total`, `pms_outbox_relayed_total` | see above |
| `pms_outbox_pending`, `pms_outbox_oldest_seconds`, `pms_queue_messages{queue}`, `pms_orders_stalled`, `pms_breakers_open`, `pms_webhook_pending`, `pms_webhook_failed_24h` | gauges |

Set `METRICS_TOKEN` to require `Authorization: Bearer <token>`.

**Alerts.** `deploy/prometheus/alerts.yml`: dead letters, work backlog, outbox stuck, stalled orders, 5xx rate, stage
failure rate per workflow, open breakers, failing webhooks, API p95, instance down.

**Tracing.** Each order gets a `trace_id`: taken from a W3C `traceparent` header on initiate, or generated. It is in the
initiate response, in `order.metadata.trace_id`, available to templates as `meta.trace_id`, on every log line about the
order's stages, and sent as a `traceparent` header on every outbound REST/SOAP call. Search logs or a tracing backend by it
to follow one order across systems.

---

## 9. Audit log

Every successful or failed **mutating** API call (POST/PUT/PATCH/DELETE) except order initiation is recorded in
`audit_log`: time, actor, roles, method, route pattern, path, target ids, status, request id, IP. Request bodies are never
stored. Browse it in Settings → **Audit log** or `GET /api/v1/admin/audit?actor=&q=&before=&limit=`.
Kept for `AUDIT_RETENTION` (365 days).

---

## 10. Webhooks

Settings → **Webhooks** (or `/api/v1/admin/webhooks`) registers HTTPS endpoints that receive order lifecycle events:
`order.initiated`, `order.completed`, `order.failed`, `order.cancelled`, `order.retried`, `order.stalled`, `stage.completed`,
`stage.failed`, `stage.recovered`, `approval.requested`, `approval.escalated` … Filter with exact names or `order.*`; an empty
list means all events.

* Deliveries are queued **in the same transaction** as the event (through the outbox), so a committed event is never
  missed. They are sent at least once: dedupe on `X-PMS-Event-Id`.
* Retries: 30s, doubling up to 1h, at most 10 attempts (about 4 hours), then `failed`. Redeliver from the deliveries list.
* Headers: `X-PMS-Event`, `X-PMS-Event-Id`, `X-PMS-Delivery`, `X-PMS-Signature: t=<unix>,v1=<hex>` where
  `v1 = HMAC-SHA256(secret, "<t>.<raw body>")`.
* A new or changed webhook is picked up by every instance within 10s.

Verifying on the receiver (Python):

```python
import hmac, hashlib, time
def verify(secret: bytes, header: str, body: bytes, tolerance=300) -> bool:
    parts = dict(p.split("=", 1) for p in header.split(","))
    expected = hmac.new(secret, parts["t"].encode() + b"." + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, parts["v1"]) and abs(time.time() - int(parts["t"])) < tolerance
```

Go: `webhook.Verify(secret, header, body, tolerance)`.

---

## 11. Bulk order actions

On the Orders page, tick orders (or filter, e.g. *Failed at stage* `charge_card`, or *Stalled*) and choose **Bulk action**:
retry, resume, skip or cancel. API: `POST /api/v1/orders/bulk` (operator role):

```json
{ "action": "retry", "filter": { "status": "FAILED", "failed_stage_key": "charge_card" },
  "reason": "PSP outage 14:00-14:20", "dry_run": true, "max": 500 }
```

`dry_run` only counts the matches. Each order goes through the same engine operation as the single-order buttons, so the
stage flags (retryable, skippable) and `run_seq` fencing apply; orders that can't take the action are listed with the reason
and left unchanged. The reason is recorded on each order (the Orders page asks for one for cancel and skip). At most 500 orders per call.

---

## 12. Approval escalation

An approval stage can set `escalate_after_seconds` and `escalate_roles` (Builder → approval stage → *Escalation*). When the
task is still pending after that time, the sweeper adds the roles to the task's candidate roles (the original approvers
keep access) and emits `approval.escalated`, which webhooks can turn into a page or a mail. Escalation must come before the
timeout (validation warns otherwise).

---

## 13. Promoting workflows

Export a version in one environment, then check it in the next before importing:

```bash
curl -X POST "$STAGING/api/v1/workflows/import?dry_run=true" -H 'Content-Type: application/json' --data-binary @export.json
```

The answer compares the document with the version published there: stages and transitions added, removed and changed
(canvas positions are ignored), the `vars.*` the definition references but that environment doesn't define, missing
database connections, and validation issues. Nothing is written. Without `dry_run` the import creates a draft as before;
publish it after defining the missing variables. Variables and connections are per environment by design: the same
`vars.ERP_URL` resolves to each environment's own value.

---

## 14. Database

* **Pool size.** `DB_POOL_MAX` (20) per instance. Keep instances × pool below Postgres `max_connections`, minus headroom.
* **PgBouncer.** For many instances, put PgBouncer in transaction mode in front
  (`docker compose --profile scale` starts one on 6432). Point `DATABASE_URL` at it with
  `default_query_exec_mode=simple_protocol` (pgx prepared statements don't survive transaction pooling) and set
  `DATABASE_DIRECT_URL` to Postgres itself: migrations and session advisory locks use that pool.
* **Read replica.** `DATABASE_READ_URL` serves order lists, search, dashboard stats and the audit log. Replica lag shows as
  slightly stale lists; everything that changes state reads the primary.
* **Retention.** `ORDER_RETENTION` (e.g. `2160h` = 90 days) deletes finished orders older than that, with their executions,
  events and tasks, in batches. Also purged: idempotency keys (`IDEMPOTENCY_TTL_HOURS`), delivered/failed webhook
  deliveries (7 days), audit entries (`AUDIT_RETENTION`), rate-limit windows and sign-in counters.
  At high volume (tens of millions of orders) partition `orders`, `stage_executions` and `order_events` by month and drop
  old partitions instead; retention by `DELETE` is designed for moderate volumes.
* **Backups.** Use continuous archiving with point-in-time recovery (managed Postgres, pgBackRest or WAL-G), not only nightly
  dumps: orders change every second. Test a restore regularly. After a restore, outbox rows and unacked messages are
  replayed; consumers are idempotent so this is safe. Keep `SECRETS_KEY` backed up separately from the database.

---

## 15. Migrations without downtime

Migrations run automatically at start-up under a lock, while old instances still run. So every migration must be
compatible with the previous release (**expand, then contract**):

1. Add columns as nullable or with a default; add tables and indexes. Use `CREATE INDEX CONCURRENTLY` for large tables in a
   separate migration file (it can't run inside a transaction).
2. Deploy code that writes both the old and new shape and reads the new one.
3. Only in a **later** release drop or rename the old column.

Never edit an applied migration; add a new one. Test the upgrade on a copy of production data before release.

---

## 16. Deployment artifacts

* **Helm** (`deploy/helm/pms`): separate `api` and `worker` deployments from one image, probes wired to §4, HPA on CPU for
  the API, optional KEDA `ScaledObject` scaling workers on RabbitMQ queue length, PodDisruptionBudgets, ServiceMonitor,
  read-only root file system. Secrets come from an existing Secret (`existingSecret`).
* **CI** (`.github/workflows/ci.yml`): gofmt, vet and race tests for the backend, mocks build, UI typecheck and build, then the
  30 end-to-end fixtures against real Postgres and RabbitMQ.
* **Load test** (`deploy/loadtest/initiate.js`, [k6](https://k6.io)): a constant arrival rate of initiates plus a few virtual
  users that follow orders to completion. Thresholds: under 1% errors, p95 initiate under 300 ms, p95 completion under 5s.
  `k6 run -e PMS_API_URL=… -e RATE=200 -e DURATION=10m deploy/loadtest/initiate.js`. Run it against staging, watch the
  Monitoring page and the alerts while it runs, and raise `WORKER_CONCURRENCY`, worker replicas or `DB_POOL_MAX` where
  the bottleneck shows.
