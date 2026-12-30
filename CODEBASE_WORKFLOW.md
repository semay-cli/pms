# Codebase Workflow — how data flows through the packages

> Package deep dives: [engine](docs/internals/ENGINE.md) · [broker](docs/internals/BROKER.md) · [executors](docs/internals/EXECUTORS.md)


Mermaid diagrams render on GitHub, GitLab, and in GoLand/VS Code with the Mermaid plugin.
Package paths are relative to `pms-back/internal/` unless noted.

1. [System context](#1-system-context)
2. [Backend package dependencies](#2-backend-package-dependencies)
3. [Startup wiring](#3-startup-wiring)
4. [Design time: building & publishing a workflow](#4-design-time)
5. [Order initiation](#5-order-initiation)
6. [Stage execution (one message)](#6-stage-execution-one-message)
7. [Inside a stage run: templating, executors, extraction](#7-inside-a-stage-run)
8. [Routing decision](#8-routing-decision)
9. [Retries, delays & dead letters](#9-retries-delays--dead-letters)
10. [Human approval flow](#10-human-approval-flow)
11. [Retry / cancel / compensation](#11-retry--cancel--compensation)
12. [Order & stage state machines](#12-state-machines)
13. [Context data lineage](#13-context-data-lineage)
14. [Frontend data flow](#14-frontend-data-flow)
15. [Authentication flow](#15-authentication-flow)

---

## 1. System context

```mermaid
flowchart LR
  subgraph Clients
    UI["pms-ui (React)"]
    EXT["External systems<br/>(ERP, shop, CRM)"]
  end
  subgraph PMS["pms-back (Go)"]
    API["api<br/>(Fiber HTTP)"]
    ENG["engine"]
    WRK["broker consumers<br/>(workers)"]
  end
  KC["Keycloak<br/>(optional)"]
  PG[("PostgreSQL<br/>schema pms")]
  MQ{{"RabbitMQ<br/>pms.engine / pms.work / pms.dlq / pms.events"}}
  SVC["Target services<br/>REST · SOAP · SQL<br/>(mock-rest, mock-soap, mock_lookup)"]

  UI -- "/api/v1 + Bearer" --> API
  EXT -- "POST /orders/initiate" --> API
  UI <-. OIDC PKCE .-> KC
  API -. JWKS .-> KC
  API --> ENG
  ENG <--> PG
  ENG -- publish --> MQ
  MQ -- consume --> WRK --> ENG
  ENG -- "executor calls" --> SVC
  MQ -- "pms.events" --> EXT
```

## 2. Backend package dependencies

Arrows mean "imports". `domain` is the leaf everybody shares, `engine` is the orchestrator, and `api` is the only HTTP-aware package.

```mermaid
flowchart TD
  main["cmd/server<br/>(wiring)"]
  api["api<br/>router · handlers · RBAC"]
  auth["auth<br/>JWT / JWKS / dev principal"]
  engine["engine<br/>initiate · handle · route · ops · validate · test"]
  executor["executor<br/>registry · runner · rest/soap/db/logic"]
  mapping["mapping<br/>paths · templates · extractors"]
  rules["rules<br/>condition evaluation"]
  xmljson["xmljson<br/>XML→JSON, SOAP faults"]
  store["store<br/>SQL repositories"]
  broker["broker<br/>rabbit · memory"]
  db["db<br/>pool · migrations"]
  seed["seed<br/>demo data"]
  telemetry["telemetry<br/>metrics · log capture · pg / victoria"]
  config["config"]
  logging["logging<br/>zap sinks · ctx loggers"]
  domain["domain<br/>types & constants"]
  apispec["api/ (embed)<br/>openapi.yaml"]

  main --> config & logging & db & store & broker & executor & engine & auth & api & seed & telemetry
  api & engine --> telemetry
  telemetry --> config
  api & engine --> logging
  api --> engine & store & auth & broker & executor & apispec
  engine --> store & broker & executor & mapping
  executor --> mapping & rules & xmljson & domain
  rules --> mapping
  store --> domain
  broker --> domain
  seed --> store
  auth --> domain
  api --> domain
  engine --> domain
```

| Package | Owns | Never does |
|---|---|---|
| `api` | HTTP parsing, auth guard, role checks, JSON responses | Business rules or SQL |
| `engine` | All state transitions of orders, executions, tasks; message semantics | Network I/O to targets (delegates to `executor`) |
| `executor` | Talking to the outside world for one stage; resolve/dry-run/mock | Touching the orders tables |
| `store` | SQL & row mapping | Deciding what the next state is |
| `mapping` / `rules` / `xmljson` | Pure, side-effect-free data transformation | I/O |
| `telemetry` | Aggregating metrics, capturing log lines, its own tables / Victoria, retention | Blocking or failing a request; labels with ids |
| `broker` | Transport, delays, DLQ, reconnect | Interpreting message content |
| `logging` | Building the zap logger (stdout/stderr/rotating file), carrying request/message scoped loggers in `ctx` | Deciding what to log |

## 3. Startup wiring

```mermaid
sequenceDiagram
  autonumber
  participant M as cmd/server main
  participant C as config
  participant D as db
  participant S as store
  participant B as broker
  participant X as executor
  participant E as engine
  participant A as api / auth
  M->>C: Load() (.env, ../.env, env)
  M->>D: Connect(DATABASE_URL, DB_SCHEMA) + Migrate (embedded SQL)
  M->>S: store.New(pool)
  M->>M: seed.Run() if SEED_DEMO (mock_lookup schema, vars, connection, workflows; also POST /admin/seed)
  M->>B: NewRabbit (declare exchanges/queues) or NewMemory
  M->>X: NewDefaultRegistry(deps) → Runner
  M->>E: engine.New(store, broker, runner)
  alt APP_MODE = all | worker
    M->>B: Consume(WORKER_CONCURRENCY, engine.HandleMessage)
  end
  alt APP_MODE = all | api
    M->>A: auth.New(cfg) (JWKS when KEYCLOAK_ENABLED) + api.NewRouter → Listen(HTTP_ADDR)
  end
```

## 4. Design time

```mermaid
sequenceDiagram
  autonumber
  actor Admin
  participant UI as pms-ui WorkflowBuilder
  participant API as api handlers
  participant ENG as engine
  participant ST as store
  Admin->>UI: drag stages, configure, connect edges
  UI->>API: PUT /versions/:id {stages, transitions, settings}
  API->>ST: SaveDefinition (draft only, replaces graph in one tx)
  API->>ENG: Validate(version) → issues
  API-->>UI: saved + issues (shown on nodes)
  Admin->>UI: Stage drawer → Test (resolve / execute / mock)
  UI->>API: POST /stages/test {stage, context, mode}
  API->>ENG: TestStage → Runner.Run(DryRun?) → NextStage
  API-->>UI: resolved request, response, outputs, missing vars, next stage
  Admin->>UI: Publish
  UI->>API: POST /versions/:id/publish
  API->>ENG: Validate (errors block)
  API->>ST: PublishVersion (status=published, immutable)
```

## 5. Order initiation

```mermaid
sequenceDiagram
  autonumber
  participant C as Client (UI / external)
  participant API as api.initiate
  participant ENG as engine.Initiate
  participant ST as store
  participant PG as Postgres
  participant MQ as broker
  C->>API: POST /orders/initiate {workflow_key, payload, channel?} + Idempotency-Key / X-Channel
  API->>API: request logger (X-Request-ID) · auth + role (operator | api_client)
  API->>ENG: Initiate(req, actor)
  ENG->>ENG: channel = body / X-Channel / DEFAULT_CHANNEL
  ENG->>ST: GetOrderByIdempotencyKey(channel, key)
  alt key already used
    ENG-->>API: same request → existing order (replay=true) → 200 · different request → 422
  else new
    ENG->>ST: GetChannel: exists · enabled · allows workflow (else 422)
    ENG->>ST: ResolveVersion(key, version)
    ENG->>ENG: check required_fields, build context {order, steps:{}, meta}
    ENG->>PG: BEGIN; INSERT orders (PENDING, run_seq=1); INSERT order_events; COMMIT
    ENG->>MQ: publish stage.execute(start_stage, run_seq=1, attempt=1)
    ENG->>MQ: event order.initiated (pms.events)
    ENG-->>API: order → 202 {order_id, reference, channel, tracking_url}
  end
```

## 6. Stage execution (one message)

```mermaid
sequenceDiagram
  autonumber
  participant MQ as broker (pms.work)
  participant ENG as engine.HandleMessage / executeStage
  participant PG as Postgres (store)
  participant RUN as executor.Runner
  participant T as Target service
  MQ->>ENG: stage.execute {order_id, stage_key, run_seq, attempt, msg_id}
  rect rgb(238,242,255)
  note over ENG,PG: tx1 — claim
  ENG->>PG: SELECT order FOR UPDATE
  ENG->>ENG: stale run_seq / terminal? → ack & drop
  ENG->>PG: INSERT stage_execution RUNNING (trigger_msg_id unique)
  note right of PG: duplicate msg_id → no-op (idempotent)
  ENG->>PG: order.status=RUNNING, current_stage=key; COMMIT
  end
  ENG->>ENG: runtimeContext = order.context + vars (variables table) + meta
  ENG->>RUN: Run(stage, ctx)
  RUN->>T: HTTP / SOAP / SQL (outside any transaction)
  T-->>RUN: response
  RUN-->>ENG: Result {status, outcome, request, response, output, retryable, approval, wait, effects}
  rect rgb(236,253,245)
  note over ENG,PG: tx2 — record & route
  ENG->>PG: SELECT order FOR UPDATE (re-check run_seq)
  ENG->>PG: UPDATE stage_execution (resolved_request, raw_response, output, error, duration)
  ENG->>ENG: steps[key] = {status, outcome, request, response, output…}; apply effects
  ENG->>ENG: applyResult → route / retry / wait (fills outbox)
  ENG->>PG: UPDATE order; INSERT order_events; COMMIT
  end
  ENG->>MQ: flush outbox (next stage.execute, delayed retries, lifecycle events)
  ENG-->>MQ: ack
```

## 7. Inside a stage run

```mermaid
flowchart LR
  subgraph executor.Runner.Run
    I["stage.inputs<br/>mapping.BuildObject"] --> CTX["ctx + input.*"]
    CTX --> EX{"Registry.Get(type)"}
    EX -->|rest| R["rest.go<br/>URL/query/headers/auth/body templates<br/>http.Client → parseBody"]
    EX -->|soap| S["soap.go<br/>envelope (XML-escaped)<br/>POST → xmljson.Convert / SOAPFault"]
    EX -->|database| D["database.go<br/>BuildSQL → bound params<br/>pooled sql.DB → rows"]
    EX -->|decision| DE["logic.go<br/>rules.Evaluate per branch → outcome=branch"]
    EX -->|approval| AP["logic.go<br/>ApprovalSpec (title, roles, display)"]
    EX -->|automatic| AU["logic.go<br/>map / set_status / webhook / delay / log / fail"]
    R & S & D & DE & AP & AU --> RES["Result"]
    RES --> O["stage.outputs<br/>mapping.Extract(response, ctx, expr, default)"]
    O --> OUT["Result.Output"]
  end
  TPL["mapping.Resolver<br/>{{path | filter}}<br/>Lookup / JSONPath (ojg)"] -.used by.-> I & R & S & D & DE & AP & AU & O
```

## 8. Routing decision

```mermaid
flowchart TD
  A["Result from executor"] --> B{status}
  B -->|waiting_approval| W1["create approval_task<br/>order WAITING_APPROVAL<br/>schedule approval.timeout"]
  B -->|waiting| W2["order WAITING<br/>schedule stage.resume (delay)"]
  B -->|failed| F{"retryable AND<br/>attempt ≤ max_retries?"}
  F -->|yes| RT["enqueue same stage<br/>attempt+1, delay = backoff"]
  F -->|no| N
  B -->|completed| N["NextStage(from, outcome)"]
  N --> M1{"exact trigger match?"}
  M1 -->|yes| GO["enqueue target stage"]
  M1 -->|no| M2{"'*' wildcard?"}
  M2 -->|yes| GO
  M2 -->|no| M3{"outcome non-negative<br/>AND 'success' edge?"}
  M3 -->|yes| GO
  M3 -->|no| END{"outcome negative?<br/>(failure/rejected/timeout)"}
  END -->|yes| FAIL["order FAILED<br/>failed_stage_key, error"]
  END -->|no| DONE["order COMPLETED"]
  GO --> LIM{"step_count > max_steps?"}
  LIM -->|yes| FAIL
```

## 9. Retries, delays & dead letters

```mermaid
flowchart LR
  P["engine outbox"] -->|"delay = 0"| EX(("pms.engine<br/>topic"))
  P -->|"delay > 0"| DQ["pms.delay.&lt;ms&gt;<br/>TTL queue"]
  DQ -->|"TTL expires → DLX"| EX
  EX -->|"engine.#"| WQ["pms.work"]
  WQ --> C["consumer → engine.HandleMessage"]
  C -->|ok / business failure| ACK["ack"]
  C -->|"transient infra error<br/>(redeliveries < 5)"| RE["republish with delay<br/>redeliveries+1"] --> DQ
  C -->|"poison or ≥ 5"| DLX(("pms.dlx")) --> DLQ["pms.dlq"]
  DLQ -->|"/admin/dlq/replay"| EX
  C -. lifecycle .-> EV(("pms.events"))
```

Stage-level retries (from `retry_policy`) and infrastructure redeliveries are different things. The first is a business retry of an external call and shows up as a new attempt row. The second covers the engine itself failing (DB down), is invisible in the order history, and ends in the DLQ.

## 10. Human approval flow

```mermaid
sequenceDiagram
  autonumber
  participant ENG as engine
  participant PG as Postgres
  participant MQ as broker
  actor AP as Approver
  participant UI as pms-ui Approvals
  participant API as api
  ENG->>PG: approval_task(pending, roles, display, due_at); order WAITING_APPROVAL
  ENG->>MQ: approval.timeout (delay = timeout_seconds)
  ENG->>MQ: event approval.requested
  AP->>UI: open inbox
  UI->>API: GET /approvals?status=pending&mine=true
  API->>PG: ListTasks (role overlap)
  AP->>UI: Approve + comment
  UI->>API: POST /approvals/:id/decision
  API->>ENG: Decide(task, decision, principal)
  ENG->>ENG: principal has a task role? require_comment satisfied?
  ENG->>PG: lock order → lock task; task approved; execution COMPLETED<br/>response = {decision, approved, comment, decided_by, decided_at} → output extractors
  ENG->>ENG: route(outcome=approved | rejected)
  ENG->>MQ: next stage.execute
  note over MQ,ENG: later the approval.timeout arrives → task no longer pending → dropped
```

## 11. Retry / cancel / compensation

```mermaid
sequenceDiagram
  autonumber
  participant OP as Operator / API client
  participant API as api
  participant ENG as engine (operations.go)
  participant PG as Postgres
  participant MQ as broker
  OP->>API: POST /orders/:id/retry {stage_key, payload_overrides}
  API->>ENG: Retry
  ENG->>PG: lock order; deepMerge(order.payload, overrides); run_seq+1; status RUNNING; clear error
  ENG->>MQ: stage.execute(stage_key, new run_seq)
  note right of MQ: old queued/delayed messages carry the old run_seq → dropped
  OP->>API: POST /orders/:id/cancel {reason, compensate:true}
  API->>ENG: Cancel
  ENG->>PG: status CANCELLED, run_seq+1, cancel pending tasks, event
  ENG->>MQ: stage.execute(compensation_stage_key, is_compensation=true)
  MQ->>ENG: compensation chain runs while order stays CANCELLED
```

## 12. State machines

```mermaid
stateDiagram-v2
  direction LR
  [*] --> PENDING: initiate
  PENDING --> RUNNING: first stage claimed
  RUNNING --> RUNNING: stage done → next / retry scheduled
  RUNNING --> WAITING_APPROVAL: approval stage
  RUNNING --> WAITING: delay action
  WAITING_APPROVAL --> RUNNING: decided / timeout
  WAITING --> RUNNING: delay elapsed
  RUNNING --> COMPLETED: no next stage (non-negative)
  RUNNING --> FAILED: exhausted / negative w/o route / max_steps
  FAILED --> RUNNING: retry / skip
  COMPLETED --> RUNNING: retry (from stage)
  PENDING --> CANCELLED: cancel
  RUNNING --> CANCELLED: cancel
  WAITING_APPROVAL --> CANCELLED: cancel
  WAITING --> CANCELLED: cancel
  CANCELLED --> RUNNING: retry
```

Stage executions go through `RUNNING → COMPLETED | FAILED | WAITING | WAITING_APPROVAL → (COMPLETED)`, and can also end `CANCELLED` or `SKIPPED`.

## 13. Context data lineage

How a value travels from the initiate payload into a downstream request, using the seeded workflow as the example:

```mermaid
flowchart LR
  P["POST payload<br/>customer.id = CUST-002"] --> O["context.order.customer.id"]
  O -->|"SOAP envelope<br/>{{order.customer.id}}"| S1["credit_check<br/>raw XML response"]
  S1 -->|xmljson.Convert| S1R["steps.credit_check.response<br/>CheckCreditResponse.CreditScore = 655"]
  S1R -->|"extractor credit_score =<br/>$.CheckCreditResponse.CreditScore"| S1O["steps.credit_check.output.credit_score"]
  O -->|"SQL … WHERE customer_id = {{order.customer.id}}<br/>(bound $1)"| D1["customer_tier rows"]
  D1 -->|"extractor tier = $.first.tier"| D1O["steps.customer_tier.output.tier"]
  S1O & D1O -->|"rules: credit_score ≥ 700 AND tier in GOLD,PLATINUM<br/>AND total ≤ auto_approve_limit"| DEC["risk_decision<br/>outcome = manual_review"]
  DEC --> APR["manager_approval<br/>display: Score = {{steps.credit_check.output.credit_score}}"]
  APR -->|"extractor approved_by = $.decided_by"| FUL["fulfill_order body_mapping<br/>approved_by = steps.manager_approval.output.approved_by"]
```

## 14. Frontend data flow

```mermaid
flowchart TD
  subgraph lib
    AUTH["lib/auth.tsx<br/>AuthProvider: GET /config → OIDC (oidc-client-ts) → token"]
    APIc["lib/api.ts<br/>fetch wrapper + bearer"]
    VARS["lib/variables.ts<br/>upstreamOf · buildVariables · buildSampleContext"]
  end
  RQ["@tanstack/react-query cache"]
  AUTH -->|setTokenProvider| APIc
  APIc <--> RQ
  subgraph Builder["pages/WorkflowBuilder.tsx"]
    FLOW["ReactFlow canvas<br/>StageNode · edges"]
    DRAWER["builder/StageDrawer<br/>forms.tsx per type"]
    PICK["VariablePicker / TemplateField / KVEditor"]
    RB["RuleBuilder"]
  end
  RQ --> Builder
  FLOW -->|"draft state (stages, transitions)"| DRAWER
  VARS -->|"upstream outputs + sample responses"| PICK
  DRAWER --> PICK & RB
  DRAWER -->|"Test tab"| APIc
  Builder -->|"save / validate / publish"| APIc
  subgraph Runtime
    OL["pages/Orders"] --> OD["pages/OrderDetail<br/>tracker graph + execution inspector"]
    APV["pages/Approvals"]
    SET["pages/Settings"]
  end
  RQ -->|"polling 1.5–4 s"| Runtime
```

## 15. Authentication flow

```mermaid
sequenceDiagram
  autonumber
  participant B as Browser (pms-ui)
  participant API as pms-back
  participant KC as Keycloak
  B->>API: GET /api/v1/config (public)
  API-->>B: {keycloak_enabled, url, realm, client_id}
  alt disabled
    B->>API: requests without token → dev principal (all roles)
  else enabled
    B->>KC: Authorization Code + PKCE (client pms-ui)
    KC-->>B: /auth/callback?code → tokens
    B->>API: Authorization: Bearer <access_token>
    API->>KC: JWKS (cached)
    API->>API: verify sig, exp, iss (KEYCLOAK_PUBLIC_URL/realms/pms), aud?
    API->>API: roles = realm_access ∪ resource_access → Principal → RBAC guard
  end
  note over B,KC: machine clients use client_credentials on client pms-api (role api_client)
```
