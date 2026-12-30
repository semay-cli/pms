# PMS — Process & Order Management Workflow Engine

A **generic, UI-configurable workflow engine** for order and process orchestration.
You design a process visually (stages + transitions), wire stages to any REST/SOAP
service or SQL database, extract data from one stage's response into the next,
add decisions and human approvals, publish an immutable version, and then
initiate orders via API. Every run is traceable: you see the resolved request, the
raw response and the extracted outputs for each stage.

You don't write code to integrate a new service. Base URLs, credentials, request
templates, response extractors, routing rules and approval rules are all data.

| | |
|---|---|
| Backend | Go 1.27 · Fiber · pgx · RabbitMQ (DLQ, delayed retries) |
| Frontend | React 19 · Vite · TypeScript · Tailwind 4 · React Flow (@xyflow/react 13) |
| Storage | PostgreSQL (schema `pms`; each mock has its own schema) |
| Auth | Keycloak OIDC/JWT, switched on and off with `KEYCLOAK_ENABLED` |
| Mocks | `mock-rest` (inventory, fulfillment, notifications) · `mock-soap` (credit bureau, ERP) · `mock_lookup` SQL schema |

## Documentation map

| Document | For |
|---|---|
| [docs/FIXTURES.md](docs/FIXTURES.md) | **Start here**: the demo workflows, fake users, fake customers, the end-to-end scenarios (seed + regression run), and SQL to follow them in the database |
| [docs/OPERATIONS.md](docs/OPERATIONS.md) | Troubleshooting and operating: zap logging (stdout/file, fields, jq recipes), idempotency (`Idempotency-Key`), order channels, the per-stage skippable/retryable controls, and the **Monitoring** page (telemetry in Postgres or VictoriaMetrics, 2-day retention) |
| [docs/PRODUCTION.md](docs/PRODUCTION.md) | Running it for real traffic: go-live checklist, transactional outbox, sweeper, probes, rate limits and load shedding, SSRF guard and circuit breakers, secret encryption, Prometheus metrics and alert rules, audit log, signed webhooks, bulk actions, approval escalation, workflow promotion, PgBouncer/replica/retention/backups, Helm chart, CI, k6 |
| [docs/design/PARALLEL_BRANCHES.md](docs/design/PARALLEL_BRANCHES.md) | Design proposal (not implemented): parallel branches with fan-out and join |
| [docs/WORKFLOW_DATA_GUIDE.md](docs/WORKFLOW_DATA_GUIDE.md) | Building workflows on the mock services, chaining one service's response into the next, and the exact request/response/context at order start, at every stage and between stages (with an importable tutorial workflow) |
| [docs/USER_GUIDE.md](docs/USER_GUIDE.md) | Walkthrough: build a workflow in the UI, test stages, run & monitor orders, approvals |
| [TECHNICAL.md](TECHNICAL.md) | Architecture, data model, engine semantics, stage configuration reference, templating, reliability, security, configuration |
| [CODEBASE_WORKFLOW.md](CODEBASE_WORKFLOW.md) | Mermaid diagrams of the data flow showing which package does what |
| [docs/internals/ENGINE.md](docs/internals/ENGINE.md) · [BROKER.md](docs/internals/BROKER.md) · [EXECUTORS.md](docs/internals/EXECUTORS.md) | Deep dives per backend package: code walkthrough, state machines, sequence and flow diagrams, failure modes, known gaps |
| [AGENTS.md](AGENTS.md) | Rules for AI agents and contributors: layout, commands, invariants, how to extend |
| [docs/KEYCLOAK.md](docs/KEYCLOAK.md) | Turning authentication on, realm/roles/users, machine clients |
| [pms-back/api/openapi.yaml](pms-back/api/openapi.yaml) | OpenAPI 3 spec (Swagger UI served at `/api/docs`) |

## Repository layout

```
pms/
├── pms-back/          Go backend (module "pms"): API + engine + workers
├── pms-ui/            React admin UI / visual builder
├── mock-services/     Go module "pms-mocks": mock-rest (:9001) & mock-soap (:9002)
├── keycloak/          realm-export.json (realm "pms", roles, clients, test users)
├── deploy/            postgres init script
├── docker-compose.yml full stack
└── .env.example       every setting, including the KEYCLOAK_ENABLED toggle
```

## Quick start — Docker (everything)

```bash
cp .env.example .env
docker compose up --build                 # auth disabled
# or with Keycloak (set KEYCLOAK_ENABLED=true in .env first):
docker compose --profile auth up --build
# once, from the host, when the stack is up (demo workflows + orders; needs Go):
./scripts/fixtures.sh seed -ui http://localhost:3000
```

| URL | What |
|---|---|
| http://localhost:3000 | UI |
| http://localhost:8080/api/docs | Swagger UI |
| http://localhost:15673 | RabbitMQ management (guest/guest) |
| http://localhost:8180 | Keycloak (admin/admin), with the `auth` profile |
| http://localhost:9001/health, :9002/soap/credit?wsdl | Mock services |

Data persists in named volumes (`pgdata`, `rabbitdata`, `keycloakdata`) across `docker compose down`. Use `down -v` to wipe it. Host ports default to values that don't collide with a local Postgres or RabbitMQ
(Postgres 55432, RabbitMQ 5673/15673). Change them in `.env`.


## Production: one server for the API and the UI

In production the Go server also serves the built UI as a single-page app, so there is no nginx or separate UI deployment.

```bash
docker build -t pms .                       # root Dockerfile: builds pms-ui/dist + pms-server into one image
docker run -p 8080:8080 --env-file .env pms # UI at http://<host>:8080, API at /api/v1, Swagger at /api/docs
# without Docker:
./scripts/build-prod.sh                     # -> build/pms-server + build/ui
cd build && UI_DIR=./ui APP_ENV=production ./pms-server
```

* **How it's served** (`UI_DIR`): files in the UI directory are served as they are. Vite's hashed `/assets/*` are cached for a year, and every other non-API path returns `index.html`, so deep links and `/auth/callback` work. Unknown `/api/*` paths still return JSON 404s.
* **No CORS setup needed:** the UI calls `/api` on the same origin.
* **Behind HTTPS:** set `AUTH_COOKIE_SECURE=true` so the sign-in cookie is only sent over HTTPS. Point `KEYCLOAK_URL` / `KEYCLOAK_PUBLIC_URL` at your Keycloak.
* **Development is unchanged:** `./scripts/dev.sh` (Vite on :5173) and `docker compose` (nginx UI on :3000) still work as before.
## Troubleshooting Docker

| Symptom | Fix |
|---|---|
| Containers exit with `lookup postgres … server misbehaving`, or nginx logs `host not found in upstream "backend"` | A host port was already taken, so that container got no network. Check `docker compose logs`, change the `*_HOST_PORT` in `.env`, then run `docker compose down && docker compose up -d`. A plain `up` keeps reusing the broken container. |
| `failed to bind host port 0.0.0.0:<port>: address already in use` | Something local uses that port (for example a second local PostgreSQL on 5433). Set another `*_HOST_PORT` in `.env`. |
| Every API call returns `401 invalid token` with auth on | Compare `KEYCLOAK_PUBLIC_URL` with the token `iss`. Keep `.env` comments on their own lines: `KEY=   # comment` makes the comment the value. |
| UI shows 502 for `/api` | The backend is still starting or has crashed: `docker compose logs backend`. |

## Quick start — local, no Docker (recommended for exploring)

Everything runs natively against your **local PostgreSQL**, so you can watch the data in psql or DataGrip while orders run.
Requirements: Go 1.27+, Node 22+, PostgreSQL, and RabbitMQ (or set `BROKER=memory` in `.env`).

```bash
cp .env.example .env        # DATABASE_URL = host=localhost user=bushu password=… dbname=pms
./scripts/dev.sh --seed     # first time: builds and starts mock-rest :9001, mock-soap :9002, backend :8080, UI :5173,
                            # then installs 6 demo workflows + one demo order per scenario (fake users, fake customers)
./scripts/dev.sh            # every later start: nothing is seeded
                            # logs: .dev/logs/*.log   ·   Ctrl+C stops everything
                            # KEYCLOAK_ENABLED=true: also starts the Keycloak container (login at :8180)
                            # and stops it on exit; KEEP_KEYCLOAK=true keeps it running
./scripts/fixtures.sh run   # end-to-end regression check: fresh orders for every scenario, PASS/FAIL per flow
```

The backend migrates its schema on every start but seeds only when asked (see [Fixtures](docs/FIXTURES.md)).
Everything lives in one database, in separate schemas:

| Schema | Owner | Contents |
|---|---|---|
| `pms` | backend | workflows, versions, stages, orders, stage_executions, approval_tasks, order_events, … |
| `mock_rest` | mock-rest | inventory, reservations, fulfillments, notifications (every call the workflows made) |
| `mock_soap` | mock-soap | credit_profiles, credit_checks (log of every SOAP credit call) |
| `mock_lookup` | backend seed | customers, price_overrides (target of the Database stage) |

* **Login (optional).** Set `KEYCLOAK_ENABLED=true` in `.env` and run only Keycloak in Docker: `docker compose --profile auth up -d keycloak`. Users: `admin/admin123`, `approver/approver123`, `operator/operator123`, plus the fixture personas (`mary.manager/mary123`, …; `./scripts/fixtures.sh personas`). An existing Keycloak volume needs `./scripts/keycloak-sync-personas.sh` once.
* **Start over.** Stop the stack, run `./scripts/reset-db.sh` (drops the four schemas above and nothing else), then `./scripts/dev.sh --seed`.
* **Seed settings.** Seeding is on demand: `./scripts/dev.sh --seed` or `./scripts/fixtures.sh seed` (both idempotent). `SEED_DEMO=true` additionally installs the demo workflows on every server start (orders are never created on start).

## Try the seeded workflow

`order_fulfillment` v1 is published by the seed (`./scripts/dev.sh --seed` or `./scripts/fixtures.sh seed`):

```
Order Received → Check Inventory (REST) → Credit Check (SOAP) → Customer Tier (DB) → Risk Decision
     ├─ auto_approve ─→ Fulfill Order (REST) → Notify Customer (webhook) → Mark FULFILLED
     ├─ manual_review → Manager Approval ─ approved → Fulfill … / rejected → Mark REJECTED
     └─ reject ───────→ Mark REJECTED                 (compensation: Release Inventory)
```

```bash
curl -s -X POST localhost:8080/api/v1/orders/initiate \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-1' \
  -d '{"workflow_key":"order_fulfillment","external_ref":"ERP-1",
       "payload":{"order_id":"SO-1","customer":{"id":"CUST-001","name":"Acme","email":"a@acme.test"},
                  "items":[{"sku":"SKU-100","quantity":2,"unit_price":49.5}],"total_amount":99,"currency":"USD",
                  "shipping":{"country":"US"}}}'
curl -s localhost:8080/api/v1/orders/<order_id>
```

| Scenario | Payload change | Result |
|---|---|---|
| Auto approve | `CUST-001` (GOLD, score 780), small amount | COMPLETED / FULFILLED |
| Manual review | `CUST-002` or amount > tier limit | WAITING_APPROVAL → decide in **Approvals** |
| Reject | `CUST-003` (score 420) or `SKU-300` (out of stock) | COMPLETED / REJECTED |
| SOAP fault | `CUST-666` (blacklisted) | FAILED → **Retry** with `payload_overrides` |
| Flaky upstream | set `?fail_rate=0.5` on a URL, or `MOCK_ERROR_RATE` | retries with backoff, then DLQ/FAILED |
| Cancel | cancel while waiting, with `compensate: true` | CANCELLED + Release Inventory runs |

## Tests

```bash
cd pms-back && go vet ./... && go test ./...
cd pms-ui && npm run typecheck && npm run build
```
