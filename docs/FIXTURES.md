# Fixtures: fake users, fake customers, end-to-end flows

Everything here runs **through the public HTTP API** against a running stack, exactly as the storefront, an operator or an
approver would. Use it to explore the system, to have demo data, and as a regression check after you change the code.

| | |
|---|---|
| CLI | `pms-back/cmd/fixtures` (wrapper: `./scripts/fixtures.sh`) |
| Fake users | `pms-back/cmd/fixtures/data/personas.json` (also in `keycloak/realm-export.json`) |
| Flows | `pms-back/cmd/fixtures/data/scenarios.json` |
| Fake customers / stock | mocks: `mock_lookup.customers` (`internal/seed/mock_lookup.sql`), `mock_soap.credit_profiles`, `mock_rest.inventory` |
| Demo workflows | `pms-back/internal/seed/` (`seed.go`, `workflows.go`), installed by `POST /api/v1/admin/seed` |

## Commands

The stack must be running (`./scripts/dev.sh`, or Docker).

```bash
./scripts/dev.sh --seed                 # start + seed once (later starts: plain ./scripts/dev.sh, nothing is re-seeded)

./scripts/fixtures.sh personas          # who is who
./scripts/fixtures.sh list              # all scenarios
./scripts/fixtures.sh seed              # demo workflows + one order per scenario, stable keys seed-<name>
./scripts/fixtures.sh run               # NEW orders for every scenario (except tag inbox), asserted; exit 1 on failure
./scripts/fixtures.sh run -tag happy    # only the fully successful paths
./scripts/fixtures.sh run fo-auto-gold clr-finance-approved   # by name
./scripts/fixtures.sh run -v            # also print every HTTP call (who called what)
```

* **Seeding happens only when you ask.** `SEED_DEMO` defaults to `false`; the server no longer seeds on start. `seed` is
  idempotent: workflows are matched by key, orders by idempotency key `seed-<name>`; existing ones are reported as `kept`.
* **Both `seed` and `run` install missing demo workflows and channels first** (`POST /admin/seed`; existing ones are untouched).
* **`run` is repeatable.** Each run uses keys `test-<name>-<timestamp>` and tags the orders with `metadata.fixture` / `metadata.fixture_run`.
* **Stock.** Both `seed` and `run` first call the mock's `POST /api/admin/restock`, which resets warehouse stock to the
  baseline, so repeated runs can't drain it. Pass `-restock=false` to skip that step.
* **Docker stack:** same commands from the host (needs Go). Add `-ui http://localhost:3000` so the printed links point to the Docker UI.
* Output ends with a table: result, order reference, final status, duration and a UI link for each order.

## Fake users (personas)

| Username | Roles | Keycloak password | Plays |
|---|---|---|---|
| `wendy.admin` | workflow_admin, approver, operator | wendy123 | Workflow designer; runs the seed |
| `olivia.ops` | operator | olivia123 | Operations: retries (with payload fixes), cancels, skips |
| `mary.manager` | approver | mary123 | Sales manager: decides manual-review orders |
| `frank.finance` | approver | frank123 | Finance: decides credit-limit requests |
| `pete.planner` | operator | pete123 | Inventory planner: starts restock checks |
| `storefront` | api_client | client `pms-api` / `pms-api-secret` | External shop system calling `/orders/initiate` |

* **Auth disabled** (`KEYCLOAK_ENABLED=false`): the CLI sends `X-Dev-User` / `X-Dev-Roles`, so `decided_by`, `actor` and the
  audit trail show the persona. Do the same with curl: `-H 'X-Dev-User: mary.manager' -H 'X-Dev-Roles: approver'`.
* **Keycloak:** the CLI logs in as each persona (password grant through client `pms-portal`, override with `FIXTURES_USER_CLIENT`; `pms-ui` only admits admins, or client_credentials for `storefront`).
  You can log in to the UI as any of them. The original `admin` / `approver` / `operator` users still exist.
  A **new** Keycloak volume imports them from the realm file. An existing volume does not, so run
  `./scripts/keycloak-sync-personas.sh` once while Keycloak is up. It is safe to re-run.

## Fake customers and products

| Customer | Tier (lookup DB) | Auto-approve limit | Credit score (SOAP) | Notes |
|---|---|---|---|---|
| CUST-001 Acme Corp | GOLD | 5000 | 780 | the default happy customer |
| CUST-002 Globex Inc | SILVER | 1000 | 655 | always manual review |
| CUST-003 Initech LLC | BRONZE | 0 | 420 | bad credit → rejected / denied |
| CUST-004 Umbrella Group | PLATINUM | 20000 | 820 | big auto-approvals, auto limit raise |
| CUST-005 Northwind Traders | GOLD | 3000 | 760 | second happy customer |
| CUST-006 Contoso Ltd | SILVER | 1500 | 700 | finance review (approved in fixtures) |
| CUST-007 Fabrikam Inc | BRONZE | 0 | 610 | finance review (rejected in fixtures) |
| CUST-008 Tailspin Toys | GOLD but **inactive** | — | 690 | tier lookup returns no row → STANDARD → manual review |
| CUST-666 | — | — | blacklisted | SOAP Fault → FAILED |
| CUST-999 | unknown | — | neutral | DB outcome `empty` |

| SKU | Stock (baseline) | |
|---|---|---|
| SKU-100 Widget | 500 | default |
| SKU-200 Gadget Pro | 20 | below restock minimum |
| SKU-300 Discontinued Gizmo | 0 | out of stock → rejected |
| SKU-400 Bulk Bolt Pack | 10000 | bulk |

## The demo workflows

| Key | Shows | Stages (type) |
|---|---|---|
| `order_fulfillment` | The full feature set: REST, SOAP→JSON, DB lookup, decision rules, human approval, webhook, business status, compensation | order_received (map) → check_inventory (REST) → credit_check (SOAP) → customer_tier (DB) → risk_decision (decision) → manager_approval (approval) → fulfill_order (REST) → notify_customer (webhook) → mark_fulfilled / order_rejected (set status); compensation: release_inventory (REST) |
| `credit_limit_review` | Two chained SOAP calls, XML attributes, a path-vs-value rule, an approval with **1h timeout → reject**, a REST body built from a **KV mapping** | erp_account (SOAP) → bureau_score (SOAP) → evaluate (decision) → finance_review (approval) → update_erp (REST) → notify → limit_raised / limit_denied |
| `inventory_restock` | REST GET with a templated path, a rule comparing two context values, a **map** stage that builds an object, a **delay** (order shows WAITING), passing a whole object into a JSON body, **log** | stock_level (REST GET) → needs_restock (decision) → build_po (map) → supplier_wait (delay 5s) → send_po (REST) → log_po (log) → restock_ordered / stock_ok |
| `resilience_demo` | **Retries with exponential backoff**, a **failure transition** to a fallback, a DB query routed on the **`empty`** outcome | lookup_customer (DB) →(empty)→ unknown_customer (log) → flaky_call (REST, 4 retries) →(failure)→ fallback (map) → degraded; success → healthy |
| `guarded_payment` | **Stage controls**: a capture stage that is **not retryable and not skippable**, `{{meta.channel}}` in a request body | capture_payment (REST; `simulate_status` picks the mock's answer) → send_receipt (REST, skippable, 2 retries) → paid (set_status PAID) |
| `list_building` | **Building lists from lists**: `$map` with `$where`/`$to` over a REST list and DB rows, `loop.number`/`loop.first`, a nested list per row, `{{#each}}` in an XML and a text body, list filters (`pluck`, `unique`, `sum`, `where`, `join`) | catalog (REST list) → region_customers (DB rows; `empty` is fine) → shape (map) → has_lines (decision) → send_quote (REST JSON) → send_xml (REST raw XML) → summary_log (log) → quoted; no lines left → empty_quote |

**Demo channels** (created by `seed`; see [OPERATIONS.md](OPERATIONS.md#3-channels)): `api` (default) and `web` (UI) from the migration, plus `mobile`,
`partner` (order_fulfillment and credit_limit_review only), `batch` (inventory_restock only) and `legacy_pos` (disabled).
Scenarios without a `channel` use the default `api`.

## The scenarios

`happy` = **fully successful** path. `inbox` = deliberately left waiting for you in *Approvals* (seed only).

| Name | Workflow | Tags | Expected | What happens |
|---|---|---|---|---|
| `fo-auto-gold` | order_fulfillment | happy | COMPLETED / FULFILLED | GOLD customer within auto-approve limit → straight through → FULFILLED |
| `fo-auto-platinum` | order_fulfillment | happy | COMPLETED / FULFILLED | PLATINUM customer, bulk order → straight through → FULFILLED |
| `fo-auto-northwind` | order_fulfillment | happy | COMPLETED / FULFILLED | New GOLD customer Northwind (score 760, limit 3000) → FULFILLED |
| `fo-manager-approved` | order_fulfillment | happy, human | COMPLETED / FULFILLED | SILVER customer over limit → manual review → Mary approves → FULFILLED |
| `fo-inactive-customer-approved` | order_fulfillment | happy, human | COMPLETED / FULFILLED | Deactivated customer (tier lookup returns no row → STANDARD) → Mary approves → FULFILLED |
| `fo-recovered-by-retry` | order_fulfillment | happy, failure | COMPLETED / FULFILLED | Credit bureau SOAP Fault → FAILED → Olivia retries with the corrected customer id → FULFILLED |
| `fo-manager-rejected` | order_fulfillment | rejection, human | COMPLETED / REJECTED | Manual review → Mary rejects → REJECTED |
| `fo-bad-credit` | order_fulfillment | rejection | COMPLETED / REJECTED | Credit score 420 → automatic reject → REJECTED |
| `fo-out-of-stock` | order_fulfillment | rejection | COMPLETED / REJECTED | SKU-300 has no stock → automatic reject → REJECTED |
| `fo-soap-fault` | order_fulfillment | failure | FAILED | Blacklisted customer → SOAP Fault after retries → FAILED (try Retry in the UI) |
| `fo-cancelled-compensated` | order_fulfillment | human | CANCELLED | Cancelled by Olivia while waiting for approval → compensation releases the stock reservation |
| `fo-waiting-for-you` | order_fulfillment | inbox | WAITING_APPROVAL | Manual review left open — decide it yourself in Approvals |
| `clr-auto-raise` | credit_limit_review | happy | COMPLETED / LIMIT_RAISED | Score 820, request ≤ 25000 → auto increase → LIMIT_RAISED |
| `clr-finance-approved` | credit_limit_review | happy, human | COMPLETED / LIMIT_RAISED | Score 700 → finance review → Frank approves → LIMIT_RAISED |
| `clr-finance-rejected` | credit_limit_review | rejection, human | COMPLETED / LIMIT_DENIED | Score 610 → finance review → Frank rejects → LIMIT_DENIED |
| `clr-auto-denied` | credit_limit_review | rejection | COMPLETED / LIMIT_DENIED | Score 420 → automatic deny → LIMIT_DENIED |
| `clr-waiting-for-you` | credit_limit_review | inbox | WAITING_APPROVAL | Finance review left open — decide it yourself in Approvals |
| `rs-restock-ordered` | inventory_restock | happy | COMPLETED / RESTOCK_ORDERED | SKU-200 below minimum → build PO → wait 5s → send to supplier → RESTOCK_ORDERED |
| `rs-stock-ok` | inventory_restock | happy | COMPLETED / STOCK_OK | Plenty of SKU-400 → nothing to do → STOCK_OK |
| `res-healthy` | resilience_demo | happy, resilience | COMPLETED / UPSTREAM_OK | Upstream healthy (fail_rate 0) → UPSTREAM_OK first time |
| `res-flaky-retries` | resilience_demo | resilience | COMPLETED / UPSTREAM_OK or DEGRADED | 50% upstream failures → retries with backoff → usually UPSTREAM_OK (random) |
| `res-fallback-degraded` | resilience_demo | resilience | COMPLETED / DEGRADED | Unknown customer (empty DB result) + upstream always down → fallback → DEGRADED |
| `gp-paid-mobile` | guarded_payment | happy, channels, operator-controls | COMPLETED / PAID | Mobile app pays 120 EUR → capture → receipt → PAID |
| `gp-capture-locked` | guarded_payment | failure, operator-controls | FAILED | Provider 503 → no automatic retry (stage not retryable) → FAILED; Olivia's retry and skip are both refused with 409 |
| `ch-partner-order` | order_fulfillment | happy, channels, idempotency | COMPLETED / FULFILLED | Partner places a GOLD order; re-sending the same key returns the same order |
| `ch-partner-not-allowed` | inventory_restock | channels, rejection | rejected 422 | Partner channel is not allowed to start inventory_restock |
| `ch-disabled` | resilience_demo | channels, rejection | rejected 422 | Disabled channel `legacy_pos` |
| `ch-unknown` | resilience_demo | channels, rejection | rejected 422 | Unknown channel `fax` |
| `idem-key-reused` | resilience_demo | idempotency, resilience | COMPLETED / UPSTREAM_OK | Same idempotency key re-sent with a different payload → 422; the first order still completes |
| `lb-quoted` | list_building | happy, mapping | COMPLETED / QUOTED | Catalog list + NA customer rows → zero-quantity line dropped and lines renumbered, low-stock reorder list, one notify entry per customer with the lines nested, XML via `#each` → QUOTED |
| `lb-nothing-to-quote` | list_building | mapping | COMPLETED / EMPTY_QUOTE | Unknown region (DB `empty`) and only zero quantities → `$where` drops every line → EMPTY_QUOTE |
| `ops-idempotent-retry` | order_fulfillment | happy, failure, idempotency | COMPLETED / FULFILLED | SOAP fault → FAILED → the retry is sent twice with one `Idempotency-Key` → executed once, the second answer is a replay |

`res-flaky-retries` is random by design. It accepts UPSTREAM_OK or DEGRADED, and every other scenario is deterministic.

## Add or change a scenario

Edit `pms-back/cmd/fixtures/data/scenarios.json`. There is no Go change and no rebuild for `go run`.

```jsonc
{
  "name": "fo-my-case",                    // unique; becomes the key seed-fo-my-case / test-fo-my-case-<ts>
  "workflow": "order_fulfillment",
  "title": "What a reader should expect",
  "tags": ["happy", "human"],
  "actor": "storefront",                   // persona that calls /orders/initiate
  "channel": "mobile",                     // optional order channel (default: the server's DEFAULT_CHANNEL)
  "payload": { "...": "order payload" },
  "replay": {},                            // optional: re-send initiate with the same key → must return the same order;
                                           //   {"payload": {...}, "status": 422} → a different payload must be refused
  "steps": [                               // optional human/ops actions, in order
    { "when": "WAITING_APPROVAL", "do": "approve", "as": "mary.manager", "body": { "comment": "ok" } },
    { "when": "FAILED", "do": "skip", "as": "olivia.ops", "expect_error": 409 },   // the action must be refused
    { "when": "FAILED", "do": "retry", "as": "olivia.ops", "repeat": true }         // sent twice with one Idempotency-Key
  ],
  "expect": {
    "status": "COMPLETED",
    "business_status": "FULFILLED",         // or a list of acceptable values
    "path": ["order_received", "..."]       // optional: executed stage keys; retries collapsed
    // or, for a request that must be refused: "rejected": 422, "error_contains": "disabled"
  },
  "timeout_s": 90                           // optional, default 90
}
```

* The available `do` actions are `approve` and `reject` (on the order's pending task), `cancel`, `retry`, `skip` and `resume`. The `body` is sent as-is to the matching endpoint; see Swagger.
* New personas go in `personas.json`. If they must log in through Keycloak, also add them to `keycloak/realm-export.json`, or run the sync script.
* A new fake customer needs a row in `internal/seed/mock_lookup.sql` (applied by `seed`) and in the `credit_profiles`
  bootstrap of `mock-services/cmd/mock-soap/main.go` (applied when the mock starts).
* When you change engine behaviour, run `./scripts/fixtures.sh run` before and after. A changed `path` or status shows up as a `FAIL` with the actual path printed.

## Follow it in the database

```sql
-- every fixture order and where it ended (seed-* from `seed`, test-* from `run`)
SELECT external_ref, workflow_key, status, business_status, current_stage_key, error
FROM pms.orders WHERE metadata ? 'fixture' OR external_ref LIKE 'seed-%' ORDER BY created_at DESC;

-- the last `run`: one row per scenario
SELECT metadata->>'fixture' AS scenario, status, business_status
FROM pms.orders WHERE metadata->>'fixture_run' = (SELECT max(metadata->>'fixture_run') FROM pms.orders) ORDER BY 1;

-- one row per stage attempt: the execution log behind the UI tracker
SELECT o.external_ref, e.stage_key, e.attempt, e.status, e.outcome, e.duration_ms, e.is_compensation, e.error
FROM pms.stage_executions e JOIN pms.orders o ON o.id = e.order_id
WHERE o.external_ref = 'seed-res-fallback-degraded' ORDER BY e.started_at;

-- what was actually sent and received by one stage (after templating; secrets masked)
SELECT e.resolved_request, e.raw_response -> 'body' AS response, e.output
FROM pms.stage_executions e JOIN pms.orders o ON o.id = e.order_id
WHERE o.external_ref = 'seed-fo-auto-gold' AND e.stage_key = 'credit_check';

-- the context later stages read from: steps.<stage>.output.*
SELECT jsonb_pretty(context -> 'steps' -> 'credit_check' -> 'output') FROM pms.orders WHERE external_ref = 'seed-fo-auto-gold';

-- audit trail
SELECT ev.created_at, ev.type, ev.stage_key, ev.message, ev.actor
FROM pms.order_events ev JOIN pms.orders o ON o.id = ev.order_id
WHERE o.external_ref = 'seed-fo-cancelled-compensated' ORDER BY ev.created_at;

-- human tasks
SELECT o.external_ref, t.title, t.status, t.approver_roles, t.decided_by, t.comment, t.due_at
FROM pms.approval_tasks t JOIN pms.orders o ON o.id = t.order_id ORDER BY t.created_at;

-- the workflow definitions themselves (what the builder edits)
SELECT w.key, v.version, v.status, s.key AS stage, s.type, s.config
FROM pms.workflows w JOIN pms.workflow_versions v ON v.workflow_id = w.id JOIN pms.stages s ON s.version_id = v.id
WHERE w.key = 'inventory_restock';

-- side effects in the mock systems
SELECT * FROM mock_rest.reservations ORDER BY created_at DESC LIMIT 10;
SELECT * FROM mock_rest.fulfillments ORDER BY created_at DESC LIMIT 10;
SELECT * FROM mock_soap.credit_checks ORDER BY 1 DESC LIMIT 10;
```
