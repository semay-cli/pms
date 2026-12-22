# The broker (`pms-back/internal/broker`)

The broker moves **engine messages** between the API and the workers, delays them (retries with backoff, delay stages,
approval timeouts), redelivers them on infrastructure errors, and dead-letters the ones that keep failing. It also emits
**lifecycle events** for other systems to listen to. It knows nothing about workflows: it just carries small JSON
envelopes and calls one handler, `engine.HandleMessage`.

| File | What's in it |
|---|---|
| `broker.go` | The `Broker` interface, `Handler`, `ErrPoison`, `MaxRedeliveries = 5`, `DeadLetter`, `delayBucket` |
| `rabbit.go` | RabbitMQ implementation: topology, publisher confirms, TTL delay queues, consumer pool, DLQ peek and replay, reconnect |
| `memory.go` | In-process implementation with the same semantics (`BROKER=memory`), for tests and single-process demos |

Related: [ENGINE.md](ENGINE.md) (who publishes what and why) · [EXECUTORS.md](EXECUTORS.md)

---

## 1. The contract

```go
type Handler func(ctx context.Context, msg *domain.EngineMessage) error
// nil → ack · error wrapping ErrPoison → DLQ now · other error → redeliver (delay 2s·n), DLQ after 5

type Broker interface {
    Publish(ctx, msg *domain.EngineMessage, delay time.Duration) error   // engine messages, optionally delayed
    PublishEvent(ctx, routingKey string, payload any) error              // lifecycle events for integrators
    Consume(ctx, handler Handler, concurrency int) error                 // blocks; runs `concurrency` handlers in parallel
    Stats(ctx) (map[string]any, error)                                   // Settings → System
    ReplayDLQ(ctx, max int) (int, error)                                 // POST /admin/dlq/replay
    PeekDLQ(ctx, max int) ([]DeadLetter, error)                          // GET  /admin/dlq
    Close() error
}
```

The engine depends only on this interface. The choice is made in `cmd/server/main.go`: `BROKER=rabbitmq` (the default,
`RABBITMQ_URL`, `RABBITMQ_PREFIX=pms`) or `BROKER=memory`.

### The message

```go
type EngineMessage struct {
    ID           string  // uuid; becomes stage_executions.trigger_msg_id → dedupe
    Type         string  // stage.execute | stage.resume | approval.timeout
    OrderID      string
    StageKey     string
    RunSeq       int     // fencing token (stale if ≠ orders.run_seq)
    Attempt      int     // business retry attempt (stage retry_policy)
    Compensation bool
    TaskID       string  // approval.timeout
    ExecutionID  string  // stage.resume
    Redeliveries int     // INFRASTRUCTURE redelivery counter (not stage retries)
    CreatedAt    time.Time
    // + Outcome, Data (reserved)
}
```

On the wire it is one small JSON object, for example:
`{"id":"…","type":"stage.execute","order_id":"…","stage_key":"credit_check","run_seq":1,"attempt":2,"created_at":"…"}`.
**State is never in the message.** Everything else is read from Postgres, so messages stay tiny and safe to duplicate.

### Two kinds of "retry"; don't mix them up

| | Stage retry (`Attempt`) | Redelivery (`Redeliveries`) |
|---|---|---|
| Trigger | The executor returned `Result{failed, retryable}`, i.e. the *service* failed | `HandleMessage` returned a Go `error`, i.e. *our infrastructure* failed (DB down, …) |
| Decided by | the engine (`applyResult`, using the stage's `retry_policy`) | the broker (`dispatch` / `handle`) |
| Mechanism | a **new** message (new `ID`) with `attempt+1`, delayed by the backoff | the **same** message (same `ID`) republished with a 2s·n delay |
| Limit | `retry_policy.max_retries` | `MaxRedeliveries = 5`, then DLQ |
| Visible as | multiple execution rows, `attempt` 1..n | logs, then the DLQ in Settings → System |

---

## 2. RabbitMQ topology (`rabbit.go`)

```mermaid
flowchart LR
  P["Publish(msg, 0)"] -->|"routing key engine.&lt;type&gt;"| EX(("pms.engine<br/>topic"))
  PD["Publish(msg, delay)"] --> DQ["pms.delay.&lt;ms&gt;<br/>TTL = ms<br/>DLX → pms.engine<br/>key engine.delayed<br/>x-expires = ms + 10 min"]
  DQ -- "TTL expired (dead-letter)" --> EX
  EX -->|"binding engine.#"| WQ["pms.work<br/>durable<br/>DLX → pms.dlx"]
  WQ -->|"prefetch = WORKER_CONCURRENCY"| C["consumers<br/>engine.HandleMessage"]
  C -- "Nack(requeue=false)" --> DLX(("pms.dlx<br/>fanout"))
  DLX --> DLQ["pms.dlq"]
  DLQ -- "ReplayDLQ (Settings → Replay)" --> EX
  PE["PublishEvent(key, payload)"] --> EV(("pms.events<br/>topic"))
  EV -.->|bind your own queue| EXT["external listeners<br/>order.* / stage.* / approval.*"]
```

| Name (prefix `pms`) | Kind | Declared by | Purpose |
|---|---|---|---|
| `pms.engine` | topic exchange, durable | `declare` | entry point for all engine messages (`engine.stage.execute`, …) |
| `pms.work` | durable queue, `x-dead-letter-exchange=pms.dlx` | `declare` | the single work queue all workers consume |
| `pms.dlx` → `pms.dlq` | fanout exchange → durable queue | `declare` | dead letters (poison, or too many redeliveries) |
| `pms.delay.<ms>` | durable queue with TTL, created **on demand** | `Publish` | delays: the message expires and is dead-lettered back into `pms.engine` |
| `pms.events` | topic exchange, durable | `declare` | lifecycle events. Nothing in PMS consumes them; they are for you |

All publishes are `persistent` and use **publisher confirms** (`ch.Confirm`). `publishRaw` waits for the ack, for at
most 10s. A nack or timeout returns an error to the engine's `flush`, which retries 3 times
(300/600/900 ms) before giving up and logging it.

### 2.1 How delays work without a plugin

```mermaid
sequenceDiagram
  participant E as engine flush
  participant R as Rabbit.Publish
  participant D as pms.delay.4000
  participant X as pms.engine
  participant W as pms.work
  E->>R: Publish(msg, 3.7s)
  R->>R: delayBucket(3.7s) = 4s → queue name pms.delay.4000
  R->>D: QueueDeclare (idempotent) {ttl 4000, dlx pms.engine, dlk engine.delayed, expires 4000+600000}
  R->>D: publish to default exchange, key = queue name (persistent, confirmed)
  Note over D: no consumers — message waits 4 s
  D-->>X: TTL expired → dead-lettered with key engine.delayed
  X-->>W: matches engine.# → delivered to a worker
```

* `delayBucket` rounds delays to limit how many queues exist: under 1s to 100 ms, under 1 min to 1 s, and longer to 10 s. A 3.7 s backoff therefore fires at 4 s, and an approval timeout of 86400 s gets a queue `pms.delay.86400000`.
* Every message in one delay queue has the same TTL, so RabbitMQ's head-of-queue expiry never blocks a shorter message behind a longer one.
* `x-expires` deletes an idle delay queue 10 minutes after it could last have been useful.
* After the dead-letter hop the routing key is `engine.delayed`, but the **body keeps `type`**, and `HandleMessage` switches on the body, so this is harmless.
* Delayed messages survive broker restarts, because the queues are durable and the messages persistent.

### 2.2 Consuming

```mermaid
flowchart TD
  CS["Consume(ctx, handler, n)"] --> L{ctx done?}
  L -->|no| CO["consumeOnce: new channel, Qos(prefetch = n), consume pms.work (manual ack)"]
  CO --> D[delivery]
  D --> SEM["semaphore (n slots) → goroutine dispatch"]
  SEM --> U{JSON ok?}
  U -->|no| NK0["Nack(false,false) → DLQ"]
  U -->|yes| H["handler(msg) with recover()"]
  H -->|nil| ACK[Ack]
  H -->|"panic → ErrPoison"| NK1["Nack → DLQ"]
  H -->|"ErrPoison or Redeliveries ≥ 5"| NK1
  H -->|other error| RD["Redeliveries++<br/>Publish(same msg, 2s × n)"]
  RD -->|ok| ACK2[Ack original]
  RD -->|publish failed| NK2["Nack(requeue=true) — RabbitMQ requeues"]
  CO -. "channel/connection closed" .-> RS["log, sleep 2s, consumeOnce again"]
  RS --> L
```

* **Ack timing:** a delivery is acked **after** the handler returns, so a crash mid-handler means RabbitMQ redelivers it. The engine makes that safe with the unique `trigger_msg_id` claim (see [ENGINE.md §11](ENGINE.md#11-failure-modes-and-how-they-recover) for the edge case this creates).
* **Parallelism:** `WORKER_CONCURRENCY` (default 8) is both the prefetch and the number of goroutines. Scale out by running more processes with `APP_MODE=worker`; they share `pms.work`.
* **Ordering:** there is no global order, and none is needed. Each order has at most one live message at a time (plus fenced stale ones), and per-order consistency comes from the DB row lock, not from the queue.

### 2.3 Connection loss

`connect` dials, opens a publisher channel, declares the topology and enables confirms. `NewRabbit` retries for about 60 s at
startup (30 × 2 s). `watch(conn)` waits for `NotifyClose` and reconnects every 3 s until it succeeds. While disconnected,
`Publish` returns "channel not available", which the engine logs as a stalled order (**Resume** fixes it).
`Consume` notices the closed delivery channel and restarts on the new connection.

### 2.4 Lifecycle events (`pms.events`)

Published by the engine's `flush` after commit, with routing keys such as:
`order.initiated`, `order.completed`, `order.failed`, `order.cancelled`, `order.retried`, `stage.completed`,
`stage.failed`, `stage.skipped`, `approval.requested`. The payload is `orderEvent(o, extra)`:

```json
{"order_id":"…","reference":"ORD-…","external_ref":"SO-1001","channel":"mobile","workflow_key":"order_fulfillment","version":1,
 "status":"COMPLETED","business_status":"FULFILLED","current_stage":"mark_fulfilled","error":"","timestamp":"…",
 "stage":"…","outcome":"…"}
```

To listen to them (e.g. in a CRM), bind your own queue in RabbitMQ to `pms.events` with `order.#` or `#`. A failed
event publish is only debug-logged and never blocks the engine. Events are notifications, not a source of truth; read the
order through the API when you need to be sure.

### 2.5 DLQ tools

| | Rabbit | Memory |
|---|---|---|
| `PeekDLQ(max)` | `basic.get` without ack on a throwaway channel; closing the channel requeues everything. The reason comes from `x-death[0].reason` (`rejected` / `expired`) | copy of the slice; the reason is the handler error |
| `ReplayDLQ(max)` | pop each message, reset `Redeliveries=0`, publish to `pms.engine`, ack. On a publish error the message is nacked back and replay stops | the same, in memory |
| `Stats` | `QueueDeclarePassive` on `work` and `dlq` → message and consumer counts | channel length and DLQ length |

The UI shows these under *Settings → System*. The API endpoints are `GET /admin/broker`, `GET /admin/dlq` and `POST /admin/dlq/replay`.

Replay is safe: stale messages are fenced by `run_seq`, and duplicates by `trigger_msg_id`.

---

## 3. In-memory broker (`memory.go`)

Same semantics, no durability:

```mermaid
flowchart LR
  P["Publish(msg, delay)"] -->|delay=0| CH[["chan (buffer 10000)"]]
  P -->|delay>0| T["time.AfterFunc(delay)"] --> CH
  CH --> G1[worker 1] & G2[worker …n]
  G1 & G2 --> H{handler}
  H -->|error, < 5| RE["Redeliveries++<br/>Publish(msg, 2s×n)"] --> CH
  H -->|"ErrPoison / ≥ 5"| DL[(dlq slice)]
  PE[PublishEvent] --> EVS[("last 1000 events<br/>(in memory, not exposed)")]
```

* Messages, delays and the DLQ are **lost on restart**. A restart during a delay or an approval timeout leaves the order waiting, and **Resume** recovers it.
* It only works with `APP_MODE=all`, because the API and workers must share one process (main.go warns otherwise).
* `Publish` copies the message (`cp := *msg`), so a later mutation by the caller cannot change what is queued.
* A panicking handler is recovered and dead-lettered as `ErrPoison`, the same as `Rabbit.dispatch`.
* Both brokers take a zap logger (`NewMemory(log)`, `NewRabbit(ctx, url, prefix, log)`). Redeliveries and dead letters are logged with `msg_id`, `order_id` and `redeliveries`.

Use it for unit and integration tests, quick demos, or the throwaway checks the docs were verified with
(`BROKER=memory go run ./cmd/server`).

---

## 4. Operational notes and caveats

* **Publishes are serialized.** `publishRaw` holds the broker mutex while it waits for each publisher confirm, so one process publishes one message at a time. This is fine at workflow speeds. For very high throughput, use a channel pool or asynchronous confirms.
* **Delay precision** is limited by the buckets: up to ±50 ms under 1 s, ±0.5 s under 1 min, ±5 s above.
* **Long delays** (approval timeouts of hours or days) sit as persistent messages in a `pms.delay.<ms>` queue. Check it in the management UI (http://localhost:15673 in Docker).
* **Prefix isolation.** `RABBITMQ_PREFIX` lets several environments share one RabbitMQ vhost (`pms.*`, `staging.*`, …).
* **Adding a message type:** add a constant in `domain`, a case in `engine.HandleMessage`, and keep it fenced by `run_seq`, or make it naturally idempotent ([AGENTS.md](../../AGENTS.md) §4 invariant 3). The broker needs no change, because `engine.#` already routes every type.
* **Swapping the transport** (Kafka, SQS, …): implement the `Broker` interface, keeping its semantics (ack after the handler, delayed publish, DLQ after N redeliveries, poison goes straight to the DLQ), then add a case in `main.go`. The engine does not change.
