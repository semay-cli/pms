# Workflow data guide: building workflows on the mock services, and what data you see at every step

This guide answers three questions:

1. **How do I build a workflow** against the mock REST, SOAP and DB services, in the UI or as a JSON file?
2. **How do I use one service's response in the next call**: extract it, decide on it, reshape it, pass it on, or route on its errors?
3. **What exactly is sent and received** when you start an order, at every stage while it runs, and when people act on it in between?

Every request and response below was captured from a real run of this codebase (`order_fulfillment` order `seed-fo-auto-gold`
and the tutorial workflow in §8). IDs and timestamps will differ on your machine, but the shapes will not.

| Related | |
|---|---|
| [USER_GUIDE.md](USER_GUIDE.md) | Click-by-click tour of the builder UI |
| [TECHNICAL.md](../TECHNICAL.md) §5–§7 | Full reference for templating filters, stage configs and rule operators |
| [FIXTURES.md](FIXTURES.md) | Fake users, customers and scenarios; `./scripts/fixtures.sh run` |
| [examples/quote_and_promise.workflow.json](examples/quote_and_promise.workflow.json) | The tutorial workflow from §8, ready to import |
| Swagger | http://localhost:8080/api/docs |

---

## 1. The one idea: everything goes through the order context

An order carries one JSON document, the **context**. Every stage reads from it with paths or templates, and every stage
writes its result back under `steps.<stage_key>`. "Using the response of another service" always means
reading `steps.<that_stage>.output.<field>` (or `.response.<field>`) in a later stage.

```mermaid
sequenceDiagram
  autonumber
  participant C as Client (shop, UI, curl)
  participant API as PMS API
  participant ENG as Engine
  participant X as Stage executor
  participant S as External service (mock)
  C->>API: POST /orders/initiate {workflow_key, payload}
  API->>ENG: context = {order: payload, meta: {...}, steps: {}}
  loop each stage
    ENG->>X: stage config + context (+ vars)
    X->>X: resolve templates → request
    X->>S: HTTP / SOAP / SQL request
    S-->>X: response
    X->>X: output extractors → output
    X-->>ENG: status, outcome, request, response, meta, output, error
    ENG->>ENG: context.steps[key] = result; pick transition by outcome
  end
  C->>API: GET /orders/:id (status, history, context)
```

Per stage:

```
inputs (optional)  →  request (templates resolved)  →  service  →  response  →  output extractors  →  outcome  →  next stage
   input.*              steps.X.request                            steps.X.response   steps.X.output   transition trigger
```

---

## 2. Where to see the data

| Where | What you see |
|---|---|
| **UI → Orders → (order) → click a stage** | Inspector showing the resolved request (secrets masked), raw response, extracted output, error, attempt, duration, decision trace and SOAP XML |
| **UI → Orders → (order) → Workflow context** | The live context document: `order`, `meta`, `steps.*` |
| **UI → Builder → stage → Test tab** | Run one stage *before* publishing. *Resolve* builds the request without calling anything. *Execute live* calls the service. You can also paste a sample response to test extractors |
| **API** `GET /api/v1/orders/:id` | `order` (incl. `context`), `history`, `approvals`, `current_stage` |
| **API** `POST /api/v1/stages/test` | Same as the Test tab (§7.10) |
| **SQL** `pms.stage_executions` | `resolved_request`, `raw_response`, `output`, `error` per attempt (queries in [FIXTURES.md](FIXTURES.md#follow-it-in-the-database)) |

---

## 3. Starting an order

### 3.1 Request

`POST /api/v1/orders/initiate`. Roles: `operator` or `api_client` (or `workflow_admin`).

```bash
curl -s http://localhost:8080/api/v1/orders/initiate \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: SO-1001' \
  -d '{
    "workflow_key": "order_fulfillment",
    "external_ref": "SO-1001",
    "metadata": {"channel": "web"},
    "payload": {
      "order_id": "SO-1001",
      "customer": {"id": "CUST-001", "name": "Acme Corp", "email": "buyer@acme.test"},
      "items": [{"sku": "SKU-100", "quantity": 2, "unit_price": 49.5}],
      "total_amount": 99, "currency": "USD",
      "shipping": {"address": "1 Main St", "city": "Springfield", "country": "US"}
    }
  }'
# auth disabled: optionally add -H 'X-Dev-User: storefront' -H 'X-Dev-Roles: api_client'
# Keycloak: -H "Authorization: Bearer $TOKEN" (see docs/KEYCLOAK.md)
```

| Field | Required | Meaning |
|---|---|---|
| `workflow_key` | yes | Which workflow. Uses the latest **published** version |
| `payload` | yes | Any JSON object. It becomes `order.*` in every template, so **you define its shape** |
| `version` | no | Pin a specific published version |
| `idempotency_key` (or `Idempotency-Key` header) | recommended | Sending the same key again returns the existing order instead of creating a new one |
| `external_ref` | no | Your own reference. It is searchable in the UI and appears as `meta.external_ref` |
| `metadata` | no | Free-form. It is merged into order metadata (and `set_status` stages add to it) |

**What the payload must contain** is set per workflow: *Builder → Settings → Required fields* (`settings.required_fields`).
`order_fulfillment` requires `order_id`, `customer.id` and `items`. The *sample payload* in the same dialog pre-fills
*Orders → New order* and the Test tab, so it is the best documentation of a workflow's expected payload.

### 3.2 Responses

| HTTP | When | Body |
|---|---|---|
| **202** | New order accepted | `{"order_id":"ace74a23-…","reference":"ORD-20261222-4US3X7","status":"PENDING","workflow_key":"order_fulfillment","version":1,"current_stage":"order_received","idempotent_replay":false,"tracking_url":"/api/v1/orders/ace74a23-…"}` |
| **200** | Same idempotency key again | the same shape with `"idempotent_replay": true` and the order's *current* status, e.g. `"status":"COMPLETED","current_stage":"mark_fulfilled"` |
| **422** | Channel unknown / disabled / not allowed for the workflow, or the idempotency key was already used with a different payload | `{"error":"unprocessable: channel \"legacy_pos\" is disabled","status":422}` ([OPERATIONS.md](OPERATIONS.md#3-channels)) |
| 400 | Missing required field | `{"error":"invalid request: payload field \"customer.id\" is required","status":400}` |
| 404 | Unknown key or nothing published | `{"error":"not found: no runnable version for workflow \"nope\" (publish one first)","status":404}` |
| 401 / 403 | No or invalid token / missing role | `{"error":"…","status":401}` |

Initiation is asynchronous: the 202 comes back before any stage has run. Poll the tracking URL, or watch the UI.

### 3.3 Following the order: `GET /api/v1/orders/:id`

`:id` accepts the UUID or the reference (`ORD-…`). The response is trimmed here:

```jsonc
{
  "order": {
    "id": "3eccd260-…", "reference": "ORD-20261222-RKAAY5", "external_ref": "seed-fo-manager-approved",
    "workflow_key": "order_fulfillment", "version": 1,
    "status": "COMPLETED",              // PENDING RUNNING WAITING WAITING_APPROVAL COMPLETED FAILED CANCELLED
    "business_status": "FULFILLED",     // set by set_status stages; your own vocabulary
    "current_stage_key": "mark_fulfilled", "failed_stage_key": "", "error": "",
    "payload":  { ... what you sent ... },
    "metadata": { "fulfillment_id": "FUL-A5VUU834", "tracking_number": "1Z8ESZTH5K4EX2B3", ... },
    "run_seq": 1, "step_count": 9, "created_by": "storefront",
    "created_at": "…", "completed_at": "…",
    "context": { "order": {…}, "meta": {…}, "steps": {…} }      // ?include_context=false to omit
  },
  "current_stage": { "key": "mark_fulfilled", "name": "Mark Fulfilled", "type": "automatic" },
  "history": [   // one entry per stage attempt, oldest first
    { "execution_id": "ff93…", "stage_key": "order_received", "stage_type": "automatic", "status": "COMPLETED",
      "outcome": "success", "attempt": 1, "error": "", "duration_ms": 1, "is_compensation": false,
      "started_at": "…", "finished_at": "…" },
    ...
  ],
  "approvals": [ { ...approval tasks of this order, see §3.4... } ]
}
```

`GET /api/v1/orders/:id/executions` returns the full executions, including request, response and output.
`GET /api/v1/orders/:id/events` returns the audit trail.

### 3.4 Acting on an order while it runs

These are the requests people (or systems) send to an order **between** stages.

**Approve or reject.** Approval stages create a task and park the order in `WAITING_APPROVAL`.

```bash
GET  /api/v1/approvals?status=pending&order_id=<order uuid>        # role approver
POST /api/v1/approvals/<task id>/decision   {"decision": "approve", "comment": "Known customer"}   # or "reject"
```

The task (a real one, shortened):

```json
{
  "id": "2b6b6d7a-…", "order_id": "3eccd260-…", "order_reference": "ORD-20261222-RKAAY5",
  "stage_key": "manager_approval", "status": "approved", "approver_roles": ["approver"],
  "title": "Approve order SO-1004 for Globex Inc",
  "instructions": "Customer tier SILVER with credit score 655 (MEDIUM risk). Amount exceeds the auto-approve limit of 1000.",
  "display": [{"label": "Customer", "value": "Globex Inc (CUST-002)"}, {"label": "Amount", "value": "597 USD"},
              {"label": "Credit score", "value": 655}, {"label": "Reservation", "value": "RSV-4BPJ8CLX"}],
  "require_comment": false, "comment": "Known customer, approved for Q4 campaign",
  "decided_by": "mary.manager", "decided_at": "…", "due_at": "…"
}
```

`title`, `instructions` and `display` are templates in the approval stage's config, filled from earlier stages' outputs.
This is how an approver sees the data other services returned.

**Operations** (role `operator`; retry and cancel are also open to `api_client`):

| Endpoint | Body | Use |
|---|---|---|
| `POST /orders/:id/retry` | `{"stage_key": "credit_check", "payload_overrides": {"customer": {"id": "CUST-001"}}, "force": false}` (all optional) | Restart from the failed stage (default) or any stage. The overrides are deep-merged into `order.*` |
| `POST /orders/:id/cancel` | `{"reason": "Customer withdrew", "compensate": true}` | Stop the order. `compensate` runs the workflow's compensation stage, e.g. releasing the inventory reservation |
| `POST /orders/:id/skip` | `{"stage_key": "…", "outcome": "success", "output": {"tier": "GOLD"}, "reason": "…"}` | Mark a failed or waiting stage as done, using output you supply by hand. Later stages read it as if the service had returned it |
| `POST /orders/:id/resume` | none | Re-queue the current stage of a stuck order |

Retry, cancel and skip bump `run_seq`, which drops stale in-flight messages for the old path. See TECHNICAL.md §8.

---

## 4. The context, exactly

The real `steps.check_inventory` entry of an order (the request headers are masked):

```jsonc
{
  "status": "COMPLETED", "outcome": "success", "attempt": 1, "error": "",
  "started_at": "…", "finished_at": "…",
  "request":  { "method": "POST", "url": "http://localhost:9001/api/inventory/check",
                "headers": { "X-API-Key": "demo-k…(masked)", "X-Correlation-Id": "ORD-20261222-RKAAY5", ... },
                "body": { "order_id": "SO-1004", "warehouse_region": "US", "items": [{"sku": "SKU-200", "quantity": 3, "unit_price": 199}] } },
  "response": { "order_id": "SO-1004", "available": true, "warehouse": "WH-WEST", "reservation_id": "RSV-4BPJ8CLX",
                "items": [{"sku": "SKU-200", "known": true, "in_stock": true, "requested": 3, "available_qty": 20}],
                "checked_at": "…" },
  "meta":     { "status_code": 200, "duration_ms": 1, "headers": { "Content-Type": "application/json", ... } },
  "output":   { "available": true, "warehouse": "WH-WEST", "reservation_id": "RSV-4BPJ8CLX", "unavailable_skus": [] }
}
```

The other top-level keys:

| Key | Content | Example |
|---|---|---|
| `order.*` | The initiate payload, plus any retry overrides | `order.customer.id`, `order.items[0].sku` |
| `steps.<key>.*` | As above, for every stage that has run | `steps.credit_check.output.credit_score` |
| `meta.*` | Order facts | `meta.reference` (ORD-…), `meta.order_id` (uuid), `meta.channel` (web, mobile, partner…), `meta.external_ref`, `meta.workflow_key`, `meta.version`, `meta.created_by`, `meta.created_at` |
| `vars.*` | Global variables (Settings → Variables), injected at run time and **never stored** in the order | `vars.MOCK_REST_URL`, `vars.MOCK_API_KEY` |
| `fn.*` | Helpers | `fn.now`, `fn.uuid`, `fn.date`, `fn.unix`, `fn.unix_ms` |
| `input.*` | The current stage's *Inputs* tab values (also stored as `steps.<key>.input`) | |

Use `steps.<key>.output.*` in later stages rather than `.response.*`. Outputs are a contract you name yourself. If the
service changes its response, you fix one extractor instead of every template that reads it.

---

## 5. What every stage type sends and returns

| Type | `request` (what was sent) | `response` (what came back) | `meta` | Outcomes you can route on |
|---|---|---|---|---|
| `rest` | `{method, url, headers, body}` after templating | Parsed body (JSON; XML converted; text as string) | `status_code`, `duration_ms`, `headers` | `success`, `failure` (after retries, or immediately with `continue_on_error`) |
| `soap` | `{url, method, headers (SOAPAction), body: envelope XML}` | SOAP **Body content converted to JSON** | as REST, plus `raw_xml` | `success`, `failure` (incl. SOAP Fault) |
| `database` | `{connection, driver, mode, sql with $1.., params}` | `{rows, first, columns, row_count}` (query) or `{rows_affected}` (exec) | `duration_ms` | `success`, `empty` (no rows), `failure` |
| `decision` | `{branches: N, default_branch}` | `{branch, matched}` + `trace` of every rule with its left and right values | | the branch names you define |
| `approval` | `{title, instructions, display, approver_roles, require_comment, timeout_action}` | `{decision, approved, comment, decided_by, decided_at}` | | `approved`, `rejected`, `timeout` |
| `automatic: map` | `{mappings: N}` | The object built from the mappings (also the output) | | `success` |
| `automatic: webhook` | as REST | as REST | as REST | `success`, `failure` |
| `automatic: set_status` | `{business_status, metadata}` resolved | same | | `success` |
| `automatic: delay` / `log` / `noop` / `fail` | config resolved | small status object | | `success` / `failure` |

A transition's trigger is an outcome above or `*`. Routing picks, in this order:
1. the transition whose trigger equals the outcome;
2. a `*` transition, which catches **any** outcome, failures included. That's why `notify → quoted *` in §8 makes the notification best-effort;
3. for non-negative outcomes only, a `success` transition.

If nothing matches, the order **completes** for a success-like outcome (`success`, `empty`, a branch name, `approved`) and
**fails** for `failure`, `rejected` or `timeout`, with the error `stage X ended with outcome "failure" and no matching transition`.

### 5.1 One real order, stage by stage (`order_fulfillment`, GOLD customer, happy path)

Each block shows **config → request → response → output**. Config is what you type in the builder; the rest is what
the inspector shows.

**① `order_received`: automatic / map.** It normalizes the payload into reusable fields.
```text
config.mappings   customer_id ← order.customer.id      total ← order.total_amount
                  item_count  ← {{order.items | length}}  primary_sku ← order.items[0].sku   received_at ← {{fn.now}}
output            {"customer_id":"CUST-001","total":99,"item_count":1,"primary_sku":"SKU-100","received_at":"2026-12-22T08:29:45Z"}
```

**② `check_inventory`: REST POST to the mock warehouse.**
```text
config.url        {{vars.MOCK_REST_URL}}/api/inventory/check
config.auth       api_key  X-API-Key = {{vars.MOCK_API_KEY}}        header X-Correlation-Id = {{meta.reference}}
config.body       {"order_id": "{{order.order_id}}", "warehouse_region": "{{order.shipping.country}}", "items": "{{order.items}}"}
request.body      {"order_id":"SO-1001","warehouse_region":"US","items":[{"sku":"SKU-100","quantity":2,"unit_price":49.5}]}
response          {"order_id":"SO-1001","available":true,"warehouse":"WH-EAST","reservation_id":"RSV-Y3G964L9",
                   "items":[{"sku":"SKU-100","known":true,"in_stock":true,"requested":2,"available_qty":470}],"checked_at":"…"}
meta              {"status_code":200,"duration_ms":1}
extractors        available ← $.available   reservation_id ← $.reservation_id   warehouse ← $.warehouse
                  unavailable_skus ← $.items[?(@.in_stock == false)].sku
output            {"available":true,"reservation_id":"RSV-Y3G964L9","warehouse":"WH-EAST","unavailable_skus":[]}
```
Note `"items": "{{order.items}}"`: the placeholder is the **whole** JSON value, so the array is inserted as an array, not as a string.

**③ `credit_check`: SOAP to the mock credit bureau.**
```xml
<!-- request.body (envelope after templating) -->
<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:cr="http://pms.local/credit">
  <soapenv:Header/>
  <soapenv:Body>
    <cr:CheckCreditRequest>
      <cr:CustomerId>CUST-001</cr:CustomerId>
      <cr:CustomerName>Acme Corp</cr:CustomerName>
      <cr:Amount>99</cr:Amount>
      <cr:Currency>USD</cr:Currency>
    </cr:CheckCreditRequest>
  </soapenv:Body>
</soapenv:Envelope>
<!-- meta.raw_xml (what the service returned), shortened -->
<soap:Body><cr:CheckCreditResponse>
  <cr:ReferenceId>CRD-RZZ7M5PBDU</cr:ReferenceId><cr:CreditScore>780</cr:CreditScore><cr:RiskLevel>LOW</cr:RiskLevel>
  <cr:Approved>true</cr:Approved><cr:CreditLimit>50000.00</cr:CreditLimit><cr:AvailableCredit>48800.00</cr:AvailableCredit>
  <cr:RequestedAmount currency="USD">99.00</cr:RequestedAmount>
  <cr:Reasons><cr:Reason>score=780</cr:Reason><cr:Reason>available=48800.00</cr:Reason></cr:Reasons>
</cr:CheckCreditResponse></soap:Body>
```
```jsonc
// response: the same data as JSON. Namespaces are dropped, numbers and booleans are typed,
// an attribute becomes "@currency", element text becomes "#text", and repeated elements become an array.
{"CheckCreditResponse": {"ReferenceId": "CRD-RZZ7M5PBDU", "CreditScore": 780, "RiskLevel": "LOW", "Approved": true,
  "CreditLimit": 50000, "AvailableCredit": 48800, "CustomerId": "CUST-001", "CheckedAt": "…",
  "RequestedAmount": {"#text": 99, "@currency": "USD"},
  "Reasons": {"Reason": ["score=780", "available=48800.00"]}}}
// extractors: credit_score ← $.CheckCreditResponse.CreditScore, risk_level ← …RiskLevel, credit_approved ← …Approved,
//             credit_limit ← …CreditLimit, credit_ref ← …ReferenceId
// output
{"credit_score": 780, "risk_level": "LOW", "credit_approved": true, "credit_limit": 50000, "credit_ref": "CRD-RZZ7M5PBDU"}
```

**④ `customer_tier`: database query on the `mock_lookup` connection.**
```text
config.sql        SELECT customer_id, name, tier, discount_pct, max_auto_approve_amount, account_manager
                  FROM customers WHERE customer_id = {{order.customer.id}} AND active
request           {"connection":"mock_lookup","mode":"query","sql":"… WHERE customer_id = $1 AND active","params":["CUST-001"]}
response          {"rows":[{…}],"first":{"customer_id":"CUST-001","name":"Acme Corp","tier":"GOLD","discount_pct":10,
                   "max_auto_approve_amount":5000,"account_manager":"alice.manager"},"columns":[…],"row_count":1}
extractors        tier ← $.first.tier (default "STANDARD")   discount_pct ← $.first.discount_pct (default 0)
                  auto_approve_limit ← $.first.max_auto_approve_amount (default 0)   account_manager ← $.first.account_manager
output            {"tier":"GOLD","discount_pct":10,"auto_approve_limit":5000,"account_manager":"alice.manager"}
```
The placeholder became `$1` with a bound parameter, so the value is never concatenated into the SQL.

**⑤ `risk_decision`: decision.** It combines outputs from three services. This is the stored `trace`, condensed:
```text
branch reject        (OR)  steps.check_inventory.output.available is_false        → true  is_false  → false
                           steps.credit_check.output.credit_score  lt 500           → 780 < 500   → false
                           steps.credit_check.output.credit_approved eq false       → true = false → false
branch auto_approve  (AND) steps.customer_tier.output.tier in GOLD,PLATINUM         → GOLD        → true
                           steps.credit_check.output.credit_score gte 700           → 780 ≥ 700   → true
                           order.total_amount lte steps.customer_tier.output.auto_approve_limit (right_type=path) → 99 ≤ 5000 → true
response             {"branch":"auto_approve","matched":true}      → outcome auto_approve → fulfill_order
```

**⑥ `fulfill_order`: REST POST.** Its body is assembled from **five** earlier stages with a KV *mapping* (`body_mode: mapping`).
```text
config.body_mapping   order_id ← order.order_id                       reservation_id ← steps.check_inventory.output.reservation_id
                      warehouse ← steps.check_inventory.output.warehouse  credit.reference ← steps.credit_check.output.credit_ref
                      credit.score ← steps.credit_check.output.credit_score  customer.id ← order.customer.id
                      customer.tier ← steps.customer_tier.output.tier    customer.discount_pct ← steps.customer_tier.output.discount_pct
                      approval.approved_by ← {{steps.manager_approval.output.approved_by | default:"auto-approved"}}
                      approval.comment ← {{steps.manager_approval.output.comment | default:""}}
                      items ← order.items                              ship_to ← order.shipping
config.headers        Idempotency-Key = {{meta.order_id}}       (a retry never creates a second shipment)
request.body          {"order_id":"SO-1001","reservation_id":"RSV-Y3G964L9","warehouse":"WH-EAST",
                       "credit":{"reference":"CRD-RZZ7M5PBDU","score":780},
                       "customer":{"id":"CUST-001","tier":"GOLD","discount_pct":10},
                       "approval":{"approved_by":"auto-approved","comment":""},
                       "items":[{"sku":"SKU-100","quantity":2,"unit_price":49.5}],
                       "ship_to":{"address":"1 Main St","city":"Springfield","country":"US"}}
response (201)        {"fulfillment_id":"FUL-8F3H7L4E","tracking_number":"1ZV6U8Y8KKDH8CJA","carrier":"UPS",
                       "estimated_delivery":"2026-12-25","status":"created","received":{…echo of the request…}}
missing_variables     ["steps.manager_approval.output.approved_by","steps.manager_approval.output.comment"]
output                {"fulfillment_id":"FUL-8F3H7L4E","tracking_number":"1ZV6U8Y8KKDH8CJA","carrier":"UPS","eta":"2026-12-25"}
```
Dotted keys (`credit.score`) build nested objects. `missing_variables` is informational: `manager_approval` didn't run on
this path, so the `default:` filter was used. That is how one stage serves both the auto-approved and the human-approved path.

**⑦ `notify_customer`: automatic / webhook.** **⑧ `mark_fulfilled`: set_status.**
```text
notify request.body   {"channel":"email","to":"buyer@cust-001.test","template":"order_shipped",
                       "data":{"order_id":"SO-1001","tracking_number":"1ZV6U8Y8KKDH8CJA","carrier":"UPS","eta":"2026-12-25"}}
notify response(202)  {"notification_id":"NTF-KYXK9LYA","status":"queued","channel":"email","to":"buyer@cust-001.test"}
mark_fulfilled        {"business_status":"FULFILLED","metadata":{"tracking_number":"1ZV6U8Y8KKDH8CJA","fulfillment_id":"FUL-8F3H7L4E"}}
                      → order.business_status = FULFILLED, the metadata is merged into order.metadata (visible in GET /orders/:id)
```

**Human path (`manager_approval`).** Here the step entry stores the task as `request` and the decision as `response`:
```json
"manager_approval": {
  "outcome": "approved",
  "request":  {"title": "Approve order SO-1004 for Globex Inc", "approver_roles": ["approver"], "timeout_action": "reject",
               "instructions": "Customer tier SILVER with credit score 655 (MEDIUM risk). …", "display": [ … ]},
  "response": {"decision": "approved", "approved": true, "comment": "Known customer, approved for Q4 campaign",
               "decided_by": "mary.manager", "decided_at": "2026-12-22T08:29:44Z"},
  "output":   {"approved_by": "mary.manager", "comment": "Known customer, approved for Q4 campaign"}
}
```

---

## 6. The mock services: your stand-ins for real services

All mocks honour the chaos controls `?fail_rate=0.5`, `?delay_ms=2000` and `?force_status=503` (or the headers
`X-Mock-Fail-Rate` / `X-Mock-Delay-Ms` / `X-Mock-Force-Status`). REST endpoints check `X-API-Key` when you send it
(the value is `{{vars.MOCK_API_KEY}}`).

### mock-rest (`{{vars.MOCK_REST_URL}}` = http://localhost:9001, schema `mock_rest`)

| Endpoint | Request | Response |
|---|---|---|
| `GET /api/inventory` | none | `{"data":[{"sku","name","on_hand","reserved","warehouse"}…]}` |
| `GET /api/inventory/{sku}` | none | `{"data":{"sku":"SKU-100","name":"Widget","available":499,"warehouse":"WH-EAST"}}`; **404** `{"error":"unknown sku"}` |
| `POST /api/inventory/check` | `{"order_id","items":[{"sku","quantity"}],"reserve":true}` | `{"order_id","available":bool,"warehouse","reservation_id"\|null,"items":[{"sku","known","in_stock","requested","available_qty"}],"checked_at"}`. It **reserves** stock when everything is available |
| `POST /api/inventory/release` | `{"reservation_id"}` | `{"reservation_id","status":"released"}`; 404 if unknown |
| `POST /api/fulfillment` | any JSON with `order_id` (422 without). Header `Idempotency-Key` | **201** `{"fulfillment_id","tracking_number","carrier","estimated_delivery","status":"created","received":{…}}`; a replayed key gives **200** with `"idempotent_replay":true` |
| `GET /api/fulfillment/{id}` | none | The stored fulfillment |
| `POST /api/notifications` | `{"channel","to","template","data":{…}}` | **202** `{"notification_id","status":"queued","channel","to"}` |
| `GET /api/notifications` | none | The last 50 notifications |
| `ANY /api/echo` | anything | `{"method","path","query","headers","body"}`, i.e. your request mirrored. Ideal for testing a body you built |
| `ANY /api/status/{code}` | none | Responds with that status code. Use it to test error routing |
| `POST /api/admin/restock` | none | Resets stock to the baseline (test helper) |

### mock-soap (`{{vars.MOCK_SOAP_URL}}` = http://localhost:9002, schema `mock_soap`, SOAP 1.1 and 1.2)

| Endpoint / operation | Request elements (namespace `http://pms.local/credit`) | Response (as JSON after conversion) |
|---|---|---|
| `POST /soap/credit`, SOAPAction `http://pms.local/credit/CheckCredit` | `CheckCreditRequest{CustomerId*, CustomerName, Amount, Currency}` | `CheckCreditResponse{ReferenceId, CustomerId, CreditScore, RiskLevel(LOW/MEDIUM/HIGH), Approved, CreditLimit, AvailableCredit, RequestedAmount{#text,@currency}, Reasons{Reason[]}, CheckedAt}`. Unknown customer: score 600, limit 5000. `CUST-666`: **SOAP Fault** |
| `POST /soap/erp`, `GetCustomerAccount` | `GetCustomerAccountRequest{CustomerId*}` | `GetCustomerAccountResponse{Account{@id, Status, PaymentTerms, OutstandingBalance, CreditLimit}}`; Fault for an unknown customer |
| `GET /soap/credit?wsdl` | none | WSDL |

`Approved` is `score >= 500 AND Amount <= AvailableCredit`.

### mock_lookup database (connection `mock_lookup`, read-only)

| Table | Columns |
|---|---|
| `customers` | `customer_id, name, tier, discount_pct, max_auto_approve_amount, account_manager, region, active` |
| `price_overrides` | `customer_id, sku, unit_price` |

The fake customers and SKUs are listed in [FIXTURES.md](FIXTURES.md#fake-customers-and-products).

---

## 7. Recipes: using responses from other services

### 7.1 Extract once, reuse everywhere
In the stage's **Outputs** tab, add `name ← expression`. The expression is relative to that stage's response:

| Expression | From response | Gives |
|---|---|---|
| `$.data.available` | `{"data":{"available":499}}` | `499` |
| `$.items[0].sku` / `items[0].sku` | array element | `"SKU-100"` |
| `$.items[?(@.in_stock == false)].sku` | JSONPath filter | `["SKU-300"]` (always a list) |
| `$.first.tier` | DB stage | `"GOLD"` |
| `$.CheckCreditResponse.RequestedAmount.@currency` | XML attribute | `"USD"` |
| `{{response.quotes \| length}}` | template over the response | `2` |
| `{{meta_response.status_code}}` | HTTP status **of this call** | `200`, `404` |
| `{{meta.reference}}` | order meta (not the HTTP meta!) | `"ORD-…"` |

The *default value* is used when the path is missing or null. It is JSON: `"STANDARD"`, `0`, `[]`. In the UI, click a field in
*Pick from a sample response* to create the extractor for it. Later stages then use `steps.<key>.output.<name>`.

### 7.2 Put a value into the next request
| You write | Result |
|---|---|
| `"{{steps.credit.output.score}}"` (whole JSON value) | `780`, keeping the **native type** (number, object, array) |
| `"Score {{steps.credit.output.score}}"` (inside text) | `"Score 780"` (a string) |
| `<cr:Amount>{{order.amount}}</cr:Amount>` | XML-escaped value |
| `WHERE id = {{order.customer.id}}` | bound SQL parameter `$1` |
| `{{steps.x.output.tier \| default:"STANDARD"}}` | fallback when that stage didn't run or returned nothing |
| `{{vars.MOCK_REST_URL}}/api/inventory/{{order.sku \| urlencode}}` | URL with a safe path segment |

Filters: `default json string number int bool upper lower trim urlencode base64 base64decode length join first last xml`.
For lists: `where pluck sum min max unique flatten compact keys values`; comparisons: `eq ne gt gte lt lte contains not` (TECHNICAL.md §5).

### 7.3 Pass a whole object from one service to another
`"{{steps.build_quote.output}}"` as a whole JSON value inserts the entire object (see §8, `send_quote`). Use
`body_mode: mapping` instead when you want to pick fields from several stages into a new shape, like `fulfill_order` in §5.1.

### 7.3b Build an array from rows or a response list
Say a database stage `load_lines` returned `rows: [{sku, qty, status}, …]` and the next REST call wants
`{"items": [{"code": …, "quantity": …}]}` with only active lines. In the REST stage's JSON body:

```json
{
  "order_id": "{{order.id}}",
  "items": {
    "$map": "steps.load_lines.response.rows", "$as": "row",
    "$where": "{{row.status | eq:\"ACTIVE\"}}",
    "$to": { "code": "{{row.sku}}", "quantity": "{{row.qty | int}}" }
  },
  "total_qty": "{{steps.load_lines.response.rows | where:\"status=ACTIVE\" | pluck:qty | sum}}"
}
```

You don't have to type this: click **Build list** under the body, pick the list, then click the fields you want, rename them and
add a filter. The dialog shows the result against the sample data. For SOAP, repeat XML with
`{{#each steps.load_lines.response.rows as row}}<Line code="{{row.sku}}"/>{{/each}}`. Details: TECHNICAL.md §5, "Building lists from lists".

A working example of all of this is the seeded **List Building (demo)** workflow (`list_building`, scenarios `lb-quoted` and
`lb-nothing-to-quote` in [FIXTURES.md](FIXTURES.md)). Open it in the builder and click a stage to see each technique.

### 7.4 Reshape or combine first (map stage)
An *automatic → map* stage builds a new object from many sources, such as `build_quote` in §8. Its output then has one clean
contract for the downstream services, and the same object can go to a REST body, an approval display and set_status metadata.

### 7.5 Decide on what services returned
Decision rules compare a path with a value, or **two paths** with `right_type: path`:
`steps.stock.output.available gte order.quantity`. The full trace (left and right values) is stored, so
"why did it go this way?" is answered in the inspector.

### 7.6 Show it to a human
An approval stage's `title`, `instructions` and `display_fields` are templates over the context, so approvers see the other
services' data. The decision becomes `steps.<approval>.output` for later stages (`approved_by ← $.decided_by`).

### 7.7 Route on errors instead of failing
| Situation | Configure | Then route on |
|---|---|---|
| The service answers 4xx for a business reason (unknown SKU) | REST `continue_on_error: true` | `failure` → your stage. The response body and `meta_response.status_code` are still extracted |
| 404 is a normal answer | `success_codes: "2xx,404"` | `success` |
| SOAP Fault, or REST still failing after retries | a `failure` transition | `failure`; `steps.<key>.error` holds e.g. `SOAP fault: customer CUST-666 is blacklisted` |
| The query found no rows | nothing to configure: the DB stage returns `empty` | `empty`, or `*` to continue with defaults |
| Transient outage | the stage's *Reliability* tab: retries with exponential backoff | network errors, timeouts, 5xx, 408 and 429 are retried. SOAP Faults and 4xx are not (unless `retry_all_errors`) |

### 7.8 Keep calls safe to repeat
Send `Idempotency-Key: {{meta.order_id}}` (or something like `{{meta.reference}}-{{order.order_id}}`) to services that support it, as
`fulfill_order` does. Retries and replays then never duplicate side effects.

### 7.9 Undo on cancel (compensation)
*Builder → Settings → Compensation stage* (`settings.compensation_stage_key`) runs when someone cancels with `compensate: true`.
It can use outputs from before the cancel, e.g. `release_inventory` posts `{"reservation_id": "{{steps.check_inventory.output.reservation_id}}"}`.

### 7.10 Test a stage against a sample response before any service exists
```bash
curl -s http://localhost:8080/api/v1/stages/test -H 'Content-Type: application/json' -d '{
  "mode": "resolve",
  "stage": {"key": "quote", "name": "Quote", "type": "rest",
            "config": {"method": "GET", "url": "https://carrier.example/quote"},
            "outputs": [{"name": "price", "expression": "$.quotes[0].price"},
                        {"name": "cheapest", "expression": "$.quotes[?(@.price < 10)].carrier"},
                        {"name": "http_status", "expression": "{{meta_response.status_code}}"},
                        {"name": "currency", "expression": "$.currency", "default_value": "USD"}]},
  "mock_response": {"quotes": [{"carrier": "UPS", "price": 12.5}, {"carrier": "DHL", "price": 8.9}]},
  "context": {"order": {}}
}'
# → "output": {"price": 12.5, "cheapest": ["DHL"], "http_status": 200, "currency": "USD"}
```
Without `mock_response`, `resolve` shows the request it *would* send, plus `missing_variables` for every path it couldn't fill.
`"mode": "execute"` calls the service for real. Pass `version_id` to use a workflow's sample payload as `order`.

---

## 8. Tutorial: build "Quote & Promise" on the mocks

**Goal.** A quote request comes in. The workflow asks the **warehouse** (REST) for stock, the **customer DB** for the tier, and
the **credit bureau** (SOAP) for approval. It decides promise / backorder / decline from all three, builds a quote object,
**sends** it to a downstream service, notifies the customer, and handles unknown SKUs and SOAP faults gracefully.

```mermaid
flowchart LR
  stock["stock<br/>REST GET /api/inventory/{sku}"] -->|success| customer["customer<br/>DB mock_lookup"]
  stock -->|failure| unknown_sku["unknown_sku<br/>set_status UNKNOWN_SKU"]
  customer -->|"* (success or empty)"| credit["credit<br/>SOAP CheckCredit"]
  credit -->|success| decide{"decide"}
  credit -->|failure| credit_unavailable["credit_unavailable<br/>set_status"]
  decide -->|promise| build_quote["build_quote<br/>map"]
  decide -->|backorder| build_quote
  decide -->|decline| declined["declined<br/>set_status DECLINED"]
  build_quote --> send_quote["send_quote<br/>REST POST /api/echo"] --> notify["notify<br/>webhook"] -->|*| quoted["quoted<br/>QUOTED_PROMISE / QUOTED_BACKORDER"]
```

### 8.1 The fast way: import it
*UI → Workflows → Import*, and pick `docs/examples/quote_and_promise.workflow.json`. Open it, check it, then click *Publish*. Or with curl:

```bash
curl -s http://localhost:8080/api/v1/workflows/import -H 'Content-Type: application/json' \
  --data @docs/examples/quote_and_promise.workflow.json          # → {"workflow":{…},"version":{"id":"<VID>",…},"issues":[]}
curl -s -X POST http://localhost:8080/api/v1/versions/<VID>/publish
```

### 8.2 The learning way: build it in the builder
Create the workflow (*Workflows → New*, key `quote_and_promise`). Under *Settings*, set the sample payload and the required fields:

```json
{"quote_id": "Q-1001", "customer": {"id": "CUST-001", "name": "Acme Corp", "email": "buyer@acme.test"},
 "sku": "SKU-100", "quantity": 5, "unit_price": 45, "amount": 225, "currency": "USD"}
```
Required fields: `quote_id, customer.id, sku, quantity, amount`.

Then add the stages. After each one, open its **Test** tab and click *Resolve*, then *Execute live*. Use *Use response as sample* so the
variable picker of later stages knows its fields.

| # | Stage (key · type) | Configuration | Outputs (extractors) |
|---|---|---|---|
| 1 | `stock` · REST | GET `{{vars.MOCK_REST_URL}}/api/inventory/{{order.sku \| urlencode}}`; auth api_key `X-API-Key`=`{{vars.MOCK_API_KEY}}`; **continue on error** on; retries 2 | `available ← $.data.available`, `warehouse ← $.data.warehouse`, `product ← $.data.name`, `http_status ← {{meta_response.status_code}}` |
| 2 | `customer` · Database | connection `mock_lookup`, query: `SELECT tier, discount_pct, account_manager FROM customers WHERE customer_id = {{order.customer.id}} AND active` | `tier ← $.first.tier` (default `"STANDARD"`), `discount_pct ← $.first.discount_pct` (default `0`), `account_manager ← $.first.account_manager` (default `""`) |
| 3 | `credit` · SOAP | endpoint `{{vars.MOCK_SOAP_URL}}/soap/credit`, action `http://pms.local/credit/CheckCredit`, envelope with `<cr:CustomerId>{{order.customer.id}}</cr:CustomerId><cr:Amount>{{order.amount}}</cr:Amount><cr:Currency>{{order.currency \| default:"USD"}}</cr:Currency>`; retries 2 | `score ← $.CheckCreditResponse.CreditScore`, `approved ← …Approved`, `risk ← …RiskLevel`, `ref ← …ReferenceId`, `currency ← $.CheckCreditResponse.RequestedAmount.@currency` |
| 4 | `decide` · Decision | branch `promise` (AND): `steps.stock.output.available gte order.quantity` (*right is a path*) and `steps.credit.output.approved is_true`; branch `backorder`: `steps.credit.output.approved is_true`; default `decline` | none |
| 5 | `build_quote` · Automatic/map | `quote_id ← order.quote_id`, `customer.id ← order.customer.id`, `customer.tier ← steps.customer.output.tier`, `product ← steps.stock.output.product`, `quantity ← order.quantity`, `unit_price ← order.unit_price`, `discount_pct ← steps.customer.output.discount_pct`, `ship_from ← steps.stock.output.warehouse`, `credit_ref ← steps.credit.output.ref`, `promise ← steps.decide.outcome`, `issued_at ← {{fn.now}}` | (the map result *is* the output) |
| 6 | `send_quote` · REST | POST `{{vars.MOCK_REST_URL}}/api/echo`, header `X-Correlation-Id={{meta.reference}}`, JSON body `{"quote": "{{steps.build_quote.output}}", "note": "Quote {{order.quote_id}} for {{order.customer.name}}"}` | `accepted_quote_id ← $.body.quote.quote_id`, `http_status ← {{meta_response.status_code}}` |
| 7 | `notify` · Automatic/webhook | POST `{{vars.MOCK_REST_URL}}/api/notifications`, body `{"channel":"email","to":"{{order.customer.email}}","template":"quote_ready","data":{"quote_id":"{{order.quote_id}}","promise":"{{steps.decide.outcome}}","product":"{{steps.stock.output.product}}"}}` | `notification_id ← $.notification_id` |
| 8 | `quoted` · Automatic/set_status | business status `QUOTED_{{steps.decide.outcome \| upper}}`; metadata `credit_ref ← steps.credit.output.ref`, `notification_id ← steps.notify.output.notification_id` | none |
| 9 | `declined` · set_status | `DECLINED`; metadata `reason ← credit score {{steps.credit.output.score}} ({{steps.credit.output.risk}} risk)` | none |
| 10 | `unknown_sku` · set_status | `UNKNOWN_SKU`; metadata `http_status ← steps.stock.output.http_status`, `error ← steps.stock.response.error` | none |
| 11 | `credit_unavailable` · set_status | `CREDIT_UNAVAILABLE`; metadata `error ← steps.credit.error` | none |

Transitions (drag from a stage's handle and pick the trigger): `stock→customer success`, `stock→unknown_sku failure`,
`customer→credit *`, `credit→decide success`, `credit→credit_unavailable failure`, `decide→build_quote promise`,
`decide→build_quote backorder`, `decide→declined decline`, `build_quote→send_quote success`, `send_quote→notify success`,
`notify→quoted *`. Set `stock` as the start stage, then **Validate** and **Publish**.

### 8.3 Run it: six orders, six paths (verified)

```bash
curl -s http://localhost:8080/api/v1/orders/initiate -H 'Content-Type: application/json' -d '{
  "workflow_key": "quote_and_promise", "idempotency_key": "Q-A",
  "payload": {"quote_id": "Q-A", "customer": {"id": "CUST-001", "name": "Acme Corp", "email": "buyer@acme.test"},
              "sku": "SKU-100", "quantity": 5, "unit_price": 45, "amount": 225, "currency": "USD"}}'
```

| Payload change | Path (stage:outcome) | Final |
|---|---|---|
| CUST-001, SKU-100, qty 5, amount 225 | stock:success › customer:success › credit:success › decide:**promise** › build_quote › send_quote › notify › quoted | QUOTED_PROMISE |
| CUST-001, **SKU-200 qty 500**, amount 22500 | … decide:**backorder** (20 available < 500) › … › quoted | QUOTED_BACKORDER |
| **CUST-003** (score 420) | … credit:success › decide:**decline** › declined | DECLINED, `reason: "credit score 420 (HIGH risk)"` |
| **SKU-999** | stock:**failure** (404, continue_on_error) › unknown_sku | UNKNOWN_SKU, `http_status: 404, error: "unknown sku"` |
| **CUST-666** | stock › customer:**empty** › credit:**failure** (SOAP Fault) › credit_unavailable | CREDIT_UNAVAILABLE, `error: "SOAP fault: customer CUST-666 is blacklisted"` |
| **CUST-999** (not in DB) | customer:**empty** → tier defaults to STANDARD › credit (neutral 600) › promise › … | QUOTED_PROMISE |

Every path in this table ends `COMPLETED`, because every outcome is routed: none of them fails the order.

What the happy path produced:

```text
stock        request  GET http://localhost:9001/api/inventory/SKU-100   (X-API-Key masked)
             response {"data":{"sku":"SKU-100","name":"Widget","available":499,"warehouse":"WH-EAST"}}
             output   {"available":499,"warehouse":"WH-EAST","product":"Widget","http_status":200}
customer     request  {"sql":"SELECT tier, discount_pct, account_manager FROM customers WHERE customer_id = $1 AND active","params":["CUST-001"]}
             output   {"tier":"GOLD","discount_pct":10,"account_manager":"alice.manager"}
credit       output   {"score":780,"approved":true,"risk":"LOW","ref":"CRD-GBSXNJ9428","currency":"USD"}
decide       response {"branch":"promise","matched":true}
build_quote  output   {"quote_id":"Q-A","customer":{"id":"CUST-001","tier":"GOLD"},"product":"Widget","quantity":5,"unit_price":45,
                       "discount_pct":10,"ship_from":"WH-EAST","credit_ref":"CRD-GBSXNJ9428","promise":"promise","issued_at":"…"}
send_quote   request.body {"quote":{…the whole build_quote output…},"note":"Quote Q-A for Acme Corp"}
             response {"method":"POST","path":"/api/echo","headers":{…},"body":{"quote":{…},"note":"…"}}
             output   {"accepted_quote_id":"Q-A","http_status":200}
notify       request.body {"channel":"email","to":"buyer@acme.test","template":"quote_ready","data":{"quote_id":"Q-A","promise":"promise","product":"Widget"}}
             output   {"notification_id":"NTF-U8JZE68H"}
quoted       {"business_status":"QUOTED_PROMISE","metadata":{"credit_ref":"CRD-GBSXNJ9428","notification_id":"NTF-U8JZE68H"}}
```

**To make it real**, replace `{{vars.MOCK_REST_URL}}/api/echo` with your quoting service's URL (put the base URL in a
variable), update the extractors to that service's response, and keep everything else unchanged.

---

## 9. From one order to another: chaining workflows

A REST stage can start **another workflow** by calling the same initiate API. The child's ids come back as outputs:

```jsonc
// stage "start_restock" (rest) in the parent workflow
{
  "method": "POST",
  "url": "http://localhost:8080/api/v1/orders/initiate",       // Docker: http://backend:8080 — better: a variable
  "body_mode": "json",
  "headers": [{"key": "X-Dev-User", "value": "pms-chain"}, {"key": "X-Dev-Roles", "value": "api_client"}],
  // with Keycloak, use "auth": {"type": "bearer", "token": "{{vars.PMS_API_TOKEN}}"} instead of the X-Dev headers
  "body": "{\"workflow_key\": \"inventory_restock\", \"idempotency_key\": \"restock-for-{{meta.reference}}\", \"external_ref\": \"{{meta.reference}}\", \"payload\": {\"sku\": \"{{order.items[0].sku}}\", \"min_level\": 50, \"requested_by\": \"{{meta.workflow_key}}\"}}"
}
// outputs: child_order_id ← $.order_id, child_reference ← $.reference
```

A real execution returned `202` with `{"order_id":"5844770b-…","reference":"ORD-20261222-UMKVNL","status":"PENDING",…}`,
and the child order completed `STOCK_OK`. Because the idempotency key comes from the parent reference, retrying the parent
never starts a second child. The child's `external_ref` points back to the parent.

**Waiting for the child's result** is a pattern you can build. It is not part of the seeded workflows. Use a `delay` stage
(e.g. 10s), then a REST GET on `/api/v1/orders/{{steps.start_restock.output.child_order_id}}?include_context=false`, extracting
`child_status ← $.order.status` and `child_result ← $.order.business_status`. A decision then routes `COMPLETED` onwards,
`FAILED` to an error stage, and anything else back to the delay. Loops are allowed. The workflow's `max_steps` (default 500)
caps how long the loop can spin.

---

## 10. Checklist and common surprises

* **Whole-value placeholders in JSON bodies keep their type.** `"items": "{{order.items}}"` inserts the array, not a string.
  The unquoted form `"items": {{order.items}}` works too, but the quoted form keeps the body valid JSON while you edit it.
* **`meta` vs `meta_response`.** In extractors, `meta.*` is the *order* (`meta.reference`). The call's status, headers and
  duration are under `meta_response.*`. In later stages, use `steps.<key>.meta.status_code`.
* **Defaults are JSON values.** In a workflow file or API call, a string default is `"default_value": "STANDARD"` and a number is `"default_value": 0`.
* **SOAP numbers are typed.** `<CreditScore>780</CreditScore>` becomes `780`, `<Approved>true</Approved>` becomes `true`. Strings with leading zeros stay strings.
* **Repeated XML elements become arrays, a single one stays an object.** Use `[*]` paths if a service sometimes returns one element.
* **`missing_variables`** on an execution lists every path that resolved to nothing. Check it first when a request looks wrong.
* **Extractors also run on failed REST/SOAP calls**, so you can route on and record error bodies.
* **Variables are not stored in orders**, and secret variables are masked in stored requests. Change a URL in *Settings → Variables*
  and the next stage execution uses it.
* **Published versions never change.** Edit by creating a new draft version. Running orders keep the version they started with.
* **Retry with `payload_overrides`** fixes a bad payload in place. The override is visible in `order.*` from then on.
* **Exercise it all:** `./scripts/fixtures.sh run` drives 20 such flows with fake users and checks their exact paths ([FIXTURES.md](FIXTURES.md)).
