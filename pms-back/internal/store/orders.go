package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"pms/internal/domain"
)

// ---------------------------------------------------------------------- orders

const orderCols = `id, reference, external_ref, idempotency_key, channel, idempotency_fingerprint, workflow_id, version_id, workflow_key, version, status,
	business_status, current_stage_key, failed_stage_key, payload, context, metadata, run_seq, step_count, error,
	cancel_reason, cancelled_by, created_by, created_at, updated_at, completed_at`

func scanOrder(row pgx.Row, withContext bool) (*domain.Order, error) {
	var o domain.Order
	var payload, ctxb, meta []byte
	err := row.Scan(&o.ID, &o.Reference, &o.ExternalRef, &o.IdempotencyKey, &o.Channel, &o.IdempotencyFingerprint, &o.WorkflowID, &o.VersionID, &o.WorkflowKey, &o.Version,
		&o.Status, &o.BusinessStatus, &o.CurrentStageKey, &o.FailedStageKey, &payload, &ctxb, &meta, &o.RunSeq, &o.StepCount,
		&o.Error, &o.CancelReason, &o.CancelledBy, &o.CreatedBy, &o.CreatedAt, &o.UpdatedAt, &o.CompletedAt)
	if err != nil {
		return nil, notFound(err)
	}
	o.Payload = payload
	if withContext {
		_ = json.Unmarshal(ctxb, &o.Context)
	}
	_ = json.Unmarshal(meta, &o.Metadata)
	if o.Metadata == nil {
		o.Metadata = map[string]any{}
	}
	return &o, nil
}

func (s *Store) InsertOrder(ctx context.Context, q Querier, o *domain.Order) error {
	if o.Channel == "" {
		o.Channel = "api"
	}
	err := q.QueryRow(ctx, `INSERT INTO orders(reference, external_ref, idempotency_key, workflow_id, version_id, workflow_key, version,
		status, current_stage_key, payload, context, metadata, created_by, channel, idempotency_fingerprint)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id, created_at, updated_at, run_seq`,
		o.Reference, o.ExternalRef, o.IdempotencyKey, o.WorkflowID, o.VersionID, o.WorkflowKey, o.Version, o.Status,
		o.CurrentStageKey, jsonbOr(o.Payload, "{}"), jsonbOr(o.Context, "{}"), jsonbOr(o.Metadata, "{}"), o.CreatedBy,
		o.Channel, o.IdempotencyFingerprint,
	).Scan(&o.ID, &o.CreatedAt, &o.UpdatedAt, &o.RunSeq)
	if err != nil && isUniqueViolation(err) {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	return err
}

// GetOrder loads an order by id or reference.
func (s *Store) GetOrder(ctx context.Context, q Querier, idOrRef string, forUpdate bool) (*domain.Order, error) {
	if q == nil {
		q = s.Pool
	}
	sql := `SELECT ` + orderCols + ` FROM orders WHERE `
	if looksLikeUUID(idOrRef) {
		sql += `id=$1::uuid`
	} else {
		sql += `reference=$1`
	}
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	return scanOrder(q.QueryRow(ctx, sql, idOrRef), true)
}

// GetOrderByIdempotencyKey finds the order created by (channel, key).
func (s *Store) GetOrderByIdempotencyKey(ctx context.Context, channel, key string) (*domain.Order, error) {
	return scanOrder(s.Pool.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE channel=$1 AND idempotency_key=$2`, channel, key), true)
}

func looksLikeUUID(s string) bool {
	return len(s) == 36 && strings.Count(s, "-") == 4
}

// SaveOrder persists the mutable runtime fields of an order.
func (s *Store) SaveOrder(ctx context.Context, q Querier, o *domain.Order) error {
	o.UpdatedAt = time.Now()
	_, err := q.Exec(ctx, `UPDATE orders SET status=$2, business_status=$3, current_stage_key=$4, failed_stage_key=$5, payload=$6,
		context=$7, metadata=$8, run_seq=$9, step_count=$10, error=$11, cancel_reason=$12, cancelled_by=$13, updated_at=$14, completed_at=$15
		WHERE id=$1`,
		o.ID, o.Status, o.BusinessStatus, o.CurrentStageKey, o.FailedStageKey, jsonbOr(o.Payload, "{}"), jsonbOr(o.Context, "{}"),
		jsonbOr(o.Metadata, "{}"), o.RunSeq, o.StepCount, o.Error, o.CancelReason, o.CancelledBy, o.UpdatedAt, o.CompletedAt)
	return err
}

type OrderFilter struct {
	Status      string
	WorkflowKey string
	Channel     string
	Search      string
	FailedStage string
	// Stalled: active orders unchanged for longer than this.
	Stalled time.Duration
	Limit   int
	Offset  int
}

func (s *Store) ListOrders(ctx context.Context, f OrderFilter) ([]domain.Order, int, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if f.Status != "" {
		add("status=$%d", f.Status)
	}
	if f.WorkflowKey != "" {
		add("workflow_key=$%d", f.WorkflowKey)
	}
	if f.Channel != "" {
		add("channel=$%d", f.Channel)
	}
	if f.FailedStage != "" {
		add("failed_stage_key=$%d", f.FailedStage)
	}
	if f.Stalled > 0 {
		add("status IN ('PENDING','RUNNING') AND updated_at < now() - make_interval(secs => $%d)", f.Stalled.Seconds())
	}
	if f.Search != "" {
		add("(reference ILIKE '%%'||$%[1]d||'%%' OR external_ref ILIKE '%%'||$%[1]d||'%%' OR id::text=$%[1]d)", f.Search)
	}
	w := ""
	if len(where) > 0 {
		w = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.reader().QueryRow(ctx, `SELECT count(*) FROM orders`+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 50
	}
	args = append(args, f.Limit, f.Offset)
	rows, err := s.reader().Query(ctx, `SELECT `+orderCols+` FROM orders`+w+fmt.Sprintf(` ORDER BY created_at DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []domain.Order{}
	for rows.Next() {
		o, err := scanOrder(rows, false)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *o)
	}
	return out, total, rows.Err()
}

type Stats struct {
	ByStatus         map[string]int `json:"by_status"`
	ByChannel        map[string]int `json:"by_channel"`
	PendingApprovals int            `json:"pending_approvals"`
	Workflows        int            `json:"workflows"`
	Last24h          int            `json:"last_24h"`
}

func (s *Store) Stats(ctx context.Context) (*Stats, error) {
	st := &Stats{ByStatus: map[string]int{}, ByChannel: map[string]int{}}
	rows, err := s.reader().Query(ctx, `SELECT status, count(*) FROM orders GROUP BY status`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			rows.Close()
			return nil, err
		}
		st.ByStatus[k] = n
	}
	rows.Close()
	if rows, err := s.reader().Query(ctx, `SELECT channel, count(*) FROM orders GROUP BY channel`); err == nil {
		for rows.Next() {
			var k string
			var n int
			if rows.Scan(&k, &n) == nil {
				st.ByChannel[k] = n
			}
		}
		rows.Close()
	}
	_ = s.reader().QueryRow(ctx, `SELECT count(*) FROM approval_tasks WHERE status='pending'`).Scan(&st.PendingApprovals)
	_ = s.reader().QueryRow(ctx, `SELECT count(*) FROM workflows`).Scan(&st.Workflows)
	_ = s.reader().QueryRow(ctx, `SELECT count(*) FROM orders WHERE created_at > now()-interval '24 hours'`).Scan(&st.Last24h)
	return st, nil
}

// ------------------------------------------------------------------ executions

const execCols = `id, order_id, stage_key, stage_name, stage_type, attempt, run_seq, status, outcome, input, resolved_request,
	raw_response, output, error, is_compensation, actor, started_at, finished_at, duration_ms, version_revision`

func scanExec(row pgx.Row) (*domain.StageExecution, error) {
	var e domain.StageExecution
	var input, req, resp, out []byte
	err := row.Scan(&e.ID, &e.OrderID, &e.StageKey, &e.StageName, &e.StageType, &e.Attempt, &e.RunSeq, &e.Status, &e.Outcome,
		&input, &req, &resp, &out, &e.Error, &e.IsCompensation, &e.Actor, &e.StartedAt, &e.FinishedAt, &e.DurationMS, &e.VersionRevision)
	if err != nil {
		return nil, notFound(err)
	}
	e.Input, e.ResolvedRequest, e.RawResponse, e.Output = nullRaw(input), nullRaw(req), nullRaw(resp), nullRaw(out)
	return &e, nil
}

func nullRaw(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	return b
}

// InsertExecution creates the execution row. Returns ErrConflict when the
// trigger message was already processed (duplicate delivery).
func (s *Store) InsertExecution(ctx context.Context, q Querier, e *domain.StageExecution, triggerMsgID string) error {
	var trig any
	if triggerMsgID != "" {
		trig = triggerMsgID
	}
	var token any
	if e.ClaimToken != "" {
		token = e.ClaimToken
	}
	err := q.QueryRow(ctx, `INSERT INTO stage_executions(order_id, stage_key, stage_name, stage_type, attempt, run_seq, trigger_msg_id,
		status, is_compensation, actor, version_revision, claim_token) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id, started_at`,
		e.OrderID, e.StageKey, e.StageName, e.StageType, e.Attempt, e.RunSeq, trig, e.Status, e.IsCompensation, e.Actor, e.VersionRevision, token).Scan(&e.ID, &e.StartedAt)
	if err != nil && isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

// ExecutionClaim is the ownership state of the execution a message created.
type ExecutionClaim struct {
	ID        string
	Status    string
	StartedAt time.Time
	Token     string // "" for rows claimed before fencing existed
}

// ClaimByTrigger locks the execution created by a message (lock the order
// row first, see invariant 6).
func (s *Store) ClaimByTrigger(ctx context.Context, q Querier, triggerMsgID string) (*ExecutionClaim, error) {
	var c ExecutionClaim
	var tok *string
	err := q.QueryRow(ctx, `SELECT id, status, started_at, claim_token::text FROM stage_executions WHERE trigger_msg_id=$1 FOR UPDATE`, triggerMsgID).
		Scan(&c.ID, &c.Status, &c.StartedAt, &tok)
	if tok != nil {
		c.Token = *tok
	}
	return &c, notFound(err)
}

// ClaimOf locks an execution and returns its ownership state.
func (s *Store) ClaimOf(ctx context.Context, q Querier, id string) (*ExecutionClaim, error) {
	var c ExecutionClaim
	var tok *string
	err := q.QueryRow(ctx, `SELECT id, status, started_at, claim_token::text FROM stage_executions WHERE id=$1 FOR UPDATE`, id).
		Scan(&c.ID, &c.Status, &c.StartedAt, &tok)
	if tok != nil {
		c.Token = *tok
	}
	return &c, notFound(err)
}

// Reclaim hands a running execution to a new owner (its worker died).
func (s *Store) Reclaim(ctx context.Context, q Querier, id, token string) (time.Time, error) {
	var started time.Time
	err := q.QueryRow(ctx, `UPDATE stage_executions SET claim_token=$2, started_at=now() WHERE id=$1 RETURNING started_at`, id, token).Scan(&started)
	return started, err
}

func (s *Store) FinishExecution(ctx context.Context, q Querier, e *domain.StageExecution) error {
	_, err := q.Exec(ctx, `UPDATE stage_executions SET status=$2, outcome=$3, input=$4, resolved_request=$5, raw_response=$6, output=$7,
		error=$8, finished_at=$9, duration_ms=$10, actor=$11 WHERE id=$1`,
		e.ID, e.Status, e.Outcome, jsonb(e.Input), jsonb(e.ResolvedRequest), jsonb(e.RawResponse), jsonb(e.Output), e.Error,
		e.FinishedAt, e.DurationMS, e.Actor)
	return err
}

func (s *Store) GetExecution(ctx context.Context, q Querier, id string) (*domain.StageExecution, error) {
	if q == nil {
		q = s.Pool
	}
	return scanExec(q.QueryRow(ctx, `SELECT `+execCols+` FROM stage_executions WHERE id=$1`, id))
}

// LatestExecution returns the most recent execution of a stage in a run.
func (s *Store) LatestExecution(ctx context.Context, q Querier, orderID, stageKey string) (*domain.StageExecution, error) {
	if q == nil {
		q = s.Pool
	}
	return scanExec(q.QueryRow(ctx, `SELECT `+execCols+` FROM stage_executions WHERE order_id=$1 AND stage_key=$2
		ORDER BY started_at DESC LIMIT 1`, orderID, stageKey))
}

func (s *Store) ListExecutions(ctx context.Context, orderID string) ([]domain.StageExecution, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+execCols+` FROM stage_executions WHERE order_id=$1 ORDER BY started_at, id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.StageExecution{}
	for rows.Next() {
		e, err := scanExec(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// CancelOpenExecutions marks running/waiting executions of an order cancelled.
func (s *Store) CancelOpenExecutions(ctx context.Context, q Querier, orderID, status string) error {
	_, err := q.Exec(ctx, `UPDATE stage_executions SET status=$2, finished_at=now(),
		duration_ms=(EXTRACT(EPOCH FROM (now()-started_at))*1000)::bigint
		WHERE order_id=$1 AND status IN ('RUNNING','WAITING','WAITING_APPROVAL','PENDING','RETRYING')`, orderID, status)
	return err
}

// ---------------------------------------------------------------------- events

func (s *Store) AddEvent(ctx context.Context, q Querier, orderID, typ, stageKey, message, actor string, data any) error {
	if q == nil {
		q = s.Pool
	}
	_, err := q.Exec(ctx, `INSERT INTO order_events(order_id,type,stage_key,message,actor,data) VALUES ($1,$2,$3,$4,$5,$6)`,
		orderID, typ, stageKey, message, actor, jsonb(data))
	return err
}

func (s *Store) ListEvents(ctx context.Context, orderID string) ([]domain.OrderEvent, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, order_id, type, stage_key, message, actor, data, created_at FROM order_events
		WHERE order_id=$1 ORDER BY id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.OrderEvent{}
	for rows.Next() {
		var e domain.OrderEvent
		var data []byte
		if err := rows.Scan(&e.ID, &e.OrderID, &e.Type, &e.StageKey, &e.Message, &e.Actor, &data, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Data = nullRaw(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

// OrderIDs returns up to max ids matching f, newest first. Bulk actions read
// the primary, not the replica, so they see the current state.
func (s *Store) OrderIDs(ctx context.Context, f OrderFilter, max int) ([]string, error) {
	f.Limit, f.Offset = max, 0
	primary := *s
	primary.Read = nil
	orders, _, err := primary.ListOrders(ctx, f)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(orders))
	for i, o := range orders {
		ids[i] = o.ID
	}
	return ids, nil
}
