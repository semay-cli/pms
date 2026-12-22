# The executors (`pms-back/internal/executor`)

Executors are the **plugins that do the work of one stage**: call a REST API, send a SOAP envelope, run SQL, evaluate
rules, open an approval, map data, wait. Each one is a small type with one method, `Execute(ctx, *Request) *Result`.
A shared `Runner` wraps every execution with the generic steps (inputs → execute → output extractors), so executors
stay simple and unaware of each other.

Executors are **pure with respect to engine state**: they receive the stage definition plus a context and return a `Result`.
They never touch the database tables of the engine, the order or the broker. Everything they want to change on the order
goes back as data (`Result.Effects`, `Result.Approval`, `Result.Wait`), and the [engine](ENGINE.md) applies it inside its transaction.

| File | Executor(s) | Stage `type` |
|---|---|---|
| `executor.go` | contracts (`Request`, `Result`, `Executor`, `Registry`, `Deps`), the `Runner` | |
| `rest.go` | `RESTExecutor`, plus shared HTTP helpers (`buildREST`, `applyAuth`, `sendHTTP`, `parseBody`, `statusMatches`, `maskHTTP`) | `rest` |
| `soap.go` | `SOAPExecutor` (uses the HTTP helpers and `xmljson`) | `soap` |
| `database.go` | `DatabaseExecutor`, `BuildSQL`, connection pools | `database` |
| `logic.go` | `DecisionExecutor`, `ApprovalExecutor`, `AutomaticExecutor` (map, set_status, webhook, delay, log, fail, noop) | `decision`, `approval`, `automatic` |

Helper packages used: `mapping` (templates, paths, JSONPath, KV mappings, extractors), `rules` (condition trees),
`xmljson` (XML → JSON, SOAP body and fault).

Related: [ENGINE.md](ENGINE.md) · [WORKFLOW_DATA_GUIDE.md](../WORKFLOW_DATA_GUIDE.md) (real requests and responses per type) · [TECHNICAL.md](../../TECHNICAL.md) §5–§7 (config reference)

---

## 1. The contracts (`executor.go`)

```go
type Executor interface {
    Type() string                                  // "rest", "soap", …
    Execute(ctx context.Context, req *Request) *Result
}
type Describer interface { Describe() TypeInfo }   // optional: label, description, outcomes for the UI palette

type Request struct {
    Stage        *domain.Stage     // key, type, config (raw JSON), retry_policy, timeout_ms, inputs, outputs
    Ctx          map[string]any    // order, steps, meta, vars, input (see §2)
    DryRun       bool              // build the request, don't perform side effects
    MockResponse any               // pretend the call returned this
    Timeout      time.Duration
}

type Result struct {
    Status    string          // completed | failed | waiting_approval | waiting
    Outcome   string          // success | failure | empty | <branch> | approved | rejected | timeout
    Request   any             // what was (or would be) sent — MASKED
    Response  any             // parsed response body (JSON; XML converted)
    Meta      map[string]any  // status_code, headers, duration_ms, raw_xml, dry_run, mocked
    Output    map[string]any  // filled by the Runner's extractors (map stage fills it directly)
    Error     string
    Retryable bool            // the engine retries only when true (or retry_all_errors)
    Missing   []string        // template paths that resolved to nothing
    Trace     any             // decision trace
    Approval  *ApprovalSpec   // waiting_approval → engine creates the task
    Wait      time.Duration   // waiting → engine schedules stage.resume
    Effects   *Effects        // business_status / metadata for the order
}
```

`Status` decides **what the engine does** (park, retry, route). `Outcome` decides **which transition** is taken.

| Status | Engine reaction ([ENGINE.md §5.2](ENGINE.md#52-applyresult-what-each-executor-status-leads-to-enginego474)) |
|---|---|
| `completed` | record, then route on `Outcome` |
| `failed` | record, then retry if `Retryable`/`retry_all_errors` and attempts are left, else route on `Outcome` (usually `failure`) |
| `waiting_approval` | create an `approval_task` from `Approval`, order → WAITING_APPROVAL |
| `waiting` | order → WAITING, `stage.resume` after `Wait` |

### Registry and dependencies

```go
func NewDefaultRegistry(d *Deps) *Registry {
    r.Register(&RESTExecutor{deps: d})
    r.Register(&SOAPExecutor{deps: d})
    r.Register(&DatabaseExecutor{deps: d, pools: map[string]*pooled{}})
    r.Register(&DecisionExecutor{})
    r.Register(&ApprovalExecutor{})
    r.Register(&AutomaticExecutor{rest: &RESTExecutor{deps: d}})   // webhook reuses REST
}
type Deps struct {
    HTTP           *http.Client         // shared, Timeout 0 (per-request timeouts via context)
    Connections    ConnectionProvider   // store: GetConnectionByName (Settings → Connections)
    DefaultTimeout time.Duration        // DEFAULT_HTTP_TIMEOUT_MS (30 s)
    AllowInternal  bool                 // ALLOW_INTERNAL_SQL — wired but not used by any executor yet
}
```

`Registry.Types()` (with `Describe()`) feeds `GET /api/v1/stage-types`. `engine.Validate` rejects unknown types.

---

## 2. The Runner: what wraps every execution

```mermaid
flowchart TD
  IN["Runner.Run(stage, ctxTree, dryRun, mock)"] --> G{registry has stage.type?}
  G -->|no| UF["failed: unknown stage type"]
  G -->|yes| CP["local = shallow copy of ctxTree<br/>(order, steps, meta, vars)"]
  CP --> I["1 · inputs: for each stage.inputs<br/>ResolveSource(expression) (default_value if nil)<br/>→ local.input.&lt;name&gt;"]
  I --> T["timeout = stage.timeout_ms or DEFAULT_HTTP_TIMEOUT_MS<br/>ctx deadline = timeout + 2 s (safety net)"]
  T --> X["2 · safeExecute: exec.Execute(ctx, Request)<br/>recover() → failed('executor panic')<br/>nil result → failed<br/>empty outcome → success/failure from status"]
  X --> O{"3 · response present AND status completed|failed<br/>AND not (dry run without mock)?"}
  O -->|yes| EX["for each stage.outputs:<br/>mapping.Extract(response, extractCtx, expression, default)<br/>extractCtx = local + response + meta_response<br/>→ Output.&lt;name&gt;  (missing → Missing 'output:…')"]
  O -->|no| R
  EX --> R["return Result, inputs"]
```

Key points:
* **Extractors also run on failed results**, so you can capture error bodies and route on them.
* In extractor templates, `response.*` is the body, `meta_response.*` is this call's status, headers and duration, and `meta.*` is still the **order** meta.
* The Runner never mutates the caller's context. `input` is added to a copy.
* The engine calls `Runner.Run` **outside** any DB transaction. The live-test API (`TestStage`) calls the same function with `dryRun` / `mock`.

### Templates in one paragraph (`mapping`)

`Resolver.String(tpl, escape)` replaces `{{path | filter…}}` with values from the context:
* `EscapeNone` is used for URLs, headers and messages.
* `EscapeXML` is used for SOAP envelopes.
* `ResolveJSONTemplate` handles JSON bodies. A whole-value placeholder keeps its native type, and placeholders inside strings are JSON-escaped.
* `ResolveSource(expr)` treats a bare string as a path (`steps.x.output.y`) and a string with `{{…}}` as a template.
* `BuildObject(KV rows)` builds nested objects from dotted keys.
* `Extract(response, ctx, expr, default)` treats a bare expression as a path or JSONPath **relative to the response**, and a template as a template over `extractCtx`.

Every unresolved path is appended to `Resolver.Missing` and surfaces as `missing_variables`.

---

## 3. REST (`rest.go`)

```mermaid
sequenceDiagram
  participant X as RESTExecutor.Execute
  participant M as mapping.Resolver
  participant H as sendHTTP
  participant S as service
  X->>X: decodeConfig(stage.config → RESTConfig)
  X->>M: buildREST: method (default GET), URL (EscapeNone), query pairs, headers
  X->>X: applyAuth: bearer → Authorization · basic → base64 · api_key → header (default X-API-Key) or query
  X->>M: body by body_mode: json (ResolveJSONTemplate) · mapping (BuildObject) · form · raw · none
  X->>X: default Content-Type + Accept: application/json, */*
  X->>X: Result.Request = maskHTTP(resolved)  (Authorization / *api-key* / *token* / *secret* headers masked)
  alt MockResponse
    X-->>X: completed, response = mock, meta {status_code 200, mocked}
  else DryRun
    X-->>X: completed, meta {dry_run: true}
  else live
    X->>H: http.NewRequestWithContext(timeout), client.Do (insecure_skip_verify → own transport)
    H->>S: request
    S-->>H: status, headers, body (read up to 10 MiB)
    X->>X: parseBody: text | xml (xmljson) | json | fallback string; empty → {}
    X->>X: statusMatches(code, success_codes "2xx" default; "2xx,404", "200-299")
  end
```

| Situation | Status / Outcome | Retryable |
|---|---|---|
| Status in `success_codes` | completed / `success` | |
| Status not matched, `continue_on_error: true` | **completed** / `failure`, so it's routed without retries | |
| Status not matched | failed / `failure` | 5xx, 408, 429 |
| Transport error (refused, reset, EOF, timeout, `net.Error`) | failed / `failure` | yes |
| Config or template error (bad URL, bad body JSON) | failed | no |

---

## 4. SOAP (`soap.go`)

Same transport as REST, with SOAP specifics:

```mermaid
flowchart LR
  A["envelope template"] -->|"Resolver.String(EscapeXML)"| B["XML request"]
  B --> C{version}
  C -->|1.1| D["Content-Type text/xml<br/>SOAPAction: &quot;action&quot;"]
  C -->|1.2| E["application/soap+xml; action=&quot;…&quot;"]
  D & E --> F[sendHTTP POST endpoint]
  F --> G["meta.raw_xml (first 64 KiB)"]
  G --> H["xmljson.Convert → JSON doc"]
  H --> I{"keep_envelope?"}
  I -->|no| J["response = SOAPBody(doc)"]
  I -->|yes| K["response = whole doc"]
  J & K --> L{"SOAPFault(body)?"}
  L -->|yes| M["failed / failure<br/>'SOAP fault: …'<br/>NOT retryable"]
  L -->|no| N{"HTTP ≥ 400?"}
  N -->|yes| O["failed, retryable if ≥ 500"]
  N -->|no| P["completed / success"]
```

XML → JSON rules (`xmljson`): namespaces are dropped, attributes become `@name`, mixed text becomes `#text`, repeated
siblings become arrays, and numbers and booleans are typed (strings with leading zeros stay strings). A mock response in
test mode may be an XML string (it is converted) or ready JSON.

Faults are treated as business answers (not retried), even though servers usually send them with HTTP 500. Set
`retry_policy.retry_all_errors` if a particular service returns transient faults.

---

## 5. Database (`database.go`)

```mermaid
sequenceDiagram
  participant X as DatabaseExecutor
  participant P as ConnectionProvider (store)
  participant B as BuildSQL
  participant DB as target database
  X->>P: GetConnectionByName(config.connection) → {driver, dsn, read_only}
  X->>B: replace each {{expr}} with $1,$2… (postgres) or ? (mysql), collect args
  note right of B: maps/arrays → JSON string · whole floats → int64<br/>no placeholders → use explicit config.params
  X->>X: Request = {connection, driver, mode, sql, params}
  alt mock / dry run
    X-->>X: completed (mock rows normalised to {rows,row_count,first})
  else read_only AND mode=exec
    X-->>X: failed "connection is read-only"
  else
    X->>X: pool(conn): one *sql.DB per connection name, rebuilt if the DSN changed
    X->>DB: QueryContext / ExecContext(args…)
    DB-->>X: rows
    X->>X: scan ≤ max_rows (default 1000), dbValue: []byte→JSON or string, time→RFC3339, ints→float64, NUMERIC→float
  end
```

Response shapes: `query` gives `{rows, row_count, first, columns}`, and `exec` gives `{rows_affected}`.

Outcomes:
* `success`;
* `empty` when no rows came back (or `failure` with `fail_if_empty`);
* `failure` on SQL errors. These are retryable when the message mentions connection, timeout or deadlock.

**Safety:** values are never concatenated into the SQL ([AGENTS.md](../../AGENTS.md) invariant 9). Only admins can register
connections, so give them least-privilege users. The `mock_lookup` connection is read-only.

---

## 6. Decision, Approval, Automatic (`logic.go`)

### Decision
It evaluates `branches` **in order** with `rules.Evaluate(condition, ctx)`. The first match becomes the outcome, and
otherwise `default_branch` is used (fallback `"default"`). There is no I/O. The status is always completed.
* `Response` is `{branch, matched}`.
* `Trace` is `[{branch, matched, rules: [{left, operator, right, left_value, right_value, result}]}]`, and the engine stores it as `raw_response.trace`.

### Approval
It resolves `title` (defaults to the stage name), `instructions` and `display_fields`
(label → value via `ResolveSource`) into an `ApprovalSpec`:
* `approver_roles` defaults to `["approver"]`;
* `timeout_action` defaults to `reject`;
* `timeout_seconds` becomes `Timeout`.

It returns `waiting_approval`. The engine does the rest (task, timeout message, `Decide`). In test mode, a
`mock_response` like `{"decision": "rejected"}` simulates the decision.

### Automatic (`action`)
| Action | Result |
|---|---|
| `noop` / `start` / `end` | completed, `{action}` |
| `map` | `BuildObject(mappings)` → response **and** output (no extractors needed) |
| `set_status` | `Effects{business_status (template), metadata (KV)}`; the engine applies them to the order |
| `webhook` | `buildREST(webhook)` + `RESTExecutor.do`. Same semantics as a REST stage; a GET without an explicit method becomes POST |
| `delay` | `delay_seconds` (template) → `waiting` with `Wait`. With a dry run, a mock or 0 s it completes immediately |
| `log` | `{message}` (the engine's audit event records the stage) |
| `fail` | failed / `failure` with `message` (deliberate stop) |

---

## 7. Retryability at a glance

```mermaid
flowchart TD
  F[stage failed] --> Q{why}
  Q -->|network / timeout / refused / reset| Y[retryable]
  Q -->|HTTP 5xx, 408, 429| Y
  Q -->|HTTP other 4xx| N[not retryable]
  Q -->|SOAP Fault| N
  Q -->|DB connection / timeout / deadlock| Y
  Q -->|SQL error, config / template error, executor panic| N
  Y --> P{"attempt ≤ max_retries?"}
  N --> RA{retry_all_errors?}
  RA -->|yes| P
  RA -->|no| ROUTE[route on 'failure']
  P -->|yes| RETRY["new attempt after backoff<br/>(engine schedules it)"]
  P -->|no| ROUTE
```

---

## 8. DryRun and MockResponse

[AGENTS.md](../../AGENTS.md) invariant 8 requires every executor to honour both:

| Executor | `DryRun` | `MockResponse` |
|---|---|---|
| REST / webhook | builds and masks the request, `meta.dry_run`, no call | response = mock, `status_code 200`, `mocked` |
| SOAP | builds the envelope, no call | XML string → converted, or JSON as-is |
| Database | builds SQL and params, no query | rows array → `{rows, row_count, first}` |
| Approval | still returns the spec (nothing is persisted in test mode) | simulates a decision |
| Automatic delay | completes immediately | completes immediately |
| Decision / map / set_status / log / fail | pure; same result as live | n/a |

The engine sets neither flag for real orders. Only `TestStage` (the builder's Test tab and `POST /stages/test`) does.

---

## 9. Adding a new executor: a worked skeleton

Example: a `kafka` stage that publishes a message.

```go
// internal/executor/kafka.go
type KafkaConfig struct {
    Topic   string `json:"topic"`
    Key     string `json:"key"`
    Payload string `json:"payload"`   // JSON template
}

type KafkaExecutor struct{ deps *Deps /* + producer */ }

func (e *KafkaExecutor) Type() string { return "kafka" }
func (e *KafkaExecutor) Describe() TypeInfo {
    return TypeInfo{Type: "kafka", Label: "Kafka publish", Description: "Publish a message to a topic",
        Outcomes: []string{domain.OutcomeSuccess, domain.OutcomeFailure}}
}
func (e *KafkaExecutor) Execute(ctx context.Context, req *Request) *Result {
    var cfg KafkaConfig
    if err := decodeConfig(req.Stage, &cfg); err != nil {
        return failed(err, false)                                   // config errors: not retryable
    }
    r := mapping.NewResolver(req.Ctx)
    body, err := r.ResolveJSONTemplate(cfg.Payload)
    res := &Result{Request: map[string]any{"topic": r.String(cfg.Topic, mapping.EscapeNone),
        "key": r.String(cfg.Key, mapping.EscapeNone), "payload": body}, Missing: r.Missing}
    if err != nil { res.Status, res.Error = StatusFailed, err.Error(); return res }
    if req.MockResponse != nil { res.Status, res.Response = StatusCompleted, req.MockResponse; return res }
    if req.DryRun { res.Status, res.Meta = StatusCompleted, map[string]any{"dry_run": true}; return res }
    // … produce with ctx; on broker/network error:
    //     res.Status, res.Error, res.Retryable = StatusFailed, err.Error(), true
    res.Status, res.Outcome = StatusCompleted, domain.OutcomeSuccess
    res.Response = map[string]any{"partition": 0, "offset": 42}     // extractors can read $.offset
    return res
}
```

Then:
1. Register it in `NewDefaultRegistry`.
2. Add config checks in `engine/validate.go::validateConfig`.
3. UI: `builder/defaults.ts` (`defaultConfig`, `outcomesFor`), `builder/forms.tsx`, and `components/common.tsx` (`stageMeta`).
4. Docs: TECHNICAL.md §6 and the OpenAPI `Stage.type` enum.

Rules ([AGENTS.md](../../AGENTS.md) §4):
* no `store` access;
* mask secrets in `Request`;
* return business failures as `Result{failed}`, never as a Go error;
* respect `ctx` (the timeout).

---

## 10. Known gaps found while documenting

* **API keys in the query string are not masked.** `maskHTTP` masks headers only. With `auth.api_key.in = "query"`, the key stays visible in `request.url` in the execution log and the context. A fix is to mask matching query parameters in `maskHTTP`.
* **`ALLOW_INTERNAL_SQL` / `Deps.AllowInternal` is not enforced** by the database executor. Connections are the only trust boundary (admin-only).
* **`POST /stages/test` returns the resolved context, including secret `vars` values, in plain text** (admin-only). `TestStage` returns the `vars` it injected without masking `is_secret` ones.
* `Retryable` for DB errors is a substring match (`connection`, `timeout`, `deadlock`). Driver error codes would be more precise.
