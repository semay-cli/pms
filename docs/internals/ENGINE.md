# The engine (`pms-back/internal/engine`)

The engine is the orchestrator. It owns the **order state machine**: it creates orders, runs one stage per broker
message, records what happened, picks the next stage, and handles the human and operator actions (approve, retry,
cancel, skip, resume). It never talks to external services itself; that is the [executors'](EXECUTORS.md) job. It never
moves messages itself either; that is the [broker's](BROKER.md) job.

| File | Lines | What's in it |
|---|---|---|
| `engine.go` | ~750 | `Engine`, outbox, `Initiate`, `HandleMessage`, `executeStage` (tx1 → execute → tx2), `applyResult`, `NextStage`, `route`, waiting stages, delay resume |
| `operations.go` | ~465 | `Decide`, `approvalTimeout`, `Retry`, `Cancel`, `Skip`, `Resume`, `TestStage` |
| `validate.go` | ~160 | `Validate` (publish-time checks), `validateConfig` per stage type |
| `routing_test.go` | | `NextStage` tests |

Related docs: [BROKER.md](BROKER.md) · [EXECUTORS.md](EXECUTORS.md) · [WORKFLOW_DATA_GUIDE.md](../WORKFLOW_DATA_GUIDE.md) (the data you see) · [AGENTS.md](../../AGENTS.md) §4 (invariants)

---

## 1. Where the engine sits

```mermaid
flowchart LR
  subgraph api["api (HTTP handlers)"]
    H1[initiateOrder] & H2[decideApproval] & H3[retry/cancel/skip/resume] & H4[testStage]
  end
  subgraph engine
    E[Engine]
    OB[(outbox)]
    VC[(version cache<br/>sync.Map)]
  end
  subgraph executor
    R[Runner] --> REG[Registry: rest soap database decision approval automatic]
  end
  ST[(store → Postgres<br/>orders, stage_executions,<br/>approval_tasks, order_events)]
  BR[[broker: RabbitMQ or memory]]

  H1 & H2 & H3 & H4 --> E
  E <--> ST
  E --> OB -->|flush after commit| BR
  BR -->|HandleMessage| E
  E -->|Run stage outside tx| R
  E --- VC
```

`cmd/server/main.go` builds it: `engine.New(store, broker, runner)`. With `APP_MODE=all|worker` it starts
`broker.Consume(ctx, eng.HandleMessage, WORKER_CONCURRENCY)` (default 8 workers). With `APP_MODE=all|api` the HTTP API
calls the engine directly. You can run API and workers as separate processes against the same DB and RabbitMQ.

```go
type Engine struct {
    Store  *store.Store
    Broker broker.Broker
    Runner *executor.Runner
    versions sync.Map // published version id -> *domain.WorkflowVersion
}
```

---

## 2. The three rules everything else follows

| Rule | Code | Why |
|---|---|---|
| **State before messages (outbox).** Inside a transaction, the engine only *collects* messages in an `outbox`. `flush` publishes them after the commit | `outbox.send/event`, `Engine.flush` (engine.go:55–92) | A message never references state that was rolled back. If publishing fails after commit, the order is left stalled (logged plus a `broker.publish_failed` event) and *Resume/Retry* recovers it |
| **No I/O inside a transaction.** A stage runs **between** two short transactions | `executeStage` (engine.go:281) | External calls can take seconds. Holding a row lock that long would block cancels and approvals |
| **Fencing by `run_seq`.** Every message carries the `run_seq` it was produced for. Retry, cancel and skip bump `orders.run_seq` | `messageCurrent` (engine.go:384) | Old in-flight messages (a scheduled retry, a delay wake-up, an approval timeout) silently become no-ops |

Two more guarantees:
* **Idempotent consumption.** tx1 inserts `stage_executions.trigger_msg_id = msg.ID`, which is unique, so a redelivered copy of the same message conflicts and is dropped.
* **Versions.** An order always runs the version it started on. Published versions are cached by id (`Engine.Version`). Each lookup compares the cached `revision` with the database (one cheap query), so a **live edit** (`PUT /versions/:id/live`) reaches running orders at their next stage, on every server instance. Each execution stores the `version_revision` it ran with.

---

## 3. Lifecycle of an order

### 3.1 Order status state machine

```mermaid
stateDiagram-v2
  [*] --> PENDING: Initiate
  PENDING --> RUNNING: first stage claimed (tx1)
  RUNNING --> RUNNING: stage completed → next stage
  RUNNING --> WAITING_APPROVAL: approval stage
  RUNNING --> WAITING: automatic delay stage
  WAITING_APPROVAL --> RUNNING: Decide / timeout (approve, reject, timeout)
  WAITING --> RUNNING: stage.resume message
  RUNNING --> COMPLETED: no transition, success-like outcome
  RUNNING --> FAILED: no transition, negative outcome / max steps / unknown stage
  WAITING_APPROVAL --> FAILED: timeout_action=fail
  RUNNING --> CANCELLED: Cancel
  WAITING --> CANCELLED: Cancel
  WAITING_APPROVAL --> CANCELLED: Cancel
  PENDING --> CANCELLED: Cancel
  FAILED --> RUNNING: Retry (run_seq++)
  CANCELLED --> RUNNING: Retry (run_seq++)
  COMPLETED --> RUNNING: Retry with explicit stage_key
  CANCELLED --> CANCELLED: compensation chain runs (status stays CANCELLED)
```

Terminal statuses are `COMPLETED`, `FAILED` and `CANCELLED` (`domain.IsTerminal`).
`business_status` is separate, free text set by `set_status` stages, such as `FULFILLED`.

### 3.2 Stage execution status (per row in `stage_executions`)

```
RUNNING ──► COMPLETED
   │    ├──► FAILED ──(retryable & attempts left)──► new row, attempt+1, after backoff
   │    ├──► WAITING_APPROVAL ──decision──► COMPLETED (actor = approver)
   │    └──► WAITING ──resume──► COMPLETED
   └──► CANCELLED   (order cancelled/retried while it was open, or result discarded)
SKIPPED  (manual Skip)
```

`steps.<key>.status` in the context shows `RETRYING` while a retry is scheduled.

---

## 4. `Initiate`: creating an order (engine.go:144)

```mermaid
sequenceDiagram
  autonumber
  participant API as api.initiateOrder
  participant E as Engine.Initiate
  participant S as store
  participant B as broker
  API->>E: InitiateRequest{workflow_key, payload, idempotency_key, channel, external_ref, metadata}
  E->>E: channel = body / X-Channel / DEFAULT_CHANNEL (400 if CHANNEL_REQUIRED); fingerprint = sha256(workflow, version, payload, external_ref)
  E->>S: GetOrderByIdempotencyKey(channel, key) (fast path)
  alt key exists
    S-->>E: existing order
    E-->>API: same fingerprint → (order, replay=true) → HTTP 200 · different → ErrUnprocessable → 422
  end
  E->>S: GetChannel(channel): must exist, be enabled and allow the workflow (else 422)
  E->>S: ResolveVersion(key, version, allow_draft)
  E->>E: check start stage, payload JSON, settings.required_fields (mapping.Lookup)
  rect rgb(235,245,255)
  note over E,S: one transaction
  E->>S: InsertOrder (status PENDING, current = start stage, reference ORD-YYYYMMDD-XXXXXX)
  E->>S: SaveOrder (context = {order: payload, steps: {}, meta: metaOf(order)})
  E->>S: AddEvent order.initiated
  E->>E: outbox += stage.execute(start, run_seq, attempt 1) + event order.initiated
  end
  alt unique violation on (channel, idempotency_key) (a concurrent duplicate)
    E->>S: GetOrderByIdempotencyKey → idempotentReplay (fingerprint check)
  end
  E->>B: flush → Publish(stage.execute)
  E-->>API: (order, replay=false) → HTTP 202
```

The idempotency check runs twice: a cheap lookup first, then the DB unique constraint (`ErrConflict`) to close the race
between two simultaneous requests with the same key.

---

## 5. `HandleMessage` and `executeStage`: the heart (engine.go:251, 281)

`HandleMessage` dispatches on `msg.Type`:

| Type | Handler | Produced by |
|---|---|---|
| `stage.execute` | `executeStage` | Initiate, route, retry scheduling, Retry, Cancel (compensation) |
| `stage.resume` | `resumeDelayed` | `applyResult` for `StatusWaiting` (delay stages) |
| `approval.timeout` | `approvalTimeout` | `applyResult` for `StatusWaitingApproval` when `timeout_seconds > 0` |
| anything else | returns `broker.ErrPoison`, which sends it straight to the DLQ | |

### 5.1 The tx1 / execute / tx2 pattern

```mermaid
sequenceDiagram
  autonumber
  participant B as broker
  participant E as executeStage
  participant S as store (Postgres)
  participant R as executor.Runner
  participant X as external service
  B->>E: stage.execute {order_id, stage_key, run_seq, attempt, id}
  E->>S: GetOrder (no lock)
  E->>E: messageCurrent? (run_seq equal, order not terminal) else drop → ack
  E->>E: Version(version_id) (cached), StageByKey
  rect rgb(235,245,255)
  note over E,S: tx1 — claim
  E->>S: GetOrder FOR UPDATE, re-check messageCurrent
  E->>E: step_count >= max_steps? → FAIL order "possible loop"
  E->>S: InsertExecution(status RUNNING, trigger_msg_id = msg.id)
  note right of S: unique violation ⇒ duplicate delivery ⇒ return nil (ack)
  E->>S: order.status=RUNNING, current_stage, step_count++, steps.key.status=RUNNING, event stage.started
  end
  E->>E: runtimeContext = stored context + vars (live) + meta
  E->>R: Run(stage, ctx)  — NO transaction open
  R->>X: HTTP / SOAP / SQL
  X-->>R: response
  R-->>E: Result{status, outcome, request, response, meta, output, error, retryable, effects, approval, wait}
  rect rgb(235,255,235)
  note over E,S: tx2 — record and route
  E->>S: GetOrder FOR UPDATE
  alt run_seq changed or order cancelled meanwhile
    E->>S: FinishExecution(CANCELLED, "result discarded")
  else
    E->>E: applyResult(...)
  end
  end
  E->>B: flush outbox (next stage / retry / timeout / resume, + events)
```

Why the order is read twice: the unlocked read cheaply drops stale messages without taking a lock. The `FOR UPDATE` read
inside tx1 is the authoritative check.

### 5.2 `applyResult`: what each executor status leads to (engine.go:474)

```mermaid
flowchart TD
  A[Result from Runner] --> EF{Effects?}
  EF -->|business_status / metadata| EF2[apply to order]
  EF --> S{res.Status}
  EF2 --> S
  S -->|waiting_approval| WA[exec WAITING_APPROVAL<br/>InsertTask approval_tasks<br/>order WAITING_APPROVAL<br/>steps.key.task_id]
  WA --> TO{timeout_seconds > 0?}
  TO -->|yes| TOM[outbox: approval.timeout<br/>delayed by timeout]
  S -->|waiting| W[exec WAITING<br/>order WAITING<br/>steps.key.resume_at]
  W --> WM[outbox: stage.resume<br/>delayed by res.Wait]
  S -->|failed| F[exec FAILED<br/>steps.key = full result]
  F --> RT{"(retryable OR retry_all_errors)<br/>AND attempt <= max_retries"}
  RT -->|yes| RTM["outbox: stage.execute attempt+1<br/>delay = policy.Delay(attempt)<br/>steps.key.status = RETRYING"]
  RT -->|no| ROUTE
  S -->|completed| C[exec COMPLETED<br/>steps.key = full result] --> ROUTE[route by outcome]
```

Retry backoff (`domain.RetryPolicy.Delay`): `backoff_ms × multiplier^(attempt-1)`, capped by `max_backoff_ms`. The defaults
are 1000 ms and ×1. `max_retries` counts *extra* attempts, so `max_retries: 3` means up to 4 executions.

What `steps.<key>` contains after a run (`stepFields`): `status, outcome, attempt, request, response, meta, output,
error, input, started_at, finished_at`. The execution row stores the same data: `resolved_request`, and `raw_response` =
`{body, meta, trace, missing_variables}`.

### 5.3 Routing: `NextStage` and `route` (engine.go:569, 600)

```mermaid
flowchart TD
  O[outcome of stage X] --> T1{transition X with trigger == outcome?}
  T1 -->|yes| GO[next stage]
  T1 -->|no| T2{"transition X with trigger '*'?"}
  T2 -->|yes| GO
  T2 -->|no| NEG{"outcome negative?<br/>(failure, rejected, timeout)"}
  NEG -->|no| T3{"transition with trigger 'success' or ''?"}
  T3 -->|yes| GO
  T3 -->|no| DONE
  NEG -->|yes| DONE
  DONE{nothing matched} -->|compensation run| CF[event compensation.finished]
  DONE -->|negative outcome| FAIL["order FAILED<br/>failed_stage_key = X<br/>error = stage error or 'no matching transition'"]
  DONE -->|otherwise| COMP[order COMPLETED]
  GO --> MSG["order RUNNING, current = next<br/>outbox: stage.execute(next, run_seq, attempt 1)"]
```

Consequences worth knowing:
* `*` catches **everything, failures included**, so use it for best-effort stages (a notification).
* A decision's branch names are outcomes. A branch with no edge **completes** the order (`Validate` warns about it).
* A `failure` with no failure edge fails the order. That is the default "stop on error" behaviour.

---

## 6. Waiting stages

### 6.1 Approvals: `Decide` and `approvalTimeout` (operations.go:26, 84)

```mermaid
sequenceDiagram
  autonumber
  participant U as Approver (API)
  participant E as Engine.Decide
  participant S as store
  participant B as broker
  U->>E: decision approve|reject, comment
  E->>S: GetTask (no lock): role check (approver_roles), require_comment
  rect rgb(235,245,255)
  note over E,S: one tx — lock ORDER first, then TASK
  E->>S: GetOrder FOR UPDATE
  E->>S: GetTask FOR UPDATE: still pending? same run_seq? order WAITING_APPROVAL on this stage?
  E->>S: DecideTask(status, comment, decided_by)
  E->>E: completeWaiting(outcome approved|rejected, response {decision, approved, comment, decided_by, decided_at})
  note right of E: runs the stage's output extractors on that response,<br/>finishes the execution (actor = approver),<br/>then route(...)
  end
  E->>B: flush (next stage)
```

The timeout path is a delayed `approval.timeout` message carrying `task_id`. When it fires, it re-checks that the task is still
pending and the `run_seq` matches, then applies the stage's `timeout_action`:

| `timeout_action` | Task status | Outcome / effect |
|---|---|---|
| `reject` (default) | rejected | outcome `rejected` |
| `approve` | approved | outcome `approved` |
| `timeout` | expired | outcome `timeout` (route it with a `timeout` edge) |
| `fail` | expired | order `FAILED` ("approval timed out") |

An approval decided before the timeout leaves the timeout message to arrive later and do nothing, because the task is no longer pending.

### 6.2 Delays: `resumeDelayed` (engine.go:714)

An `automatic: delay` stage returns `StatusWaiting` with `Wait`. `applyResult` sets the order to `WAITING` and schedules
`stage.resume` (carrying `execution_id`) after `Wait`. On resume, the engine checks the fence: same `run_seq`, same current stage,
order still `WAITING`, execution still `WAITING`. It then calls `completeWaiting(outcome success)`.

`completeWaiting` (engine.go:659) is shared by approvals, timeouts and delays. It turns a parked execution into a completed one and routes.

---

## 7. Operator actions (operations.go)

All of them run in one transaction that locks the order row first.

| Op | Allowed from | What it does | Bumps `run_seq` |
|---|---|---|---|
| `Retry` | FAILED, CANCELLED; COMPLETED only with `stage_key`; others need `force`. **409 if the restart stage is `retryable: false`** | Deep-merges `payload_overrides` into `payload` and `context.order`; cancels pending tasks and open executions; resets error, `completed_at` and `step_count`; status RUNNING; queues `stage.execute(stage)` with attempt 1. The stage defaults to failed → current → start | yes |
| `Cancel` | any non-terminal | Cancels tasks and open executions; status CANCELLED with reason and by. With `compensate` and `settings.compensation_stage_key` set, it queues `stage.execute(comp, compensation=true)` | yes |
| `Skip` | anything but COMPLETED/CANCELLED. **409 if the stage is `skippable: false`** | Emits `stage.skipped`. Cancels tasks and open executions as SKIPPED; inserts a SKIPPED execution with your `output`; `steps.key = {status SKIPPED, outcome, output, skipped_by}`; routes on your `outcome` (default success) | yes |
| `Resume` | not WAITING_APPROVAL | `Retry(stage_key = current, force = true)`, so the `retryable` rule applies | yes (through Retry) |

Automatic retries in `applyResult` also check `stage.CanRetry()`. A non-retryable stage routes its failure immediately and records
`stage.retry_disabled` when the policy would otherwise have retried. Every operation endpoint also accepts an `Idempotency-Key`
(API middleware, [OPERATIONS.md §2](../OPERATIONS.md#2-idempotency)), so a client retrying a `retry` call doesn't start two runs.

**Logging**: `HandleMessage` attaches a logger with `msg_id`, `order_id`, `stage`, `run_seq` and `attempt` to the context. `executeStage` adds
`reference`, `workflow_key`, `channel` and `stage_type`, and logs `stage started`, `stage executed` and `stage execution failed`. `flush` logs every committed
lifecycle event (`logLifecycle`), so a log line never describes a rolled-back change.

**Compensation runs** are flagged `compensation=true`. `messageCurrent` accepts them only while the order is CANCELLED,
`max_steps` doesn't apply, the order status stays CANCELLED, and the chain ends with a `compensation.finished` event.

```mermaid
sequenceDiagram
  participant Op as Operator
  participant E as Engine.Cancel
  participant B as broker
  participant W as worker (executeStage)
  Op->>E: cancel {reason, compensate:true}
  E->>E: tx: tasks/executions cancelled, run_seq 1→2, status CANCELLED
  E->>B: stage.execute(release_inventory, run_seq 2, compensation)
  Note over B,W: any old message with run_seq 1 (retry, timeout, resume) is now dropped
  B->>W: compensation stage runs (may follow transitions)
  W->>W: no transition → event compensation.finished (status stays CANCELLED)
```

---

## 8. `TestStage`: the builder's live test (operations.go:424)

The API's `POST /stages/test` calls `TestStage`, which uses the same `Runner` without any order:

* The context is what you pass. If `order` is missing and `version_id` is set, the version's sample payload is used. `meta` gets a fake `ORD-TEST`, and `vars` are loaded live.
* `mode != "execute"` means dry run (`DryRun=true`), unless you pass a `mock_response`, which replaces the call.
* With a version, it also reports `next_stage` through `NextStage`. With `save_sample`, it stores the response as the stage's sample (this feeds the UI variable picker).

---

## 9. `Validate`: what publish checks (validate.go)

**Errors** (block publishing):
* no stages;
* a bad or duplicate stage key (`^[a-zA-Z][a-zA-Z0-9_]*$`);
* an unknown stage type;
* config errors (REST needs a URL; SOAP needs an endpoint and envelope; Database needs a connection and SQL; …);
* a missing or unknown start stage;
* an unknown compensation stage;
* transitions from or to unknown stages.

**Warnings:**
* a decision branch (or the default) without an outgoing edge, so the order will complete there;
* stages not reachable from the start or compensation stage.

Cycles are **allowed**. `settings.max_steps` (default 500) is the runtime guard: claiming a stage when
`step_count >= max_steps` fails the order with `max steps (N) exceeded: possible loop`.

---

## 10. Lock order and concurrency

* **Lock the order row first, then the task or execution.** `Decide`, `approvalTimeout`, `Cancel`, `Retry` and `Skip` all follow this. Reversing it can deadlock against `Cancel`.
* Many workers can process messages for *different* orders in parallel. For the *same* order, the `FOR UPDATE` lock serializes tx1 and tx2. Normally only one message per order is live anyway; the exceptions are timeouts and stale messages, which fencing drops.
* A cancel that arrives while an executor is mid-call can't stop the call, but tx2 sees the new `run_seq` and discards the result (`exec CANCELLED, "order changed while executing; result discarded"`).

---

## 11. Failure modes and how they recover

| What breaks | What happens | Recovery |
|---|---|---|
| External service fails | `Result{failed}`: retried per policy, then routed on `failure` or the order fails | business-level; **Retry** in the UI |
| Postgres blip **before** tx1 commits | `executeStage` returns an error, and the broker redelivers the same message (up to 5 times, then DLQ) | automatic, or replay from DLQ |
| Broker publish fails after commit | logged + `broker.publish_failed` event; the order sits in RUNNING/WAITING | **Resume** (or Retry with force) |
| Worker crashes mid-execution (after tx1) | the message was not acked, so RabbitMQ redelivers it → tx1 hits the unique `trigger_msg_id` → treated as a duplicate → dropped. The execution stays RUNNING | **Resume** (see the known gap below) |
| tx2 fails after the call succeeded | same as above: the redelivered message is a duplicate, so the result is lost and the order stays RUNNING | **Resume**. The call ran once, so make external calls idempotent (`Idempotency-Key`) |
| A loop in the graph | `max steps exceeded` → FAILED | fix the graph, then Retry |

> **Known gap (from reading the code; not reproduced).** The claim in tx1 makes execution *at most once* per message. If the
> process dies, or tx2 fails, after tx1 committed, the redelivered message is dropped as a duplicate, and nothing re-runs or
> times out the stuck RUNNING execution. Today the remedy is manual (**Resume**). A natural improvement is a sweeper that
> re-queues executions RUNNING for longer than `timeout_ms` plus a margin, or a tx1 that lets the same `trigger_msg_id` take
> over a RUNNING execution whose worker is gone.

---

## 12. Reading order for the code

1. `engine.go` §`Initiate` → `HandleMessage` → `executeStage` → `applyResult` → `route`. That is the whole happy path.
2. `NextStage` and `routing_test.go`, the routing rules.
3. `operations.go`: `Decide` → `completeWaiting` (back in engine.go), then `Retry` and `Cancel` (the `run_seq` bumps).
4. `validate.go`.
5. Then follow `Runner.Run` into [EXECUTORS.md](EXECUTORS.md) and `Broker.Publish/Consume` into [BROKER.md](BROKER.md).

To watch it live: set `LOG_LEVEL=debug` to see dropped stale messages, then run
`./scripts/fixtures.sh run -v fo-recovered-by-retry fo-cancelled-compensated`. Follow `pms.order_events` with the SQL in
[FIXTURES.md](../FIXTURES.md).
