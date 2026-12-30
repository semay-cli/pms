# User guide — designing, testing and running workflows

This walkthrough builds a small order process from scratch, then explains the seeded
`order_fulfillment` workflow, how to run orders, and how to monitor, approve and recover them.
Everything here happens in the UI (http://localhost:5173 in dev, :3000 in Docker). No code is involved.

---

## 0. Orientation

| Page | What it's for |
|---|---|
| **Dashboard** | Order counts by status, recent orders, pending approvals |
| **Workflows** | List and create workflows, then open the visual builder |
| **Orders** | All order instances. Filter, search, and start a new order |
| **Approvals** | Your inbox of human-in-the-loop tasks, filtered by your roles |
| **Settings** | Database connections, global variables and secrets, broker and dead-letter queue |

With auth disabled you're an admin. With Keycloak on, menus follow your roles (see [KEYCLOAK.md](KEYCLOAK.md)).

## 1. Prepare integration settings (once)

**Settings → Global variables.** Put base URLs and credentials here, never inside stages:

| Key | Example | Used as |
|---|---|---|
| `MOCK_REST_URL` | `http://localhost:9001` | `{{vars.MOCK_REST_URL}}/api/...` |
| `MOCK_SOAP_URL` | `http://localhost:9002` | SOAP endpoint |
| `MOCK_API_KEY` *(secret)* | `demo-key-123` | auth header value |

To point a workflow at another environment (staging, prod), change the variable. You don't have to touch the workflow.

**Settings → Database connections.** Add a named connection (Postgres or MySQL DSN) and click **Test**.
The seeded `mock_lookup` connection points at the `mock_lookup` schema. Tick *Read-only* for lookups.

## 2. Create a workflow

1. **Workflows → New workflow**. Enter a key (`credit_order`, which the API uses) and a name. An empty draft v1 opens in the builder.
2. Open **Settings** in the builder toolbar and paste a **sample payload**. This is the JSON your callers will send:
   ```json
   { "order_id": "SO-1", "customer": { "id": "CUST-002", "name": "Globex" },
     "items": [{ "sku": "SKU-100", "quantity": 3 }], "total_amount": 600 }
   ```
   The variable picker uses the sample to offer `order.*` fields, and test runs use it. You can also list
   **required fields** here (for example `customer.id`). Initiate rejects payloads that are missing them.

## 3. Add stages

Drag stage types from the left palette onto the canvas. Click a stage to open its drawer. Drag the drawer's left edge to make it wider or narrower; double-click the edge to reset it. The width is remembered.

| Tab | Purpose |
|---|---|
| General | Name, key (used in `steps.<key>`), description, *start stage* flag |
| Configuration | Type-specific settings (below) |
| Inputs | Optional named values computed before the call → `input.<name>` |
| Output extractors | Extractors that pull fields from the response → `steps.<key>.output.<name>` |
| Timeout & retry | Retries, backoff, timeout |
| ▶ Live test | *Resolve only (dry run)*, *Execute live*, or *Use pasted response* |

### 3.1 REST stage: "Check Inventory"

* Method `POST`, URL `{{vars.MOCK_REST_URL}}/api/inventory/check`
* Auth: *API key*, header `X-API-Key`, value `{{vars.MOCK_API_KEY}}`
* Body mode *JSON*:
  ```json
  { "order_id": "{{order.order_id}}", "items": "{{order.items}}" }
  ```
  `"{{order.items}}"` as a whole value inserts the real array, not a string.
* To send only some fields of each item, or items from an earlier response or database rows, click **Build list** under the body:
  1. Enter the field name (`items`).
  2. Pick the source list. Lists found in the sample data are offered as chips.
  3. Click the item fields to keep, and rename them if needed.
  4. Optionally keep only some items (for example `status = ACTIVE`).

  The dialog shows the resulting array against the sample data and writes a `$map` directive into the body. Click the
  `items ← …` chip later to edit it. TECHNICAL.md §5 covers the syntax, including `{{#each}}` for SOAP/XML.
* Click the **{ }** button next to any field to open the **variable picker**. It lists the payload fields, every upstream
  stage's outputs, `meta.*`, `vars.*` and helper functions. Click one to insert it.

### 3.2 Extract outputs (cross-stage data)

Open **▶ Live test → Execute live** and click *Use response as sample* (or paste a sample under **Output extractors**), then go to **Output extractors**. Click a field in the response tree,
such as `available`, and an extractor `available ← $.available` is created. Later stages reference it as
`steps.check_inventory.output.available`.

Extractors accept:
* paths relative to the response: `$.reservation_id`, `$.items[0].sku`, `$.items.length`
* JSONPath filters: `$.items[?(@.in_stock == false)].sku`
* templates over the whole context: `{{meta.status_code}}`
* a **default value** used when the field is missing

### 3.3 SOAP stage: "Credit Check"

* Endpoint `{{vars.MOCK_SOAP_URL}}/soap/credit`, SOAPAction `CheckCredit`, version 1.1
* Envelope (placeholders are XML-escaped automatically):
  ```xml
  <soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:cr="http://pms.local/credit">
    <soapenv:Body><cr:CheckCreditRequest>
      <cr:CustomerId>{{order.customer.id}}</cr:CustomerId>
      <cr:Amount>{{order.total_amount}}</cr:Amount>
    </cr:CheckCreditRequest></soapenv:Body>
  </soapenv:Envelope>
  ```
* The XML response becomes JSON, so you extract with `$.CheckCreditResponse.CreditScore`, just as with REST.

### 3.4 Database stage: "Customer Tier"

* Connection `mock_lookup`, mode *Query*
* SQL:
  ```sql
  SELECT tier, max_auto_approve_amount FROM customers WHERE customer_id = {{order.customer.id}}
  ```
  Placeholders become bound parameters, so this is safe against SQL injection.
* Outputs: `tier ← $.first.tier` (default `"STANDARD"`), `limit ← $.first.max_auto_approve_amount`
* If no row is found, the outcome is `empty`. You can route on it, or switch on *Fail when no rows*.

### 3.5 Decision stage: "Risk Decision"

Add branches in order. The first branch whose condition matches wins:

| Branch | Condition (rule builder) |
|---|---|
| `reject` | ANY of: `steps.check_inventory.output.available` *is false*; `steps.credit_check.output.credit_score` *<* `500` |
| `auto_approve` | ALL of: `steps.customer_tier.output.tier` *in* `GOLD,PLATINUM`; `order.total_amount` *≤* (path) `steps.customer_tier.output.limit` |
| default | `manual_review` |

Switch the right-hand side to **path** to compare two context values. The Test tab shows which rule matched.

### 3.6 Approval stage: "Manager Approval"

* Title `Approve {{order.order_id}} for {{order.customer.name}}`
* Approver roles `approver`, plus *Require comment*
* Display fields: what the approver sees, as label and expression pairs (`Credit score` → `steps.credit_check.output.credit_score`)
* Timeout `86400` s with action *reject* (or approve / timeout outcome / fail)
* Outputs: `approved_by ← $.decided_by`, `comment ← $.comment`

### 3.7 Automatic stages

* **Fulfill** (REST, body mode *Mapping*): `customer.id → order.customer.id`, `approved_by → {{steps.manager_approval.output.approved_by | default:"auto"}}`
* **Mark fulfilled**: action *Set status*, business status `FULFILLED`, and metadata `fulfillment_id → steps.fulfill.output.fulfillment_id`
* **Mark rejected**: *Set status* `REJECTED`
* Others: *Webhook* (notify someone), *Delay* (wait N seconds), *Map* (reshape data), *Log*, *Fail*

## 4. Connect stages (transitions)

Drag from a stage's right handle to the next stage. A dialog asks for the **trigger**, offering the outcomes of the source stage:

* REST/SOAP/DB/automatic: `success`, `failure` (DB also has `empty`)
* Decision: one per branch (`reject`, `auto_approve`, `manual_review`)
* Approval: `approved`, `rejected`, `timeout`
* `*` matches anything

If a stage has no `failure` transition, a failure (after retries) fails the order. A stage with no outgoing transition ends the order as **COMPLETED**.
Edge colours: grey for success and `*`, green for approved, red for failure/rejected/timeout, amber for decision branches.

## 5. Reliability settings

On each external stage's **Timeout & retry** tab:
* *Max retries* `3`, *backoff* `1000 ms`, *multiplier* `2`, *max backoff* `30000 ms`. Network errors, timeouts, 5xx, 408 and 429 are retried.
* *Retry every failure* also retries 4xx and SOAP faults.
* *Timeout* per call.

**Settings → Compensation stage** in the builder chooses the stage that runs when an order is cancelled with rollback,
for example a REST call to `/api/inventory/release` using `{{steps.check_inventory.output.reservation_id}}`.

## 6. Test before publishing

* **▶ Live test tab.** *Resolve only (dry run)* shows exactly what would be sent, without sending it, and lists unresolved variables in amber.
  *Execute live* performs the real call. *Use pasted response* lets you paste a response and check extraction and routing.
  Type an order id or reference next to the test context and click **Load** to test against the real data of an earlier order. **Use response as sample** feeds the variable picker and the Outputs click-to-extract tree.
* **Validate** (toolbar) lists errors, which block publishing, and warnings, and marks the affected nodes.
* **Test run** starts a real order on the *draft* using the sample payload. It's flagged *test run*.

## 7. Publish & version

* **Publish** freezes the version. New orders use the latest published version.
* There are two ways to change a published workflow:
  * **Edit as new version** creates draft v2, cloned from v1. Orders already running stay on v1. Use it for bigger changes you want to test before anyone uses them.
  * **Edit live** changes v1 itself, with no draft and no new version number. New orders, and orders already running on v1, use the change from their next stage. Use it for quick fixes such as a wrong URL or a mapping typo.
    * **Save live** asks for a note.
    * It is refused if the workflow has errors, if someone else saved meanwhile, or if it would remove (or change the type of) a stage that running orders are on.
    * The ↺ history button lists earlier revisions. **Load** puts one into the editor, and **Save live** rolls back to it.
    * A `rev N` badge shows that a version has been edited live.
* **Archive** (box icon, on a published version) stops all new orders on that version, even from callers that ask for it by number. Orders already running on it finish normally. Publishing a new version does not archive the old one for you.
* **Restore** (on an archived version) publishes it again. If a newer version is published, the newer one stays the default and the restored one is used only when a caller asks for it by number. To make old content the default again, use **Edit as new version** on it and publish.
* **Export** downloads JSON that you can import elsewhere (Workflows → Import).

## 8. Run orders

**From the UI:** Orders → **New order**, pick a workflow, edit the payload, then *Initiate*.

**From another system:**
```bash
curl -X POST http://localhost:8080/api/v1/orders/initiate \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: SO-1' \
  -d '{"workflow_key":"credit_order","external_ref":"SO-1","payload":{...}}'
# → 202 {"order_id":"…","reference":"ORD-20261221-AB12CD","status":"PENDING","tracking_url":"/api/v1/orders/…"}
```
Sending the same `Idempotency-Key` again returns the same order and doesn't create a duplicate.

## 9. Monitor an order

**Orders → (reference)** opens the tracker:

* The **graph** colours each stage by its latest status (running, completed, failed, waiting, skipped) and animates the path taken.
  Click a stage to open its execution.
* **Execution log** lists every attempt in order. The inspector shows the **resolved request** (after mapping, secrets masked),
  the **raw response**, the **extracted output**, the resolved inputs, the decision trace, and the SOAP XML and response headers.
* **Workflow context** shows the live `steps.*`, `order.*` and `meta.*` data that later stages read.
* **Audit trail** records every event with its actor: initiated, started, retry scheduled, approval requested, decided, cancelled, and so on.

For the whole deployment rather than one order, open **Monitoring** (admins). Pick a range (15 min to 2 days by default),
hover a chart for values or click its table icon for the numbers, and use the **Logs** panel to search captured log lines by
order id, request id or stage. **Retention and storage** at the bottom sets how long data is kept (default 2 days) and shows how
much is stored. See [OPERATIONS.md §5](OPERATIONS.md#5-monitoring).

## 10. Approvals

**Approvals** lists pending tasks you can decide, based on your roles. Each card shows the instructions, the configured
display fields and the due date. Add a comment if one is required, then **Approve** or **Reject**. The order continues
immediately on the `approved` or `rejected` transition. The **History** tab shows past decisions and who made them.

## 11. Recover from problems

| Situation | Action (order page) |
|---|---|
| Stage failed after retries, for example a bad payload | **Retry**: pick the stage to restart from and optionally add *payload overrides* such as `{"customer":{"id":"CUST-001"}}` |
| An external system is down for a long time | Fix it, then **Retry** from the failed stage |
| You want to bypass a stage manually | **Skip stage**: choose the outcome to continue with and enter the output manually |
| Order looks stuck in RUNNING or WAITING | **Resume** re-queues the current stage |
| Customer cancelled | **Cancel** with a reason. Tick *Run compensation* to roll back (release inventory, etc.) |
| Messages in the dead-letter queue | **Settings → System → Replay all** after fixing the cause |

## 12. Simulating failures with the mocks

Append `?fail_rate=0.5`, `?delay_ms=3000` or `?force_status=503` to any mock URL in a stage, or set
`MOCK_ERROR_RATE=0.3` globally. Then watch retries with backoff on the order page. Customer `CUST-666` makes
the SOAP credit service return a SOAP Fault.
