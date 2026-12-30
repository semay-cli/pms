# Operations: logging, idempotency, channels, stage controls, monitoring and scaling

This guide covers six topics (production hardening has its own guide, [PRODUCTION.md](PRODUCTION.md)) that help you run and troubleshoot the engine:

| Feature | What it gives you | Configure in |
|---|---|---|
| [Logging (zap)](#1-logging) | Structured logs to stdout, stderr and/or a rotating file, correlated by `request_id`, `order_id`, `reference`, `msg_id` | `.env` (`LOG_*`) |
| [Idempotency](#2-idempotency) | Safe client retries: a repeated request runs once and gets the same answer | `Idempotency-Key` header, `IDEMPOTENCY_TTL_HOURS` |
| [Channels](#3-channels) | Every order records where it came from (web, mobile, partner…); only configured channels are accepted | Settings → **Order channels**, `/api/v1/channels`, `DEFAULT_CHANNEL`, `CHANNEL_REQUIRED` |
| [Stage controls](#4-stage-controls-skippable--retryable) | Per stage: may operators skip it? may it be retried (automatically or manually)? | Builder → stage → **Reliability** tab |
| [Monitoring](#5-monitoring) | Charts and tables of API traffic, stage executions, order events, runtime, plus searchable captured logs; kept 2 days by default | **Monitoring** page, `TELEMETRY_*` |
| [Production](PRODUCTION.md) | Outbox, sweeper, probes, backpressure, SSRF guard and breakers, secret encryption, Prometheus and alerts, audit log, webhooks, bulk actions, escalation, Helm/CI/k6 | [docs/PRODUCTION.md](PRODUCTION.md) |
| [Several instances](#6-running-several-instances) | Scale out behind a load balancer; crashes and rolling deploys don't lose or duplicate stage runs; API docs off in production | `APP_ENV`, `API_DOCS_ENABLED`, `SHUTDOWN_TIMEOUT`, `STALL_GRACE` |

Code: `internal/logging`, `internal/api/idempotency.go`, `internal/api/router.go` (`requestLogger`), `internal/store/channels.go`,
`Engine.Initiate` / `Retry` / `Skip` / `applyResult`, migration `0002_channels_idempotency_stage_flags.sql`.

---

## 1. Logging

The server uses [zap](https://github.com/uber-go/zap). Each output (sink) has its own format, so you can have a readable
console and a JSON file at the same time.

| Variable | Default | Meaning |
|---|---|---|
| `LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error` |
| `LOG_OUTPUT` | `stdout` | Comma-separated sinks: `stdout`, `stderr`, `file` (for example `stdout,file`) |
| `LOG_FORMAT` | `console` | Format of stdout/stderr: `console` (coloured in a terminal) or `json` |
| `LOG_FILE` | `logs/pms-server.log` | File path. `./scripts/dev.sh` sets it to `.dev/logs/pms-server.json.log` |
| `LOG_FILE_FORMAT` | `json` | Format of the file sink |
| `LOG_FILE_MAX_SIZE_MB` / `_MAX_BACKUPS` / `_MAX_AGE_DAYS` / `_COMPRESS` | 100 / 5 / 14 / false | Rotation (lumberjack): rotate at the size, keep N files, delete old ones, gzip |
| `LOG_HTTP_REQUESTS` | `writes` | Which API requests get an **info** line: `all`, `writes` (POST/PUT/PATCH/DELETE plus every 4xx/5xx), `errors`, `none`. The rest are logged at debug |

Docker Compose defaults to JSON on stdout (`docker compose logs backend`).

Typical setups:

```bash
# local: readable terminal + JSON file to grep
LOG_OUTPUT=stdout,file LOG_LEVEL=info
# chasing a bug: every message the worker receives, every queued message, every GET
LOG_LEVEL=debug LOG_HTTP_REQUESTS=all
# production behind a log shipper
LOG_OUTPUT=stdout LOG_FORMAT=json
```

### What gets logged

| Logger | Line | Level | Key fields |
|---|---|---|---|
| `http` | `http request` | info/debug, error for 5xx | `request_id`, `method`, `path`, `route`, `status`, `took_ms`, `ip`, `actor`, `channel`, `idempotency_key`, `idempotent_replay`, `error` |
| `engine` | `message received` / `message handled` | debug | `msg_id`, `msg_type`, `order_id`, `stage`, `run_seq`, `attempt`, `queue_latency_ms`, `took_ms` |
| `engine` | `message handling failed` | error | an infrastructure error: the broker redelivers, then dead-letters |
| `engine` | `stage started` / `stage executed` / `stage execution failed` | info / info / warn | `reference`, `workflow_key`, `channel`, `stage_type`, `execution_id`, `result`, `outcome`, `http_status`, `missing_variables`, `error`, `retryable`, `took_ms` |
| `engine` | `stage retry scheduled` | warn | `next_attempt`, `max_retries`, `delay_ms`, `error` |
| `engine` | `order.initiated`, `order.completed`, `order.failed`, `order.cancelled`, `order.retried`, `stage.completed`, `stage.failed`, `stage.skipped`, `approval.requested` | info (warn for failures) | logged **after the commit**, from the outbox. `status`, `business_status`, `stage`, `outcome`, `by`, `reason` |
| `engine` | `publish failed; order may be stalled` | error | the broker refused the message after 3 tries; use Resume |
| `broker` | `transient handler error, redelivering` / `message dead-lettered` / `rabbitmq connection lost` | warn / error / error | `msg_id`, `redeliveries`, `delay_ms`, `error` |
| `stdlib` | anything a dependency prints with the standard `log` package | info | |

Every line also carries `service`, `env`, `caller` and `ts`. Durations are fractional milliseconds (`*_ms`).
Secrets are never logged: requests are logged as method and path only, without headers or bodies.

### Correlation

* Every API response has an **`X-Request-ID`** header. Send your own to tie a client call to the server logs.
* Lines logged while handling a request carry `request_id`. That includes `order.initiated`, `order.retried` and others raised by that request.
* Lines logged while processing a broker message carry `msg_id` and `order_id`. Stage lines add `reference`.

### Troubleshooting recipes (JSON file sink)

```bash
F=.dev/logs/pms-server.json.log
# everything about one order, in order
grep ORD-20261222-Y38NLA $F | jq -c '{ts, msg, stage, attempt, outcome, error}'
# (order_id appears on every engine line; reference on stage/lifecycle lines)
grep fbc7938b-e184-4a9e-93d1-e6ee826f221b $F | jq -r '[.ts,.msg,.stage,.result,.outcome,.error]|@tsv'
# which stages fail most, and why
jq -r 'select(.msg=="stage execution failed")|[.workflow_key,.stage,.error]|@tsv' $F | sort | uniq -c | sort -rn
# slow external calls
jq -c 'select(.msg=="stage executed" and .took_ms>1000)|{reference,stage,took_ms,http_status}' $F
# templates referencing missing data
jq -c 'select(.missing_variables)|{reference,stage,missing_variables}' $F
# a client says "my call failed": find it by the request id they got back
grep 7e7571ae-be6f-4b33-bb40-135590955807 $F
# rejected initiates (bad channel, reused key, validation)
jq -c 'select(.msg=="http request" and .status>=400)|{path,status,channel,actor,error}' $F
# redeliveries / dead letters (infrastructure problems, not business failures)
jq -c 'select(.logger=="broker")' $F
```

---

## 2. Idempotency

Networks fail after the server has acted. A client that retries must not create a second order or cancel twice.
There are two mechanisms.

### 2a. `POST /orders/initiate`: stored on the order

The key comes from the `Idempotency-Key` header or the `idempotency_key` body field. It is **scoped per channel**: `mobile`
and `partner` can both use key `123` without colliding.

| Request | Result |
|---|---|
| First request with key K | 202, new order. K and a fingerprint of the request are stored on the order |
| Same key, same request | **200**, the same order, `idempotent_replay: true` |
| Same key, different request | **422** `idempotency_key "K" was already used for a different request (order ORD-…); use a new key` |

The fingerprint is a sha256 of `workflow_key`, `version`, `payload` (canonical JSON, so key order and whitespace don't
matter) and `external_ref`. **`metadata` is excluded**, so tracing data may change between attempts. Order keys never
expire. Orders created before this feature have no fingerprint and are always replayed.

### 2b. Every other POST / PUT / PATCH / DELETE: `Idempotency-Key` header

This covers retry, cancel, skip, resume, approval decisions, and admin writes such as channels, variables and workflows.
The middleware (`internal/api/idempotency.go`) stores the **first response** in table `idempotency_keys`, scoped per
caller (principal subject):

| Situation | Answer |
|---|---|
| First request | The handler runs and its status and body are stored for `IDEMPOTENCY_TTL_HOURS` (default 24) |
| Same key, same method + path + body | The stored response is replayed with header **`Idempotent-Replayed: true`**. The handler does not run |
| Same key, different request | **422** |
| Same key while the first request is still running | **409** with `Retry-After: 1` |
| Handler answered 5xx, 401 or 403 | Not stored, so the same key can be retried |
| Handler answered another 4xx (e.g. 409 "order is COMPLETED") | Stored and replayed: the answer to that request doesn't change |

A record left in "processing" by a crashed server is taken over after 2 minutes. Expired records are purged hourly.

```bash
curl -X POST localhost:8080/api/v1/orders/$ID/retry -H 'Idempotency-Key: retry-7f3a' -H 'Content-Type: application/json' -d '{}'
# repeat it → same body, plus "Idempotent-Replayed: true"; the order was retried once (run_seq +1)
```

Client advice:
* Generate one key per **intent** (for example a UUID for "retry order X now") and reuse it only for retries of that intent.
* On 409 with `Retry-After`, wait and repeat.
* On 422, don't retry. Use a new key for a new request.

### 2c. Outbound: telling *other* services about retries

Stage retries re-send the same request to external services. When a service supports it, pass a stable key, for example
the order id or a value made from it. This is what the demo fulfillment stage does with `Idempotency-Key: {{meta.order_id}}`.
When a call must never be repeated, also mark the stage **not retryable** (§4).

---

## 3. Channels

A **channel** is a source of orders: the web console, a mobile app, a partner API or a batch import. Every order has
one. It is shown in the UI, filterable, and available to templates as **`{{meta.channel}}`**.

### How the channel is resolved on initiate

1. The body field `"channel": "mobile"`, otherwise
2. the header `X-Channel: mobile`, otherwise
3. `DEFAULT_CHANNEL` (`api`). With `CHANNEL_REQUIRED=true`, a missing channel is a 400 instead.

The channel must then **exist**, be **enabled** and **allow the workflow**. Otherwise the request is rejected with 422:

```json
{"error":"unprocessable: channel \"partner\" may not initiate workflow \"inventory_restock\" (allowed: order_fulfillment, credit_limit_review)","status":422}
{"error":"unprocessable: channel \"legacy_pos\" is disabled","status":422}
{"error":"unprocessable: unknown channel \"fax\" (configure it under Settings → Channels)","status":422}
```

The UI sends `channel: "web"`. The fixtures CLI sends the scenario's `channel`.

### Configuring channels

**Settings → Order channels**: add a channel, toggle it on or off, and pick the allowed workflows. No restart is needed. Or use the API (`workflow_admin`):

```bash
curl -X POST localhost:8080/api/v1/channels -H 'Content-Type: application/json' \
  -d '{"key":"kiosk","name":"In-store kiosk","enabled":true,"allowed_workflows":["order_fulfillment"]}'
curl -X PUT  localhost:8080/api/v1/channels/kiosk -H 'Content-Type: application/json' \
  -d '{"name":"In-store kiosk","enabled":false,"allowed_workflows":[]}'     # disable
curl localhost:8080/api/v1/channels                                       # list (+ default_channel, channel_required)
curl 'localhost:8080/api/v1/orders?channel=mobile'                        # orders from one channel
```

| Field | Meaning |
|---|---|
| `key` | What callers send. Lower case letters, digits, `_` and `-`. Cannot be changed |
| `enabled` | Disabled channels reject new orders. Existing orders are unaffected |
| `allowed_workflows` | Empty means any workflow. Otherwise only these workflow keys |

The migration creates `api` (the default) and `web` (the UI). `POST /admin/seed` (or `fixtures seed`) adds demo channels:
`mobile`, `partner` (order_fulfillment and credit_limit_review only), `batch` (inventory_restock only) and `legacy_pos` (disabled).
The default channel cannot be deleted; disable it instead. Deleting a channel keeps the key on its past orders.

Where the channel shows up:
* `orders.channel`, `GET /orders/:id`, the list filter `?channel=` and `GET /stats` → `by_channel`
* in the context as `meta.channel`, so stages can route on it. For example, a decision rule `meta.channel equals partner` can send partner orders to an approval.
* in every lifecycle event on `pms.events` (`channel` field) and in the engine log lines

**Trust:** the channel is what the caller claims. Combine it with authentication (roles) if a channel must be restricted to
particular clients. For example, give partners their own Keycloak client and check `meta.created_by` in a decision.

---

## 4. Stage controls: skippable / retryable

Each stage has two operator flags (builder → stage → **Reliability** tab). Both default to **on**, so existing workflows behave as before.

| Flag off | Effect |
|---|---|
| **Retryable** off (`"retryable": false`) | * **No automatic retries**: the retry policy is ignored, even for retryable errors such as a 503. The failure routes on `failure` immediately, and the event `stage.retry_disabled` is recorded.<br>* **No manual Retry or Resume that would re-run this stage** (409). Retrying from an *earlier* stage is still allowed; the flow passes through the stage again as a new run.<br>* Validation warns when `max_retries > 0` is set on such a stage. |
| **Skippable** off (`"skippable": false`) | `POST /orders/:id/skip` for this stage is refused with 409 `stage "x" is configured as not skippable` |

Use **retryable off** for calls that must never run twice, such as a non-idempotent payment capture or an irreversible
external action. Use **skippable off** for stages whose outcome later stages depend on, such as credit checks or payments.
A FAILED order on a stage that is neither retryable nor skippable can only be retried from an earlier stage or cancelled
(with compensation, if configured).

Visible in:
* the canvas, as `no retry` / `no skip` chips;
* the order page: Skip and Resume are disabled with a tooltip, and the retry dialog hides blocked stages;
* `GET /orders/:id` → `current_stage` / `failed_stage` carry `skippable` and `retryable`.

In the workflow JSON (export and import):

```json
{ "key": "capture_payment", "type": "rest", "retryable": false, "skippable": false, "retry_policy": { "max_retries": 0 }, "config": { … } }
```

Demo: the **Guarded Payment** workflow (`guarded_payment`). Run it with `"simulate_status": 503` to see a 503 that is
not retried, and an order whose Retry and Skip are both refused. Fixture scenario `gp-capture-locked`.

---

## 5. Monitoring

The **Monitoring** page (admins only) shows what this deployment has been doing over a chosen range (15 minutes to the retention):

* **Tiles**: API requests, 5xx rate, API p95, stage runs and failure rate, stage p95, orders started/failed, warning and error log lines.
* **Charts** (hover for values, the table icon shows the numbers): API requests per step by status class, API latency p50/p95/p99,
  stage executions by result, stage duration, order lifecycle events, log lines by level, and per server process: goroutines,
  heap, DB connections in use.
* **Tables**: busiest API routes (calls, 4xx, 5xx, avg/p95/max ms), stages with the most failures, orders by workflow.
* **Logs**: captured log lines, newest first, filtered by minimum level and a search over the message and fields
  (paste an `order_id`, `request_id` or stage key). Click a line for all its fields.
* **Retention and storage**: how long data is kept, which log levels are captured, how many rows / bytes are stored, and
  **Delete expired now**.

### What is collected

| Metric | Labels | Recorded in |
|---|---|---|
| `http_requests` (ms histogram) | method, route pattern (not the raw path), status class | API middleware |
| `stage_executions` (ms histogram, executor time only) | workflow, stage, type, result | engine, after the executor returns |
| `engine_messages` (ms histogram) | message type, ok/error | engine message handler |
| `order_events` (counter) | event (`order.*`, `stage.*`, `approval.*`), workflow, channel | engine, after commit |
| `go_goroutines`, `go_heap_mb`, `db_conns_in_use`, `db_conns_total` (gauges) | instance | sampled at every flush |

Labels never contain ids, so the number of series stays bounded. Log lines are copied from zap (same lines as stdout/file,
from `TELEMETRY_LOG_LEVEL` up, default `info`) with their structured fields. Like file logs, they never contain secrets.

Data is aggregated in memory and written every `TELEMETRY_FLUSH_INTERVAL` (15s): one row per series, process and minute.
Recording never blocks a request: if the log buffer (10 000 lines) fills up between flushes, lines are dropped and counted
(shown on the page).

### Where it is stored, and how long

| Setup | Metrics | Logs | Retention |
|---|---|---|---|
| default | Postgres `telemetry_metrics` | Postgres `telemetry_logs` | `TELEMETRY_RETENTION` (48h) or the value set on the page; cleanup every 10 min in batches; logs also capped at `TELEMETRY_LOG_MAX_ROWS` |
| `VICTORIA_METRICS_URL` set | VictoriaMetrics | Postgres (or VictoriaLogs when `VICTORIA_LOGS_URL` is set) | VictoriaMetrics / VictoriaLogs `-retentionPeriod` (compose: 2d); Postgres logs as above |

With Docker: `docker compose --profile telemetry up -d victoriametrics victorialogs`, then set
`VICTORIA_METRICS_URL=http://localhost:8428` and `VICTORIA_LOGS_URL=http://localhost:9428` (in compose:
`http://victoriametrics:8428`, `http://victorialogs:9428`). The page works the same; queries go through the backend
(MetricsQL / LogsQL), so the browser never talks to Victoria directly.
New data shows up after the flush interval plus a few seconds while Victoria makes it searchable
(up to ~15s for a series it has never seen), slightly later than with Postgres.

Changing the retention on the page stores it in `telemetry_settings`; every process (API and workers) picks it up within
a minute. Empty means the env default. File logs have their own limits: `LOG_FILE_MAX_SIZE_MB` × `LOG_FILE_MAX_BACKUPS`,
`LOG_FILE_MAX_AGE_DAYS`.

API: `GET /api/v1/monitoring/overview?range=1h`, `GET /monitoring/logs?range=1h&level=warn&q=…`,
`GET|PUT /monitoring/settings`, `POST /monitoring/prune` (workflow_admin). Turn everything off with `TELEMETRY_ENABLED=false`.

---

## 6. Running several instances

Run as many copies as you like against **one Postgres and one RabbitMQ**: `APP_MODE=all` everywhere, or separate `api` and
`worker` replicas. Every instance consumes from the same `work` queue, and any instance can serve any request.

| Concern | How it is handled |
|---|---|
| Instances start together | Migrations and the demo seed run under a Postgres advisory lock (`db.WithLock`): one instance applies them, the others wait and then find nothing to do |
| Two deliveries of one message | Unique `stage_executions.trigger_msg_id` plus the order row lock (unchanged) |
| A worker crashes mid-stage (OOM, `kill -9`, node lost) | The unacked message goes back to the queue. The instance that receives it sees the execution still `RUNNING`, waits until it must be finished (stage timeout + 2s + `STALL_GRACE`), then **takes it over** (event `stage.recovered`) and runs it again. A stage marked *not retryable* is never run twice: the order fails with "outcome unknown" so an operator can check the target system and skip or cancel. Before this, such an order stayed `RUNNING` forever |
| The dead worker comes back with a late result | Each claim has a `claim_token`; a result whose token no longer matches is discarded |
| Rolling deploy / `docker stop` (SIGTERM) | The process stops taking messages and HTTP requests, lets executing stages finish (`SHUTDOWN_TIMEOUT`, default 30s), then closes. Before this, the stop cancelled in-flight HTTP calls and they were recorded as *business failures*. Set the orchestrator's kill grace above it (compose: `stop_grace_period: 45s`; Kubernetes: `terminationGracePeriodSeconds`) |
| Sign-in brute force | Failure counters live in Postgres (`login_attempts`), so the limits (5 per user + IP, 50 per IP, in 5 minutes) hold across all instances instead of per process |
| Workflow version cache | Revalidated against `workflow_versions.revision` on use, so a live edit on one instance is seen by all |
| Monitoring | Every instance writes its own series (`instance` label) to the shared store; the page shows all of them. Instances on the **same host** with the same `APP_MODE` share the default label (`host:mode`): set `TELEMETRY_INSTANCE` to tell them apart |
| `BROKER=memory` | The queue lives inside one process: **single instance only** (logged as a warning). Use RabbitMQ to scale |

**API docs in production.** `/api/docs` (Swagger UI) and `/api/openapi.yaml` are served unless `API_DOCS_ENABLED=false`,
and are off by default when `APP_ENV=production` (the production `Dockerfile` sets that). When off, both return 404 and the
UI hides its *API docs* link. Set `API_DOCS_ENABLED=true` to keep them in production.

---

## 7. Tests covering this

| What | Where |
|---|---|
| Flag defaults, channel rules, fingerprint canonicalisation, validation warning | `pms-back/internal/engine/features_test.go` |
| Sinks, levels, JSON file output, context loggers | `pms-back/internal/logging/logging_test.go` |
| Shared sign-in throttle (needs `PMS_TEST_DATABASE_URL`, skipped otherwise) | `pms-back/internal/store/login_attempts_test.go` |
| Secret redaction (raw, JSON- and URL-escaped) | `pms-back/internal/engine/redact_test.go` |
| SSRF guard, bulkhead, circuit breaker, URL masking, internal SQL guard | `pms-back/internal/executor/outbound_test.go` |
| Encryption at rest | `pms-back/internal/store/crypto_test.go` |
| Webhook signature, event matching, backoff | `pms-back/internal/webhook/webhook_test.go` |
| Telemetry: aggregation under concurrency, log capture and levels, buffer drops, quantiles, overview building, VictoriaMetrics/VictoriaLogs wire formats | `pms-back/internal/telemetry/telemetry_test.go` |
| End to end: channels accepted and rejected, key replay and key reuse (422), operation replay, locked stage | `./scripts/fixtures.sh run -tag channels`, `-tag idempotency`, `-tag operator-controls` |
