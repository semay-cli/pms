# Design proposal: parallel branches (fan-out and join)

Status: **proposal, not implemented.** Everything else from the production-readiness list is implemented
(see [PRODUCTION.md](../PRODUCTION.md)). This one changes the engine's core model, so it should be reviewed before it is built.

## Problem

Today an order is at exactly **one** stage (`orders.current_stage_key`). Independent calls (credit check, stock
reservation and fraud scoring for the same order) run one after the other, so the order's latency is the sum of them.
Users also want "wait for both approvals" and "notify three systems, continue when all answered".

## Proposal in one paragraph

Add two stage types, `parallel` (fan-out) and `join`, and a per-order table of **tokens**. A `parallel` stage starts one
token per outgoing branch; each token walks its branch like an order walks today. A `join` stage waits until the
tokens it expects have arrived, merges their outcome, and continues with a single token. The order's
`current_stage_key` becomes a summary for display; the tokens are the truth.

## Model

```
validate ─▶ parallel(fan) ─┬─▶ credit_check ─▶ score ──┐
                           ├─▶ reserve_stock ───────────┼─▶ join(all) ─▶ confirm
                           └─▶ fraud_check ─────────────┘
```

New table (migration `000N_parallel.sql`):

| Column | Meaning |
|---|---|
| `order_tokens.id` | uuid |
| `order_id` | FK, cascade |
| `branch` | path of branch keys from the root, e.g. `fan/credit_check` (nested fan-outs extend it) |
| `stage_key` | where this token is |
| `status` | `active`, `waiting` (at a join), `done`, `failed`, `cancelled` |
| `run_seq` | copy of the order's `run_seq` at creation (fencing, see below) |
| `parent_id` | the token that forked it |

* `stage_executions` and `approval_tasks` gain `token_id`. Messages carry `token_id` next to `run_seq`.
* An order without parallel stages has exactly one token, so existing workflows behave as today.
* Context: each branch writes `steps.<key>` as now. Stage keys are unique per version, so branches can't collide.
  A join adds `steps.<join_key>.output.branches.<branch>` = `{status, outcome}` for its inputs.

## Stage configs

```jsonc
// parallel: every outgoing transition with trigger "branch" starts a token
{ "type": "parallel", "config": {} }

// join
{ "type": "join", "config": {
    "wait_for": "all",          // all | any | n
    "n": 2,                     // when wait_for = n
    "on_branch_failure": "fail",// fail (cancel siblings, outcome failed) | continue (join decides from branch statuses)
    "timeout_seconds": 3600     // outcome "timeout" if not satisfied in time
} }
```

Join outcomes: `success`, `failed`, `timeout`, `partial` (with `continue`, when some branches failed).

## Engine changes

1. **Lock order stays order row first** (AGENTS.md invariant 6). Every token transition locks the order row, then the token.
   This serialises sibling tokens of one order, which is what makes the join safe without extra locks. Throughput per order
   drops to "one transition at a time", but stage *execution* (the network call) still happens outside the transaction,
   in parallel. That is the part that takes time.
2. **Claim and record** (tx1/tx2) are per token: `trigger_msg_id` dedupe and `claim_token` fencing are unchanged.
3. **Arriving at a join**: tx locks the order, marks the token `waiting`, counts the `waiting`/`done`/`failed` tokens
   with the same parent fork, evaluates `wait_for`. If satisfied, it marks the arriving tokens `done`, creates one
   continuation token and emits its message through the outbox. With `any`/`n`, the remaining siblings are cancelled
   (`status=cancelled`; their in-flight results fail the token check and are discarded, like `run_seq` today).
4. **Order status** is derived: `RUNNING` while any token is active, `WAITING_APPROVAL` when all active tokens wait on
   approvals, `FAILED` when the failure policy fails the order, `COMPLETED` when the last token reaches an end stage.
5. **`step_count` / `max_steps`** counts transitions over all tokens.
6. **Operations**:
   * *Retry* of a failed order restarts the failed token(s) only. Siblings that succeeded keep their results. Bumps `run_seq`.
   * *Skip* applies to one token (`token_id` or the failed stage key).
   * *Cancel* cancels all tokens; compensation runs once for the order (after all tokens are stopped).
   * Bulk actions work unchanged because they call these operations.
7. **Recovery** (`engine/recovery.go`) and the **sweeper** work per token; "stalled" means no token moved for `STUCK_AFTER`.

## Validation (`engine/validate.go`)

* Every `parallel` stage reaches exactly one `join` on all its branches (single-entry/single-exit regions); reject
  transitions that jump out of a region or into another branch. This keeps joins decidable.
* No cycles across a `parallel`/`join` region boundary.
* A `join` must have at least two incoming transitions.
* A live edit must not add or remove branches of a region that unfinished orders are inside (same rule as for stages today).

## UI

* Builder: two new nodes. Branch edges from `parallel` use trigger `branch`. Regions are shaded.
* Order page: the timeline groups executions by branch (swim lanes); the graph highlights every active token.
* Live test: a branch runs as a sequence (dry run has no concurrency).

## Compatibility and rollout

* Additive migration (tokens table, nullable `token_id` columns). A backfill creates one token per unfinished order.
  Old instances ignore `token_id`; during a rolling deploy, keep parallel stages unpublished until all instances run the
  new version (a feature flag `PARALLEL_STAGES_ENABLED` refuses to publish versions containing them until then).
* Context shape (`steps.*`) stays additive (AGENTS.md invariant 14).

## Effort and risks

* Engine and store: about 2 weeks including tests: a token state-machine unit test suite, plus fixtures for all/any/n,
  a failure in one branch with `fail` and `continue`, a join timeout, retry of one branch, cancel during fan-out, and a crash during a join.
* UI: about 1 week.
* Main risk: subtle races at the join. Mitigation: the order-row lock serialises all token transitions of an order,
  and a property test that delivers branch completions in random order and duplicates must always yield exactly one continuation.

## Alternatives considered

* **Several calls inside one stage** (a REST stage with a list of requests executed concurrently): much simpler, no model
  change, covers "call three systems at once". It doesn't cover parallel approvals or long-running branches. It is a good
  first step if parallel *calls* are the main need.
* **Child orders** (a stage that initiates sub-orders and waits for them): reuses everything, gives each branch its own
  lifecycle and retry, but it's heavier to operate (many orders per business transaction) and needs a wait/join mechanism anyway.
