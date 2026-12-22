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

// ------------------------------------------------------------------ approvals

const taskCols = `t.id, t.order_id, o.reference, o.workflow_key, t.execution_id, t.stage_key, t.stage_name, t.run_seq, t.status,
	t.approver_roles, t.title, t.instructions, t.display, t.require_comment, t.comment, t.decided_by, t.decided_at, t.due_at, t.created_at`

func scanTask(row pgx.Row) (*domain.ApprovalTask, error) {
	var t domain.ApprovalTask
	var display []byte
	err := row.Scan(&t.ID, &t.OrderID, &t.OrderReference, &t.WorkflowKey, &t.ExecutionID, &t.StageKey, &t.StageName, &t.RunSeq,
		&t.Status, &t.ApproverRoles, &t.Title, &t.Instructions, &display, &t.RequireComment, &t.Comment, &t.DecidedBy,
		&t.DecidedAt, &t.DueAt, &t.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	_ = json.Unmarshal(display, &t.Display)
	if t.Display == nil {
		t.Display = []domain.DisplayField{}
	}
	if t.ApproverRoles == nil {
		t.ApproverRoles = []string{}
	}
	return &t, nil
}

func (s *Store) InsertTask(ctx context.Context, q Querier, t *domain.ApprovalTask) error {
	if t.ApproverRoles == nil {
		t.ApproverRoles = []string{}
	}
	return q.QueryRow(ctx, `INSERT INTO approval_tasks(order_id, execution_id, stage_key, stage_name, run_seq, approver_roles, title,
		instructions, display, require_comment, due_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id, created_at, status`,
		t.OrderID, t.ExecutionID, t.StageKey, t.StageName, t.RunSeq, t.ApproverRoles, t.Title, t.Instructions,
		jsonbOr(t.Display, "[]"), t.RequireComment, t.DueAt).Scan(&t.ID, &t.CreatedAt, &t.Status)
}

func (s *Store) GetTask(ctx context.Context, q Querier, id string, forUpdate bool) (*domain.ApprovalTask, error) {
	if q == nil {
		q = s.Pool
	}
	sql := `SELECT ` + taskCols + ` FROM approval_tasks t JOIN orders o ON o.id=t.order_id WHERE t.id=$1`
	if forUpdate {
		sql += ` FOR UPDATE OF t`
	}
	return scanTask(q.QueryRow(ctx, sql, id))
}

type TaskFilter struct {
	Status  string
	OrderID string
	// Roles restricts to tasks any of these roles may decide (empty = all).
	Roles []string
	Limit int
}

func (s *Store) ListTasks(ctx context.Context, f TaskFilter) ([]domain.ApprovalTask, error) {
	var where []string
	var args []any
	if f.Status != "" {
		args = append(args, f.Status)
		where = append(where, fmt.Sprintf("t.status=$%d", len(args)))
	}
	if f.OrderID != "" {
		args = append(args, f.OrderID)
		where = append(where, fmt.Sprintf("t.order_id=$%d", len(args)))
	}
	if len(f.Roles) > 0 {
		args = append(args, f.Roles)
		where = append(where, fmt.Sprintf("(t.approver_roles && $%d OR cardinality(t.approver_roles)=0)", len(args)))
	}
	w := ""
	if len(where) > 0 {
		w = " WHERE " + strings.Join(where, " AND ")
	}
	if f.Limit <= 0 {
		f.Limit = 200
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+taskCols+` FROM approval_tasks t JOIN orders o ON o.id=t.order_id`+w+
		fmt.Sprintf(` ORDER BY t.created_at DESC LIMIT %d`, f.Limit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ApprovalTask{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *Store) DecideTask(ctx context.Context, q Querier, id, status, comment, actor string) error {
	now := time.Now()
	_, err := q.Exec(ctx, `UPDATE approval_tasks SET status=$2, comment=$3, decided_by=$4, decided_at=$5 WHERE id=$1`, id, status, comment, actor, now)
	return err
}

func (s *Store) CancelPendingTasks(ctx context.Context, q Querier, orderID string) error {
	_, err := q.Exec(ctx, `UPDATE approval_tasks SET status='cancelled', decided_at=now() WHERE order_id=$1 AND status='pending'`, orderID)
	return err
}

// ----------------------------------------------------------------- connections

func (s *Store) ListConnections(ctx context.Context) ([]domain.Connection, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id,name,driver,dsn,read_only,description,created_at,updated_at FROM connections ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Connection{}
	for rows.Next() {
		var c domain.Connection
		if err := rows.Scan(&c.ID, &c.Name, &c.Driver, &c.DSN, &c.ReadOnly, &c.Description, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetConnection(ctx context.Context, idOrName string) (*domain.Connection, error) {
	var c domain.Connection
	err := s.Pool.QueryRow(ctx, `SELECT id,name,driver,dsn,read_only,description,created_at,updated_at FROM connections
		WHERE id::text=$1 OR name=$1`, idOrName).Scan(&c.ID, &c.Name, &c.Driver, &c.DSN, &c.ReadOnly, &c.Description, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &c, nil
}

// GetConnectionByName implements executor.ConnectionProvider.
func (s *Store) GetConnectionByName(ctx context.Context, name string) (*domain.Connection, error) {
	return s.GetConnection(ctx, name)
}

func (s *Store) UpsertConnection(ctx context.Context, c *domain.Connection) (*domain.Connection, error) {
	if c.Driver == "" {
		c.Driver = "postgres"
	}
	var id string
	var err error
	if c.ID == "" {
		err = s.Pool.QueryRow(ctx, `INSERT INTO connections(name,driver,dsn,read_only,description) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
			c.Name, c.Driver, c.DSN, c.ReadOnly, c.Description).Scan(&id)
	} else {
		// empty DSN on update keeps the stored (masked in UI) value
		err = s.Pool.QueryRow(ctx, `UPDATE connections SET name=$2, driver=$3, dsn=CASE WHEN $4='' THEN dsn ELSE $4 END, read_only=$5,
			description=$6, updated_at=now() WHERE id=$1 RETURNING id`, c.ID, c.Name, c.Driver, c.DSN, c.ReadOnly, c.Description).Scan(&id)
	}
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: connection %q already exists", ErrConflict, c.Name)
		}
		return nil, notFound(err)
	}
	return s.GetConnection(ctx, id)
}

func (s *Store) DeleteConnection(ctx context.Context, id string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM connections WHERE id=$1`, id)
	return err
}

// ------------------------------------------------------------------- variables

func (s *Store) ListVariables(ctx context.Context) ([]domain.Variable, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id,key,value,is_secret,description,created_at,updated_at FROM variables ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Variable{}
	for rows.Next() {
		var v domain.Variable
		if err := rows.Scan(&v.ID, &v.Key, &v.Value, &v.IsSecret, &v.Description, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// VariablesMap returns key->value for template resolution (vars.*).
func (s *Store) VariablesMap(ctx context.Context) (map[string]any, error) {
	vars, err := s.ListVariables(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]any, len(vars))
	for _, v := range vars {
		m[v.Key] = v.Value
	}
	return m, nil
}

func (s *Store) UpsertVariable(ctx context.Context, v *domain.Variable) (*domain.Variable, error) {
	var out domain.Variable
	var err error
	if v.ID == "" {
		err = s.Pool.QueryRow(ctx, `INSERT INTO variables(key,value,is_secret,description) VALUES ($1,$2,$3,$4)
			ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, is_secret=EXCLUDED.is_secret, description=EXCLUDED.description, updated_at=now()
			RETURNING id,key,value,is_secret,description,created_at,updated_at`, v.Key, v.Value, v.IsSecret, v.Description).
			Scan(&out.ID, &out.Key, &out.Value, &out.IsSecret, &out.Description, &out.CreatedAt, &out.UpdatedAt)
	} else {
		err = s.Pool.QueryRow(ctx, `UPDATE variables SET key=$2, value=CASE WHEN $5 AND $3='' THEN value ELSE $3 END, is_secret=$4,
			description=$6, updated_at=now() WHERE id=$1 RETURNING id,key,value,is_secret,description,created_at,updated_at`,
			v.ID, v.Key, v.Value, v.IsSecret, v.IsSecret, v.Description).
			Scan(&out.ID, &out.Key, &out.Value, &out.IsSecret, &out.Description, &out.CreatedAt, &out.UpdatedAt)
	}
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: variable %q already exists", ErrConflict, v.Key)
		}
		return nil, notFound(err)
	}
	return &out, nil
}

func (s *Store) DeleteVariable(ctx context.Context, id string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM variables WHERE id=$1`, id)
	return err
}
