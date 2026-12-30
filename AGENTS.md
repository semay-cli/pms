# AGENTS.md — working on this repository

Instructions for AI coding agents and for human contributors. Read this before you change anything.
Background: [TECHNICAL.md](TECHNICAL.md) (semantics) and [CODEBASE_WORKFLOW.md](CODEBASE_WORKFLOW.md) (diagrams).

## 1. What this is

A generic workflow and order orchestration engine. **Domain logic lives in workflow definitions, not in Go code.**
If a request sounds like "integrate service X" or "add an approval for Y", the answer is almost always
configuration through the UI or API, plus maybe a seed or example. Only change engine code when a *capability* is missing,
such as a new stage type, filter or operator.

## 2. Layout

| Path | Language | Notes |
|---|---|---|
| `pms-back/` | Go module `pms` | `cmd/server` (single binary), `internal/*` (see table below), `api/openapi.yaml` (embedded) |
| `pms-ui/` | React 19 + TS + Vite | `src/pages`, `src/builder`, `src/components`, `src/lib` |
| `mock-services/` | Go module `pms-mocks` | `cmd/mock-rest`, `cmd/mock-soap`, `internal/common` |
| `keycloak/realm-export.json` | | realm `pms`, imported by compose |
| `docker-compose.yml`, `.env.example` | | full stack; `KEYCLOAK_ENABLED` toggle |
| `Dockerfile` (root) | | production image: UI built into `/srv/ui`, served by the Go server (`UI_DIR`) as an SPA |
| `go.work` | | IDE convenience only. Docker builds use `GOWORK=off` |

Backend packages and their single responsibilities:
`config` env · `logging` zap setup + context loggers · `db` pool and migrations · `domain` types · `store` SQL · `mapping` templates and paths · `rules` conditions ·
`xmljson` SOAP/XML · `executor` stage types and runner · `engine` orchestration · `broker` messaging · `auth` JWT · `api` HTTP · `webhook` signed outbound webhook delivery · `telemetry` Monitoring page metrics/log capture, Prometheus exposition and stores · `seed` demo data.

## 3. Commands

```bash
# backend
cd pms-back && go build ./... && go vet ./... && go test ./...
go run ./cmd/server                       # needs Postgres; BROKER=memory avoids RabbitMQ

# mocks
cd mock-services && go vet ./... && go build ./...

# frontend
cd pms-ui && npm install && npm run typecheck && npm run build
npm run dev                               # :5173, proxies /api to :8080 (VITE_PROXY_TARGET)

# everything natively against the local DB (recommended)
./scripts/dev.sh [--seed]                 # --seed once: demo workflows + orders; ./scripts/reset-db.sh to wipe the PMS schemas
                                          # KEYCLOAK_ENABLED=true: also starts/stops the local Keycloak container
./scripts/fixtures.sh run [-tag happy]    # end-to-end scenarios with fake users (needs the stack running)

# production: one binary serves API + UI (UI_DIR)
./scripts/build-prod.sh                   # or: docker build -t pms .

# full stack in Docker
docker compose up --build                 # + --profile auth for Keycloak
```

Run all of these before declaring a task done: `go vet` plus `go test` for touched Go modules, and `npm run typecheck` plus `npm run build` for UI changes.
When engine behaviour changes, run the end-to-end fixtures against a running stack: `./scripts/dev.sh` (once `--seed`),
then `./scripts/fixtures.sh run`. It drives fake users through 30 flows via the public API and fails with the actual stage path
when a status or route changed. If a change is intentional, update `expect` in `pms-back/cmd/fixtures/data/scenarios.json` (see docs/FIXTURES.md).

## 4. Invariants — do not break

1. **Published versions change only through a live edit.** `store.SaveDefinition` only accepts drafts. The one way to change a published or archived version is `store.SaveLiveDefinition` (`PUT /versions/:id/live`), which:
   * validates the graph;
   * refuses to remove or retype stages that unfinished orders are on;
   * snapshots the old definition into `workflow_version_revisions`;
   * bumps `workflow_versions.revision`.

   The engine's version cache is revalidated by `revision` (`Engine.Version`). Code that writes a version's graph must go through one of these two functions; never update `stages`/`transitions` of a non-draft directly.
2. **State before messages.** Engine code fills an `outbox` and runs its transaction through `Engine.txOut`, which persists the messages and events in the `outbox` table in the same transaction; `flush` publishes only after commit (the relay republishes what a crash left). Never publish inside a transaction or before commit, and never use `Store.Tx` directly for work that emits messages.
3. **Idempotent consumption.** Every claim inserts `stage_executions.trigger_msg_id` (unique) with a fresh `claim_token`; tx2 records a result only while the token still matches (another instance may have taken over an abandoned execution, `engine/recovery.go`). Keep new message types fenced the same way, or naturally idempotent.
4. **run_seq fencing.** Operations that change the order's path (retry, cancel, skip) bump `orders.run_seq`. Messages carry `run_seq` and stale ones are dropped. New operations must do the same.
5. **No I/O inside transactions.** Executors run between tx1 (claim) and tx2 (record). Don't move network calls into a tx.
6. **Lock order.** Lock the order row first, then the task or execution (see `Decide`). Reversing it deadlocks.
7. **Executors are pure with respect to engine state.** They get a `Request` (stage plus context) and return a `Result`. They must not touch `store`. Side effects on the order go through `Result.Effects`.
8. **Honour `DryRun` and `MockResponse`** in every executor. The live-test panel depends on it.
9. **SQL safety.** Database-stage templates must become bound parameters (`executor.BuildSQL`). Never string-concatenate values into SQL.
10. **Secrets.** Variables with `is_secret` are never returned by the API. Mask auth headers and secret values in stored requests (`maskHTTP`). Never log DSNs or tokens.
11. **Business vs infrastructure errors.** A failed external call is a `Result{Status: failed}` (routed, retried per policy). Returning a Go `error` from `HandleMessage` means *infrastructure* failure: it is redelivered and eventually dead-lettered.
12. **Operator flags and channels are enforced in the engine**, not only in the UI: `Stage.CanRetry()` gates automatic retries plus Retry/Resume, `Stage.CanSkip()` gates Skip, and `Initiate` validates the channel. New operations that re-run or bypass a stage must check the same flags.
13. **Idempotency.** Mutating endpoints go through the `Idempotency-Key` middleware. Handlers must stay deterministic for the same request and must not depend on being called twice. Initiate keys live on the order, scoped per channel.
14. **Context shape is an API.** `order.*`, `steps.<key>.{status,outcome,request,response,meta,output,error,attempt,input}`, `vars.*`, `meta.*` (incl. `meta.channel`, `meta.trace_id`), `fn.*` are referenced by user-authored templates. Inside `$map` / `{{#each}}` loops the item alias (default `item`) and `loop.*` are added too. Additive changes only, and the resolver never re-evaluates resolved output: data containing `{{…}}` must stay data.
15. **Several instances.** Never keep shared state in process memory (counters, locks, caches that aren't revalidated): use Postgres. One-off startup work goes through `db.WithLock`. Handlers must not use a context that shutdown cancels (the brokers pass `context.WithoutCancel`).
16. **Outbound calls go through `executor.Outbound`** (SSRF guard, per-host bulkhead, circuit breaker): never build your own `http.Client` for user-configured URLs. Secret variable values are redacted from stored results (`engine/redact.go`); new places that persist resolved data must redact too.

## 5. Common tasks

### Add a stage type
1. `internal/executor/<name>.go`: config struct with json tags, `Type()`, `Execute()`, and optionally `Describe()`.
2. Register it in `NewDefaultRegistry` (`executor.go`).
3. Validation in `engine/validate.go::validateConfig`.
4. UI: `builder/defaults.ts` (`defaultConfig`, `outcomesFor`), `builder/forms.tsx` (`ConfigForm`), `components/common.tsx` (`stageMeta`), `lib/types.ts` if needed.
5. Document it in TECHNICAL.md §6 and the OpenAPI `Stage.type` enum.

### Add a template filter or rule operator
* Filter: `mapping/template.go` (filter switch) plus a test in `mapping_test.go`, then TECHNICAL.md §5.
* Operator: `rules/rules.go` plus a test, `components/RuleBuilder.tsx` `OPERATORS`, then TECHNICAL.md §7.

### Add an API endpoint
`api/router.go` (route plus role guard) → `api/handlers.go` → engine or store method → `api/openapi.yaml` → `pms-ui/src/lib/api.ts` plus types.

### Schema change
Add `internal/db/migrations/000N_<name>.sql` (they run in order once, recorded in `schema_migrations`). Never edit an applied migration. Update `store` and `domain` and the TECHNICAL.md §3 table.

### New integration or demo
Prefer seed data (`internal/seed/seed.go`, `workflows.go`) plus a scenario in `cmd/fixtures/data/scenarios.json` or an exported workflow JSON over code. The server never seeds orders itself; the fixtures CLI creates them through the API. Mock data for new mocks goes in **its own schema** (`MOCK_<NAME>_SCHEMA`), created by that mock service.

## 6. Conventions

* Go: standard library style, `gofmt`, errors wrapped with `fmt.Errorf("…: %w", err)`, `context.Context` first, no global state outside `main`. Logging via **zap**: use the injected logger (`Engine.Log`, `Server.Log`, the broker's), or the request/message scoped one from `logging.From(ctx, fallback)`, which already carries `request_id` / `msg_id` / `order_id`. Use typed fields (`zap.String("stage", k)`) and `*_ms` names for durations. Never log secrets, DSNs, tokens or request bodies. `zap.L()` is only for startup code (auth, db, seed).
* Telemetry: record through the nil-safe `*telemetry.Recorder` (`Observe` / `Inc`). Labels must be bounded (route patterns, stage keys, statuses), never ids, paths or user input. Strings from Fiber are zero-copy: the recorder copies labels, keep it that way. Its own errors go to the uncaptured logger, so they can't loop back into the log capture.
* JSON fields are `snake_case` everywhere (DB jsonb, API, UI types).
* Frontend: function components and hooks, React Query for server state (`queryKey` arrays like `['order', id]`), Tailwind utility classes, UI primitives from `components/ui.tsx`, `@/` path alias, strict TS with no unused locals. React Flow is `@xyflow/react` v13: change handlers receive **changesets** (`changes.getByType('position')`), not arrays.
* Keep the engine generic. Don't add stage types or fields named after business concepts (order, inventory, credit).
* Docs are part of the change. Keep README, TECHNICAL, CODEBASE_WORKFLOW and OpenAPI accurate.

## 7. Local environment notes

* The default `DATABASE_URL` targets a local Postgres database `pms`. The engine uses schema `pms`, and mocks use `mock_rest`, `mock_soap` and `mock_lookup`.
* Compose maps Postgres/RabbitMQ to host ports 55432/5673/15673 so it can coexist with local services.
* With auth disabled, use `X-Dev-User: mary` and `X-Dev-Roles: approver` headers to exercise RBAC and approvals with curl.
* Don't commit `.env` files or real credentials. Keycloak realm passwords in `realm-export.json` are demo-only.
