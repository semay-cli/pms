# PMS — Technical Reference

Contents

1. [Goals & design principles](#1-goals--design-principles)
2. [Architecture](#2-architecture)
3. [Data model](#3-data-model)
4. [Workflow model: versions, stages, transitions](#4-workflow-model)
5. [Runtime context & templating](#5-runtime-context--templating)
6. [Stage type reference](#6-stage-type-reference)
7. [Decision rules](#7-decision-rules)
8. [Engine execution semantics](#8-engine-execution-semantics)
9. [Messaging topology & fault tolerance](#9-messaging-topology--fault-tolerance)
10. [Order lifecycle API](#10-order-lifecycle-api)
11. [Security & RBAC](#11-security--rbac)
12. [Configuration reference](#12-configuration-reference)
13. [Frontend architecture](#13-frontend-architecture)
14. [Mock services](#14-mock-services)
15. [Extending the engine](#15-extending-the-engine)
16. [Operations, scaling & limits](#16-operations-scaling--limits)

---

## 1. Goals & design principles

* **Generic.** The engine knows nothing about orders, inventory or credit. All domain knowledge sits in workflow definitions, connections and variables. A stage is a type (REST, SOAP, DB, decision, approval, automatic) plus a JSON config.
* **Configuration over code.** Integrations, request templates, response extraction, routing, approvals and compensation are all set up in the UI and stored as data.
* **Immutable published versions.** Running orders are pinned to the version they started on, so editing creates a new draft.
* **Message-driven and at-least-once.** Each stage execution is one broker message. State changes are committed in Postgres before any follow-up messages are published, and duplicate deliveries are detected and dropped.
* **Observability by default.** Every execution stores its resolved inputs, resolved request (secrets masked), raw response, extracted output, error, attempt and duration. Every state change writes an audit event.

## 2. Architecture

```
            ┌─────────────┐  OIDC (optional)  ┌──────────┐
 Browser ──▶│  pms-ui     │◀────────────────▶│ Keycloak │
            │ React/Vite  │                   └────┬─────┘
            └──────┬──────┘                        │ JWKS
                   │ /api/v1 (JSON)                ▼
 External ──▶┌─────┴───────────────────────────────────────┐
 systems     │ pms-back  (APP_MODE=all | api | worker)      │
             │  api ─▶ engine ─▶ executor ─▶ REST/SOAP/SQL  │──▶ mock-rest / mock-soap / any service
             │           │  ▲                               │
             │           ▼  │ consume                      │
             │        broker (RabbitMQ | memory)            │──▶ pms.events (lifecycle events)
             │           │                                  │
             │         store (pgx) ─────────────────────────┼──▶ PostgreSQL  schema pms
             └──────────────────────────────────────────────┘              schema mock_lookup / mock_rest / mock_soap
```

One binary has three run modes:

| `APP_MODE` | HTTP API | Broker consumers |
|---|---|---|
| `all` (default) | ✓ | ✓ |
| `api` | ✓ | — (publishes only) |
| `worker` | health only | ✓ |

Workers are stateless. To scale out, run more `worker` replicas.

### Package responsibilities (`pms-back/internal`)

| Package | Responsibility |
|---|---|
| `config` | Env/.env loading into a typed `Config` |
| `db` | pgx pool (`search_path=<schema>,public`), embedded SQL migrations |
| `domain` | Pure types: statuses, outcomes, workflow/stage/order/execution/task structs, `EngineMessage`, `Principal` |
| `store` | All SQL: workflows & versions (clone/save/publish), orders, executions, events, approval tasks, connections, variables |
| `mapping` | Path lookup (dot/index/JSONPath), `{{template}}` engine with filters, input/output mappings, extractors |
| `rules` | Condition tree evaluation with traces (decision stages) |
| `xmljson` | SOAP/XML → JSON conversion, SOAP Fault detection |
| `executor` | Stage type implementations, the type registry, and `Runner` (inputs → execute → outputs) |
| `engine` | Orchestration: initiate, message handling, routing, retries, approvals, cancel/compensate, skip/resume, live-test, validation |
| `broker` | `Broker` interface; RabbitMQ (topology, confirms, reconnect, delay queues, DLQ) and in-memory implementations |
| `auth` | JWT validation against Keycloak JWKS, role extraction, dev principal when disabled |
| `api` | Fiber router, handlers, RBAC guards, OpenAPI/Swagger serving |
| `telemetry` | Monitoring page data: in-memory metric aggregation (HTTP, stages, engine messages, lifecycle events, runtime/DB-pool gauges), a zap core that captures log lines, storage in Postgres or VictoriaMetrics/VictoriaLogs, retention pruning, overview queries |
| `seed` | Demo data: mock_lookup schema, variables, connection, the demo workflows (`POST /admin/seed` or `SEED_DEMO`). Demo *orders* come from `cmd/fixtures` via the API |

See [CODEBASE_WORKFLOW.md](CODEBASE_WORKFLOW.md) for diagrams.

## 3. Data model

Schema `pms`. Migrations live in `internal/db/migrations` and are applied at startup when `AUTO_MIGRATE=true`; they're tracked in `schema_migrations`.

| Table | Purpose / key columns |
|---|---|
| `workflows` | `key` (unique, used by the API), name, description, tags |
| `workflow_versions` | `workflow_id, version`, `status` draft/published/archived, `start_stage_key`, `settings` jsonb (sample_payload, compensation_stage_key, required_fields, max_steps, ui) |
| `stages` | `version_id, key`, type, name, `config` jsonb, `retry_policy` jsonb, `timeout_ms`, `position`, `sample_response` |
| `transitions` | from/to stage key, `trigger` (outcome), label, priority |
| `stage_mappings` | `kind` input/output, name, expression, default_value, ordinal |
| `connections` | Named DB connections: driver postgres/mysql, DSN (masked on read; AES-GCM encrypted at rest with `SECRETS_KEY`), `read_only` |
| `variables` | Global `vars.*` key/value, `is_secret` (secret values encrypted at rest with `SECRETS_KEY`) |
| `orders` | reference, external_ref, `channel`, `idempotency_key` + `idempotency_fingerprint` (unique per channel), version pin, status, business_status, current/failed stage, `run_seq`, `step_count`, payload, `context` jsonb, metadata, cancel info, error |
| `stage_executions` | one row per attempt: `trigger_msg_id` (unique, dedupe), `claim_token` (fences the worker that owns a running attempt), run_seq, attempt, status, outcome, input, resolved_request, raw_response, output, error, timing, `is_compensation` |
| `approval_tasks` | order/stage/execution, title, instructions, approver_roles[], display jsonb, require_comment, due_at, timeout_action, `escalate_at`, `escalate_roles[]`, `escalated_at`, status, decided_by/at, comment |
| `order_events` | Append-only audit trail: type, stage_key, message, data, actor |
| `channels` | Order sources: key, name, `enabled`, `allowed_workflows[]` (empty = any). Seeded: `api` (default), `web` |
| `telemetry_metrics` | Monitoring: one row per (metric, labels, instance, minute): count, sum, max, histogram `buckets[]`. Deleted after the retention |
| `telemetry_logs` | Monitoring: captured log lines (ts, level, logger, message, caller, instance, fields jsonb). Deleted after the retention / row cap |
| `telemetry_settings` | One row: retention and capture-level overrides from the UI, last cleanup |
| `idempotency_keys` | `Idempotency-Key` responses of operation endpoints: (scope, key), fingerprint, state, stored status/body, `expires_at` |
| `login_attempts` | Failed in-app sign-ins per `user|ip|name` and per `ip|…`: failures, window start, `locked_until`. Shared by all API instances; stale rows purged hourly |
| `outbox` | Transactional outbox: messages and events written in the engine transaction (`kind`, `routing_key`, payload, `available_at`, lease, attempts). Deleted once published |
| `rate_limits` | Fixed one-minute windows per key for `RATE_LIMIT_INITIATE_PER_MIN` |
| `audit_log` | Mutating API calls: at, actor, roles, method, route, path, target ids, status, request id, IP (no bodies) |
| `webhooks` | Outbound webhook endpoints: name, url, events[], signing secret (encrypted at rest), enabled |
| `webhook_deliveries` | One row per (webhook, event): payload, status pending/delivered/failed, attempts, next attempt, last status/error |

`stages` also has `skippable` and `retryable` (both default `true`). See [docs/OPERATIONS.md](docs/OPERATIONS.md).

Each mock service owns its schema (`mock_rest`, `mock_soap`). The seed creates `mock_lookup` for the Database-stage demo.

## 4. Workflow model

* A **workflow** has many **versions**. At most one draft exists at a time. `POST /workflows/:id/versions {from_version_id}` clones a version into a new draft.
* **Publish** validates the graph (`engine.Validate`) and freezes the version. New orders without an explicit `version` use the newest published version. Publishing does not archive older versions; they stay reachable with an explicit `version` until archived.
* **Archive** (`POST /versions/:id/archive`) retires a version. It starts no new orders, even with an explicit `version` (409 from `store.ResolveVersion`). Orders already running on it finish, retry/skip/cancel keep working, and idempotent replays still return their order.
* **Two ways to change a published version:**
  * **Edit as new version** (`POST /workflows/:id/versions {from_version_id}`) creates a draft. Running orders stay on the old version.
  * **Edit live** (`PUT /versions/:id/live`) changes the published (or archived) version in place:
    * it must pass validation (422 otherwise);
    * stages that unfinished orders are on cannot be removed or change type (409);
    * `expected_revision` guards against concurrent edits (409);
    * the old definition is kept in `workflow_version_revisions` (`GET /versions/:id/revisions[/:rev]`), `revision` goes up by one, every unfinished order gets a `workflow.version_edited` event, and those orders use the new definition from their next stage;
    * `stage_executions.version_revision` records the definition revision each execution ran with.

    To roll back, load an earlier revision and save it live again.
* **Restore** (`POST /versions/:id/restore`) sets an archived version back to published. It becomes the default again only if it has the highest published version number.
* An explicit `version` that is a draft needs `allow_draft: true` (workflow_admin), otherwise 404.
* A **stage** has a unique `key` (used in `steps.<key>`), a `type`, and a type-specific `config`. Every stage also has:
  * `inputs`: named mappings evaluated before execution, available as `input.<name>`.
  * `outputs`: extractors evaluated after execution against the response, stored in `steps.<key>.output.<name>`.
  * `retry_policy`: `max_retries`, `backoff_ms`, `backoff_multiplier`, `max_backoff_ms`, `retry_all_errors`.
  * `timeout_ms`.
* A **transition** goes `from → to` on a **trigger**, which matches the stage's outcome:

| Outcome | Produced by |
|---|---|
| `success` / `failure` | all executors |
| `empty` | database (query returned no rows and `fail_if_empty` is false) |
| `<branch name>` | decision |
| `approved` / `rejected` / `timeout` | approval |
| `*` | wildcard trigger: matches any outcome |

**Routing** (`engine.NextStage`): exact trigger match first, then `*`, then `success` as a fallback for non-negative outcomes such as decision branches or `empty`. If several transitions match, `priority` breaks the tie. With no match, a negative outcome (`failure`, `rejected`, `timeout`) fails the order and anything else completes it.

**Validation** reports `error` issues (these block publishing) and `warning` issues. It checks for a missing or unknown start stage, duplicate keys, unknown types, dangling transitions, unreachable stages, missing required config (URL, SQL, connection, branches…), decision branches with no transition, approval stages with no `approved`/`rejected` route, and a missing compensation stage.

**Export/import**: `GET /versions/:id/export` produces a portable `pms.workflow/v1` JSON document, and `POST /workflows/import` loads one as a draft.

## 5. Runtime context & templating

Each order carries a JSON context, and stages read from it:

```jsonc
{
  "order": { ... initial payload (+ retry overrides) ... },
  "steps": {
    "<stage_key>": {
      "status": "COMPLETED", "outcome": "success", "attempt": 1,
      "input":   { ... resolved inputs ... },
      "request": { ... resolved request (masked) ... },
      "response":{ ... body (XML converted to JSON) ... },
      "meta":    { "status_code": 200, "duration_ms": 12, ... },
      "output":  { ... extracted outputs ... },
      "error":   ""
    }
  },
  "meta":  { "order_id", "reference", "external_ref", "channel", "workflow_key", "version", "created_at", "created_by" },
  "vars":  { ... global variables (injected at runtime, never persisted) ... },
  "input": { ... current stage inputs (stage-local) ... },
  "fn":    { "uuid", "now", "date", "unix", "unix_ms" }
}
```

### Paths

`order.customer.id`, `steps.credit_check.output.score`, `order.items[0].sku`, `order.items[-1]`, `order.items.length`.
Paths with wildcards or filters go through JSONPath (ojg): `steps.inv.response.items[*].sku`, `$.order.items[?(@.quantity > 1)].sku`.

### Templates

`{{ path | filter | filter:arg }}` can appear in any string field: URL, headers, query, body, SOAP envelope, SQL, messages, display fields.

* If the placeholder is the whole value (`"{{order.total_amount}}"`), the native JSON type is kept (number, object, array).
* Inside text, values are stringified and escaped for the context: JSON bodies use JSON escaping, SOAP envelopes use XML escaping, and SQL placeholders become **bound parameters** (`$1`/`?`), never concatenated strings.
* Unresolved paths are collected as `missing_variables`. They show up in the live-test panel and the execution log.

Filters: `default:x`, `json`, `string`, `number`, `int`, `bool`, `upper`, `lower`, `trim`, `urlencode`, `base64`, `base64decode`, `length`, `join:sep`, `first`, `last`, `xml`.

List and comparison filters:
* `where:"status=ACTIVE"`, `where:"status!=DONE"` and `where:active` (truthy) keep matching items.
* `pluck:"a.b"` takes a field from every item.
* `sum`, `min` and `max` aggregate numbers.
* `unique`, `flatten`, `compact`, `keys` and `values` reshape lists and objects.
* `eq:v`, `ne:v`, `gt:n`, `gte:n`, `lt:n`, `lte:n`, `contains:v` and `not` return booleans.

Example: `{{steps.rows.response.rows | where:"status=ACTIVE" | pluck:qty | sum}}`.

### Building lists from lists

Use this to turn database rows, an array in an earlier response, or the order's items into a new array for the next request.

**JSON bodies and mappings** use the `$map` directive, an object that the resolver replaces with the built array, keeping native types. It works anywhere a JSON template or KV mapping value is resolved: REST JSON body, body_mapping value, map stage, input mappings.

```json
"items": {
  "$map":   "steps.get_rows.response.rows",
  "$as":    "row",
  "$where": "{{row.qty | gt:0}}",
  "$to":    { "sku": "{{row.sku}}", "qty": "{{row.qty | int}}", "line": "{{loop.number}}" }
}
```

* **`$map`:** the list, as a path or a template.
* **`$as`:** the item name; the default is `item`.
* **`$where`:** optional; keeps the items for which it is truthy.
* **`$to`:** the shape of each new item: an object, a single template, or omitted to keep the item unchanged.
* **Inputs that aren't lists:** a single object becomes a one-item list (XML→JSON turns a single repeated element into an object), and a missing path becomes `[]`.
* **Nesting:** directives nest, and outer variables stay visible.
* **`loop.*`:** `loop.index`, `loop.number`, `loop.count`, `loop.first` and `loop.last` describe the filtered list.

**Text bodies (raw, SOAP/XML)** use a block: `{{#each steps.get_rows.response.rows as row sep=","}}<Item sku="{{row.sku}}"/>{{/each}}`. Blocks nest and escape like the rest of the template.

**Output is not re-evaluated:** resolved values are never scanned again, so data containing `{{…}}` stays data.

**In the builder,** the **Build list** button under a JSON body, a key-value body or a map stage generates the directive from a dialog: pick the list, choose or rename fields, add a filter. A live preview shows the result against the sample data.

### Mappings & extractors

* **KV mappings**, used for query/headers/form/body_mapping/metadata/display fields: `key → expression`. The expression is either a template or a bare path. Dotted keys (`customer.id`) build nested objects.
* **Output extractors**: `name → expression` with an optional `default_value`. A bare expression is a path or JSONPath **relative to the stage response**: `$.CheckCreditResponse.CreditScore`, `$.first.tier`, `$.items[?(@.in_stock == false)].sku`. An expression containing `{{…}}` is a template over the full context, which can include `response`, `meta`, `request` and `input` (for example `{{meta_response.status_code}}` for the HTTP status, `{{meta.reference}}` for the order reference, or `{{response.total | number}}`; inside extractors `meta` is still the order meta and the call's status/headers/duration are under `meta_response`). The default is used when the path is missing or null. In the stage drawer you can click any field of a sample response to create an extractor for it.

## 6. Stage type reference

All config examples are the `config` jsonb of a stage.

### REST (`rest`)

```jsonc
{
  "method": "POST",
  "url": "{{vars.MOCK_REST_URL}}/api/inventory/check",
  "query":   [{"key": "tenant", "value": "{{vars.TENANT}}"}],
  "headers": [{"key": "X-Correlation-Id", "value": "{{meta.reference}}"}],
  "auth": { "type": "api_key", "key_name": "X-API-Key", "key_value": "{{vars.MOCK_API_KEY}}", "in": "header" },  // none | bearer{token} | basic{username,password} | api_key{key_name,key_value,in: header|query}
  "body_mode": "json",            // none | json (template) | mapping (KV→object) | form | raw
  "body": "{\"items\": {{order.items}}}",
  "content_type": "",
  "success_codes": "2xx",         // e.g. "2xx", "200-299", "200,201,404" (blank = 2xx)
  "response_type": "",            // "" (auto by Content-Type/body) | json | text | xml
  "insecure_skip_verify": false,
  "continue_on_error": false      // non-2xx → outcome failure but no retry/fail; route on it
}
```

Retryable errors: network errors, timeouts, 5xx, 408 and 429. With `retry_policy.retry_all_errors`, every failure is retried. Authorization headers and secret values are masked in stored requests.

### SOAP (`soap`)

```jsonc
{
  "endpoint": "{{vars.MOCK_SOAP_URL}}/soap/credit",
  "soap_action": "CheckCredit",
  "version": "1.1",               // 1.1 (text/xml) | 1.2 (application/soap+xml)
  "headers": [], "auth": {"type": "none"},
  "envelope": "<soapenv:Envelope ...><soapenv:Body><CheckCreditRequest><CustomerId>{{order.customer.id}}</CustomerId>...",
  "keep_envelope": false          // false → response = converted Body content
}
```

The XML response becomes JSON: namespaces are dropped, attributes become `@attr`, mixed text becomes `#text`, repeated elements become arrays, and numbers and booleans are typed (strings with leading zeros stay strings). A SOAP Fault yields outcome `failure` with `faultcode`/`faultstring` in the error.

### Database (`database`)

```jsonc
{
  "connection": "mock_lookup",    // name from Settings → Connections
  "mode": "query",                // query (rows) | exec (rows_affected)
  "sql": "SELECT tier, credit_limit FROM customers WHERE customer_id = {{order.customer.id}}",
  "max_rows": 100,
  "fail_if_empty": false          // false → outcome "empty"
}
```

Response: `{rows: [...], row_count, first: {...}, columns}`. All placeholders become bound parameters. `exec` mode is refused on read-only connections. Connections are pooled per name. Only admins can register connections, which is the trust boundary: give DB stages a dedicated least-privilege user or schema.

### Decision (`decision`)

```jsonc
{
  "branches": [
    { "name": "reject", "label": "Reject", "condition": { "type": "group", "logic": "OR", "conditions": [
        { "type": "rule", "left": "steps.credit_check.output.credit_score", "operator": "lt", "right": "500" },
        { "type": "rule", "left": "steps.check_inventory.output.available", "operator": "is_false" } ] } },
    { "name": "auto_approve", "condition": { ... } }
  ],
  "default_branch": "manual_review"
}
```

Branches are evaluated in order, and the first match becomes the outcome. The full evaluation trace is stored in the execution.

### Approval (`approval`)

```jsonc
{
  "title": "Approve order {{order.order_id}}",
  "instructions": "Credit score {{steps.credit_check.output.credit_score}} …",
  "approver_roles": ["approver"],
  "display_fields": [{"key": "Customer", "value": "{{order.customer.name}}"}, {"key": "Amount", "value": "order.total_amount"}],
  "require_comment": true,
  "timeout_seconds": 86400,
  "timeout_action": "reject"      // reject | approve | timeout | fail
}
```

The order moves to `WAITING_APPROVAL` and an `approval_task` is created. A delayed `approval.timeout` message is scheduled. Only users holding one of `approver_roles` (or `workflow_admin`) can decide. The stage response is `{decision, approved, comment, decided_by, decided_at}`. Map what you need with output extractors (the seed uses `approved_by ← $.decided_by`). The outcome is `approved`/`rejected`/`timeout`.

### Automatic (`automatic`)

| `action` | Behaviour |
|---|---|
| `noop` | Pass-through |
| `map` | `mappings` KV → `output` (reshape or compute data) |
| `set_status` | Sets `business_status` (template) and merges `metadata` KV into order metadata |
| `webhook` | Fire a REST call (`webhook` = REST config) |
| `delay` | Order → `WAITING`; resumes after `delay_seconds` (template) via a delay queue |
| `log` | Writes `message` to the audit trail |
| `fail` | Fails deliberately with `message` |

## 7. Decision rules

A condition node is either a `group` (`logic: AND|OR`, `not`, `conditions`) or a `rule` (`left`, `operator`, `right`, `right_type: value|path`). `left` is a path or template, and so is `right` when `right_type=path`.

Operators: `eq neq gt gte lt lte contains not_contains starts_with ends_with in not_in exists not_exists empty not_empty is_true is_false matches` (regex). Symbol aliases (`==`, `!=`, `>`, …) are accepted. Comparison is numeric when both sides parse as numbers and string-based otherwise. `in` accepts arrays or comma lists.

## 8. Engine execution semantics

### Initiate

1. Resolve the channel: body `channel`, then the `X-Channel` header, then `DEFAULT_CHANNEL` (or 400 with `CHANNEL_REQUIRED=true`).
2. Check idempotency, scoped to the channel. An existing `(channel, idempotency_key)` with the same request fingerprint (workflow, version, payload, external_ref) returns the existing order (`200`, `idempotent_replay: true`). A different request returns `422`.
3. The channel must exist, be enabled and allow the workflow; otherwise `422`.
4. Resolve the workflow by key and version (latest published by default; drafts need `allow_draft` and admin).
5. Validate `required_fields` (paths in the payload).
6. Insert the order (`PENDING`, reference `ORD-YYYYMMDD-XXXXXX`, `run_seq=1`), write the `order.initiated` event, commit, then publish `stage.execute` for the start stage.

### Handling one `stage.execute` message

```
tx1  lock order; drop the message if order.run_seq ≠ msg.run_seq or the order is terminal
     (except compensation); insert stage_execution RUNNING with trigger_msg_id = msg.id
     (unique → duplicate deliveries are no-ops); status → RUNNING; commit
---  build context (order + steps + vars + meta), Runner.Run: inputs → executor → outputs
     (outside any transaction; network I/O happens here)
tx2  lock order; re-check run_seq; persist execution result; update steps.<key>;
     apply effects (business_status, metadata)
     ├─ completed  → NextStage(outcome) → enqueue next / complete / fail
     ├─ failed + retryable error + attempts left + stage.retryable → status stays RUNNING, enqueue the same stage, attempt+1, delayed backoff
     ├─ failed     → route on "failure" (if a transition exists) else order FAILED
     ├─ waiting_approval → create task, order WAITING_APPROVAL, schedule timeout
     └─ waiting (delay)  → order WAITING, schedule stage.resume
     commit; then publish the outbox (messages + lifecycle events)
```

* **Outbox ordering**: messages are published only after their transaction commits. If publishing fails after commit, the order stays in `RUNNING`/`WAITING`, and `POST /orders/:id/resume` re-enqueues the current stage.
* **run_seq fencing**: retry, cancel and skip increment `run_seq`. Stale queued messages, including delayed retries and approval timeouts, are dropped when they arrive.
* **Step limit**: `settings.max_steps` (default 500) protects against routing loops.
* **Compensation**: a cancel with `compensate: true` runs the `compensation_stage_key` chain as `is_compensation` messages while the order stays `CANCELLED`.

### Operator actions

| Action | Effect |
|---|---|
| Retry | `run_seq+1`, optional deep-merge of `payload_overrides` into `order.*`, restart from `stage_key` (default: the failed stage). Earlier step outputs are kept. Use `force` for non-terminal orders. Refused (409) when that stage has `retryable: false`. |
| Cancel | Status `CANCELLED`, reason and actor recorded, pending approvals cancelled, optional compensation |
| Skip | Mark the failed/waiting stage `SKIPPED` with a chosen outcome and manual output, then route on. Refused (409) when the stage has `skippable: false`. |
| Resume | Re-enqueue the current stage of a stalled RUNNING/WAITING order (a Retry with `force`, so the same `retryable` rule applies) |

All of these accept an `Idempotency-Key` header: a repeat with the same key returns the stored response instead of acting twice ([docs/OPERATIONS.md](docs/OPERATIONS.md#2-idempotency)).
| Live test | `POST /stages/test`: `resolve` (no side effects), `execute` (real call), or `mock_response`; returns the resolved request, response, outputs, missing variables, trace and next stage. Can save the response as a sample. |

## 9. Messaging topology & fault tolerance

Exchange and queue names use the `RABBITMQ_PREFIX` (default `pms`).

| Object | Type | Notes |
|---|---|---|
| `pms.engine` | topic exchange | routing key `engine.<message type>` |
| `pms.work` | durable queue | bound `engine.#`, `x-dead-letter-exchange=pms.dlx` |
| `pms.dlx` → `pms.dlq` | fanout + queue | poison or exhausted messages |
| `pms.delay.<ms>` | queues created on demand | `x-message-ttl=<ms>`, dead-letter to `pms.engine` (`engine.delayed`), `x-expires` cleanup |
| `pms.events` | topic exchange | lifecycle events for integrators: `order.initiated`, `order.completed`, `order.failed`, `order.cancelled`, `order.retried`, `order.stalled`, `stage.completed`, `stage.failed`, `stage.recovered`, `approval.requested`, `approval.escalated` (also delivered to [webhooks](docs/PRODUCTION.md#10-webhooks)) |

* **Transactional outbox**: messages and events are inserted into `outbox` inside the engine transaction (`Engine.txOut`), published right after commit and then deleted. Rows a crash or broker outage left behind are republished by a relay on every instance after 10s (at least once). See [docs/PRODUCTION.md](docs/PRODUCTION.md#2-transactional-outbox).
* Publisher confirms are on and the connection reconnects automatically. Consumers use manual ack with `prefetch = WORKER_CONCURRENCY`.
* **Business failures** such as a 4xx response or a SOAP fault are recorded and routed. They never go to the DLQ.
* **Infrastructure failures** inside the handler (for example, the DB is down) are republished with a delay, up to 5 redeliveries, then dead-lettered. The DLQ can be inspected and replayed from Settings → System or through `/admin/dlq`.
* **Stage retries** use the delay queues with exponential backoff (`backoff_ms × multiplier^(n-1)`, capped at `max_backoff_ms`), with ±20% jitter.
* **Sweeper**: one instance applies lost approval timeouts, escalates approvals and flags stalled orders (`order.stalled`). See [docs/PRODUCTION.md](docs/PRODUCTION.md#3-sweeper).
* **Idempotent consumption**: the unique `trigger_msg_id` stops a redelivered message from executing a stage twice.
* **Worker crash recovery**: if a worker dies between claim (tx1) and record (tx2), RabbitMQ redelivers the unacked message to another instance, which finds the execution still `RUNNING`:
  * younger than *timeout + 2s + `STALL_GRACE`*: its worker may still be busy, so the message is re-sent for when it must be done;
  * older, retryable stage: taken over with a new `claim_token` and executed again (event `stage.recovered`). The dead worker's late result, if it ever arrives, fails the token check and is discarded;
  * older, non-retryable stage: not run twice. The execution and order fail with *outcome unknown*, for an operator to check the target and skip or cancel.
* **Graceful shutdown**: on SIGTERM a process stops taking messages, lets executing stages finish (`SHUTDOWN_TIMEOUT`) with a context that is not cancelled, then closes. Anything still unacked is requeued and recovered as above.
* The memory broker (`BROKER=memory`) has the same semantics in-process, with timers for delays and no durability.

## 10. Order lifecycle API

Base path `/api/v1`. The full schema is in [`pms-back/api/openapi.yaml`](pms-back/api/openapi.yaml), and Swagger UI is at `/api/docs`.

| Method & path | Roles | Description |
|---|---|---|
| `POST /orders/initiate` | operator, api_client | `{workflow_key, version?, payload, external_ref?, idempotency_key?, channel?, metadata?}` (or `Idempotency-Key` / `X-Channel` headers) → `202 {order_id, reference, status, channel, tracking_url}`; `422` for a rejected channel or a reused key |
| `GET /orders/:id` | readers | id or reference → `{order, current_stage, failed_stage, history, approvals}`; the stage refs carry `skippable` / `retryable` |
| `POST /orders/:id/retry` | operator, api_client | `{stage_key?, payload_overrides?, force?}` |
| `POST /orders/:id/cancel` | operator, api_client | `{reason, compensate}` |
| `POST /orders/:id/skip` · `/resume` | operator | manual recovery |
| `GET /orders` · `/orders/:id/executions` · `/events` | readers | list (filters `status, workflow, channel, q`), execution log, audit trail |
| `GET /channels` · `POST /channels` · `PUT/DELETE /channels/:key` | readers / workflow_admin | order channels |
| `GET /approvals` · `POST /approvals/:id/decision` | approver | inbox, `{decision: approve|reject, comment}` |
| Workflows/versions/stages/test/connections/variables/admin | workflow_admin | design-time API |

Errors use the shape `{"error": "...", "status": 4xx}`. Every response carries `X-Request-ID` (send your own to correlate with the server logs). Mutating endpoints honour `Idempotency-Key`. Integrators can track progress by polling `GET /orders/:id` or by subscribing to `pms.events`.

## 11. Security & RBAC

* `KEYCLOAK_ENABLED=false`: every request runs as a dev principal holding all roles. `X-Dev-User` and `X-Dev-Roles: approver,operator` simulate other users, which helps when testing RBAC and approvals.
* `KEYCLOAK_ENABLED=true`: the `Authorization: Bearer` JWT is verified against `KEYCLOAK_URL/realms/<realm>/protocol/openid-connect/certs` (cached and refreshed), and the issuer must equal `KEYCLOAK_PUBLIC_URL/realms/<realm>`. `KEYCLOAK_AUDIENCE` is optional. Roles come from `realm_access.roles` and `resource_access.*.roles`. The token's `azp` (client) is kept on the principal. Tokens of the UI client need a `UI_ALLOWED_ROLES` role, so only system administrators can use the console, while operators, approvers and machines use the API through their own clients (`pms-api` for client credentials, `pms-portal` for user tokens).

| Role | Can |
|---|---|
| `workflow_admin` | everything (it satisfies every role check) |
| `operator` | initiate, view, retry, cancel, skip, resume orders |
| `approver` | view orders, decide approval tasks matching their roles |
| `api_client` | external systems: initiate, view, retry, cancel |

Other measures: secret variables are write-only through the API and masked in stored requests. DSNs are masked on read. SQL is always parameterized. Read-only connections reject `exec`. CORS uses an allow-list (`CORS_ORIGINS`). The UI uses OIDC Authorization Code + PKCE (oidc-client-ts). See [docs/KEYCLOAK.md](docs/KEYCLOAK.md).

## 12. Configuration reference

| Variable | Default | Description |
|---|---|---|
| `APP_ENV` | development | label; `production` (or `prod`) also turns the API docs off and `OUTBOUND_BLOCK_PRIVATE` on by default |
| `API_DOCS_ENABLED` | on; off when `APP_ENV=production` | serve the Swagger UI (`/api/docs`) and the spec (`/api/openapi.yaml`). Off = both 404 and the UI hides its *API docs* link (`/config` → `api_docs`) |
| `SHUTDOWN_TIMEOUT` | 30s | graceful drain on SIGTERM: HTTP requests and executing stages get this long to finish before the broker and DB pool close. Keep it below the orchestrator's kill grace |
| `READINESS_DRAIN_DELAY` | 5s | on SIGTERM, report not ready this long before stopping intake |
| `HTTP_READ_TIMEOUT` / `HTTP_WRITE_TIMEOUT` / `HTTP_IDLE_TIMEOUT` | 60s / 60s / 120s | server timeouts |
| `HTTP_BODY_LIMIT_MB` / `INITIATE_BODY_LIMIT_KB` | 20 / 1024 | request body limits (413) |
| `RATE_LIMIT_INITIATE_PER_MIN` | 0 (off) | initiates per minute per caller and channel, shared across instances (429) |
| `MAX_QUEUE_DEPTH` | 0 (off) | refuse initiates with 503 while the work queue is deeper |
| `OUTBOUND_BLOCK_PRIVATE` | on in production | refuse outbound calls to private, loopback and link-local addresses (metadata endpoints always) |
| `OUTBOUND_ALLOW_HOSTS` | *(empty)* | exceptions: host names or CIDRs, comma separated |
| `OUTBOUND_MAX_PER_HOST` | 32 | concurrent outbound calls per host and instance |
| `BREAKER_FAILURES` / `BREAKER_COOLDOWN` | 5 / 30s | consecutive failures that open a host's circuit breaker / how long it stays open |
| `SWEEP_INTERVAL` / `STUCK_AFTER` | 1m / 15m | sweeper period / inactivity after which an active order is flagged stalled |
| `ORDER_RETENTION` | *(empty = keep)* | delete finished orders older than this (`2160h`) |
| `AUDIT_RETENTION` | 8760h | delete audit entries older than this |
| `METRICS_ENABLED` / `METRICS_TOKEN` | true / *(empty)* | Prometheus `/metrics`; bearer token required when set |
| `STALL_GRACE` | 30s | a running execution whose message is redelivered is taken over (or, if not retryable, failed) once older than its timeout + 2s + this |
| `APP_MODE` | all | all / api / worker |
| `HTTP_ADDR` | :8080 | listen address |
| `DATABASE_URL` | local DSN | Postgres DSN (URL or key=value) |
| `DB_SCHEMA` | pms | engine schema |
| `DB_POOL_MAX` | 20 | connections per instance (unless the DSN sets `pool_max_conns`) |
| `DATABASE_DIRECT_URL` | *(DATABASE_URL)* | direct Postgres DSN for migrations and advisory locks when `DATABASE_URL` points at PgBouncer |
| `DATABASE_READ_URL` | *(empty)* | read replica for order lists, search, stats and the audit log |
| `SECRETS_KEY` | *(empty)* | base64 32-byte key: encrypts secret variables, DSNs and webhook secrets at rest (AES-256-GCM) |
| `AUTO_MIGRATE` / `SEED_DEMO` | true / false | startup migration / install demo workflows, variables and mock_lookup on start. Normally off: seed on demand with `POST /api/v1/admin/seed` (`./scripts/fixtures.sh seed`) |
| `MOCK_LOOKUP_DSN` | DATABASE_URL + `search_path=mock_lookup` | DSN stored in the seeded `mock_lookup` connection |
| `MOCK_REST_URL` / `MOCK_SOAP_URL` | localhost:9001 / :9002 | seeded into the `vars.*` of the same name |
| `BROKER` | rabbitmq | rabbitmq / memory |
| `RABBITMQ_URL` / `RABBITMQ_PREFIX` | amqp://guest:guest@localhost:5672/ / pms | broker connection & naming |
| `WORKER_CONCURRENCY` | 8 | parallel consumers per process |
| `CORS_ORIGINS` | localhost:5173,3000 | comma list |
| `KEYCLOAK_ENABLED` | false | auth toggle |
| `KEYCLOAK_URL` / `KEYCLOAK_PUBLIC_URL` | http://localhost:8180 | JWKS base / issuer base |
| `KEYCLOAK_REALM` / `KEYCLOAK_CLIENT_ID` / `KEYCLOAK_CLIENT_SECRET` / `KEYCLOAK_AUDIENCE` | pms / pms-ui / – / – | |
| `UI_LOGIN` | `form` | `form`: the UI's own sign-in page; the backend checks the credentials with Keycloak (`/auth/login`, `/auth/refresh`, `/auth/logout`). `redirect`: Keycloak's login page (OIDC + PKCE). |
| `AUTH_COOKIE_SECURE` | `false` | Marks the session cookie `Secure`. Set `true` behind HTTPS. |
| `UI_DIR` | *(empty)* | Built UI directory (`pms-ui/dist`) to serve from the Go server as a single-page app: hashed `/assets/*` cached for a year, other paths fall back to `index.html`, `/api/*` untouched. The root `Dockerfile` sets it to `/srv/ui`. Empty = API only. |
| `UI_ALLOWED_ROLES` | `workflow_admin` | Roles a token issued to `KEYCLOAK_CLIENT_ID` (the admin UI) needs; others get 403 except on `/me`. Integrating systems use their own client. |
| `DEFAULT_HTTP_TIMEOUT_MS` | 30000 | per-call timeout when the stage has none |
| `ALLOW_INTERNAL_SQL` | false | let database stages on a connection to the engine's own database reference the engine schema, change `search_path` or call `set_config` |
| `LOG_LEVEL` | info | debug/info/warn/error |
| `LOG_OUTPUT` / `LOG_FORMAT` | stdout / console | sinks `stdout,stderr,file`; console or json for the terminal sinks |
| `LOG_FILE` / `LOG_FILE_FORMAT` | logs/pms-server.log / json | file sink, rotated by `LOG_FILE_MAX_SIZE_MB` (100), `_MAX_BACKUPS` (5), `_MAX_AGE_DAYS` (14), `_COMPRESS` |
| `LOG_HTTP_REQUESTS` | writes | API requests logged at info: all / writes / errors / none |
| `DEFAULT_CHANNEL` / `CHANNEL_REQUIRED` | api / false | channel for initiate requests without one / reject those instead |
| `IDEMPOTENCY_TTL_HOURS` | 24 | how long operation responses are replayable for an `Idempotency-Key` |
| `TELEMETRY_ENABLED` | true | collect metrics and log lines for the Monitoring page |
| `TELEMETRY_RETENTION` | 48h | delete telemetry older than this (`48h`, `7d`…); the Monitoring page can override it (`telemetry_settings`) |
| `TELEMETRY_STORE` | *(auto)* | `postgres` or `victoria`; empty = `victoria` when `VICTORIA_METRICS_URL` is set, else `postgres` |
| `VICTORIA_METRICS_URL` / `VICTORIA_LOGS_URL` | *(empty)* | VictoriaMetrics / VictoriaLogs base URLs. Without a logs URL, captured logs stay in Postgres. Retention is then the stores' `-retentionPeriod` |
| `TELEMETRY_LOG_LEVEL` | info | lowest log level copied to the Monitoring page (stdout/file logging is unaffected) |
| `TELEMETRY_LOG_MAX_ROWS` | 500000 | Postgres: keep at most this many captured log lines (0 = no cap) |
| `TELEMETRY_FLUSH_INTERVAL` / `TELEMETRY_INSTANCE` | 15s / host:mode | how often aggregates are written; the label of this process |

The UI reads auth settings at runtime from `GET /api/v1/config`, so the same build works with auth on or off. `VITE_PROXY_TARGET` changes the dev proxy target.

## 13. Frontend architecture

| Area | Files | Notes |
|---|---|---|
| Bootstrapping | `main.tsx`, `lib/auth.tsx` | React Query client, router, `AuthProvider` (reads `/config`, runs OIDC when enabled, provides `hasRole`) |
| API layer | `lib/api.ts`, `lib/types.ts` | Typed fetch wrapper with a bearer token provider; types mirror `domain` |
| Builder | `pages/WorkflowBuilder.tsx`, `builder/*` | React Flow canvas (controlled; xyflow v13 changesets), palette, `StageDrawer` (General / Config / Inputs / Outputs / Reliability / Test tabs), per-type forms, edge dialog (trigger picker from `outcomesFor`), settings dialog |
| Data picking | `components/VariablePicker.tsx`, `lib/variables.ts` | Builds the variable tree from upstream stages (graph traversal), their output extractors and sample responses; `TemplateField`, `KVEditor`, `MappingList` |
| Rules | `components/RuleBuilder.tsx` | Nested AND/OR groups, operator list, value/path right side |
| Runtime | `pages/Orders.tsx`, `pages/OrderDetail.tsx` | Live polling, a tracker graph colouring traversed edges and stage statuses, execution inspector (resolved request / raw response / output side by side), retry/cancel/skip dialogs |
| Approvals | `pages/Approvals.tsx` | Inbox filtered by role, display fields, comment, decision, history |
| Settings | `pages/Settings.tsx` | Connections (test), variables (secret), broker stats, DLQ peek/replay |

## 14. Mock services

`mock-services` is a separate Go module. Each service creates and seeds its own schema in the database given by `MOCK_DB_DSN`.

**mock-rest** (`:9001`, schema `mock_rest`): `GET /api/inventory[/{sku}]`, `POST /api/inventory/check` (reserve; `available`, `reservation_id`), `POST /api/inventory/release`, `POST /api/fulfillment` (honours `Idempotency-Key`), `GET /api/fulfillment/{id}`, `POST|GET /api/notifications`, `/api/echo`, `/api/status/{code}`, `POST /api/admin/restock` (test helper: stock back to baseline, open reservations expired). `X-API-Key` is validated when sent, or always if `MOCK_REQUIRE_KEY=true`.

**mock-soap** (`:9002`, schema `mock_soap`): `POST /soap/credit` (`CheckCredit` → score/rating/limit; `CUST-666` → SOAP Fault), `POST /soap/erp` (`GetCustomerAccount`), WSDL at `?wsdl`.

**Chaos controls** (both services): query `?delay_ms=`, `?fail_rate=`, `?force_status=` or headers `X-Mock-Delay-Ms`, `X-Mock-Fail-Rate`, `X-Mock-Force-Status`. Global settings: `MOCK_LATENCY_MS`, `MOCK_ERROR_RATE`.

**mock_lookup** schema (seeded by the backend): `customers` (CUST-001…008 with tiers & credit limits; CUST-008 inactive) and `price_overrides`.

## 15. Extending the engine

Adding a stage type, for example Kafka publish or gRPC:

1. Implement `executor.Executor` (`Type()`, `Execute(ctx, *Request) *Result`). Implement `Describer` too if you want palette metadata. Use `mapping.NewResolver(req.Ctx)` for templates, honour `req.DryRun` and `req.MockResponse`, and set `Retryable` correctly.
2. Register it in `executor.NewDefaultRegistry`.
3. Add config validation in `engine/validate.go` (`validateConfig`).
4. UI: add a default config in `builder/defaults.ts`, a form in `builder/forms.tsx` (`ConfigForm` switch), meta and icon in `components/common.tsx`, and outcomes in `outcomesFor`.

Nothing else changes. Routing, retries, persistence, live test and the execution inspector are generic.

New template filters go in `mapping/template.go`. New rule operators go in `rules/rules.go` and the `OPERATORS` list in `RuleBuilder.tsx`.

## 16. Operations, scaling & limits

* **Scaling**: run N `worker` replicas plus M `api` replicas against the same Postgres and RabbitMQ. Order-level row locks (`SELECT … FOR UPDATE`) serialise concurrent messages for the same order. What makes several instances safe (migration lock, shared sign-in throttle, crash takeover, drain) is listed in [docs/OPERATIONS.md](docs/OPERATIONS.md#6-running-several-instances).
* **Production hardening** (outbox, sweeper, probes, backpressure, outbound guard, encryption, metrics, audit, webhooks, bulk, retention): [docs/PRODUCTION.md](docs/PRODUCTION.md).
* **Health**: `GET /api/v1/health/live` and `/health/ready` (probes), `GET /api/v1/health` (DB ping), `GET /metrics` (Prometheus); RabbitMQ management UI; `/admin/broker` for queue depths; the **Monitoring** page (`/api/v1/monitoring/*`, see [docs/OPERATIONS.md](docs/OPERATIONS.md#5-monitoring)).
* **Telemetry storage** is bounded: everything older than the retention (default 48h) is deleted every 10 minutes, captured logs are also capped by row count. Engine data (`orders`, `stage_executions`, `order_events`) is *not* pruned by it; `ORDER_RETENTION` does that.
* **Data growth**: `stage_executions.raw_response` can be large. Archive or partition it by `created_at` in production.
* **Known limits**: no parallel branches (fan-out/join) yet (design: [docs/design/PARALLEL_BRANCHES.md](docs/design/PARALLEL_BRANCHES.md)); a stage executes one call; global variables are not versioned; the memory broker isn't durable.
