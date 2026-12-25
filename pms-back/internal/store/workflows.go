package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"pms/internal/domain"
)

// ------------------------------------------------------------------ workflows

const wfCols = `w.id, w.key, w.name, w.description, w.tags, w.created_by, w.created_at, w.updated_at,
	COALESCE((SELECT max(version) FROM workflow_versions v WHERE v.workflow_id=w.id),0),
	COALESCE((SELECT max(version) FROM workflow_versions v WHERE v.workflow_id=w.id AND v.status='published'),0),
	COALESCE((SELECT v.id::text FROM workflow_versions v WHERE v.workflow_id=w.id AND v.status='draft' ORDER BY version DESC LIMIT 1),'')`

func scanWorkflow(row pgx.Row) (*domain.Workflow, error) {
	var w domain.Workflow
	err := row.Scan(&w.ID, &w.Key, &w.Name, &w.Description, &w.Tags, &w.CreatedBy, &w.CreatedAt, &w.UpdatedAt,
		&w.LatestVersion, &w.PublishedVersion, &w.DraftVersionID)
	if err != nil {
		return nil, notFound(err)
	}
	if w.Tags == nil {
		w.Tags = []string{}
	}
	return &w, nil
}

func (s *Store) ListWorkflows(ctx context.Context) ([]domain.Workflow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+wfCols+` FROM workflows w ORDER BY w.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Workflow{}
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

// GetWorkflow accepts an id or a key.
func (s *Store) GetWorkflow(ctx context.Context, idOrKey string) (*domain.Workflow, error) {
	return scanWorkflow(s.Pool.QueryRow(ctx, `SELECT `+wfCols+` FROM workflows w WHERE w.id::text=$1 OR w.key=$1`, idOrKey))
}

func (s *Store) CreateWorkflow(ctx context.Context, w *domain.Workflow) (*domain.Workflow, error) {
	if w.Tags == nil {
		w.Tags = []string{}
	}
	var id string
	err := s.Pool.QueryRow(ctx, `INSERT INTO workflows(key,name,description,tags,created_by) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		w.Key, w.Name, w.Description, w.Tags, w.CreatedBy).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: workflow key %q already exists", ErrConflict, w.Key)
		}
		return nil, err
	}
	return s.GetWorkflow(ctx, id)
}

func (s *Store) UpdateWorkflow(ctx context.Context, id string, name, description string, tags []string) (*domain.Workflow, error) {
	if tags == nil {
		tags = []string{}
	}
	tag, err := s.Pool.Exec(ctx, `UPDATE workflows SET name=$2, description=$3, tags=$4, updated_at=now() WHERE id=$1`, id, name, description, tags)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetWorkflow(ctx, id)
}

func (s *Store) DeleteWorkflow(ctx context.Context, id string) error {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM orders WHERE workflow_id=$1`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: workflow has %d orders; archive its versions instead", ErrConflict, n)
	}
	tag, err := s.Pool.Exec(ctx, `DELETE FROM workflows WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ------------------------------------------------------------------- versions

const verCols = `v.id, v.workflow_id, w.key, v.version, v.status, v.start_stage_key, v.settings, v.changelog,
	v.created_by, v.created_at, v.updated_at, v.published_by, v.published_at, v.revision, v.edited_by, v.edited_at`

func scanVersion(row pgx.Row) (*domain.WorkflowVersion, error) {
	var v domain.WorkflowVersion
	var settings []byte
	err := row.Scan(&v.ID, &v.WorkflowID, &v.WorkflowKey, &v.Version, &v.Status, &v.StartStageKey, &settings, &v.Changelog,
		&v.CreatedBy, &v.CreatedAt, &v.UpdatedAt, &v.PublishedBy, &v.PublishedAt, &v.Revision, &v.EditedBy, &v.EditedAt)
	if err != nil {
		return nil, notFound(err)
	}
	_ = json.Unmarshal(settings, &v.Settings)
	v.Stages = []domain.Stage{}
	v.Transitions = []domain.Transition{}
	return &v, nil
}

func (s *Store) ListVersions(ctx context.Context, workflowID string) ([]domain.WorkflowVersion, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+verCols+` FROM workflow_versions v JOIN workflows w ON w.id=v.workflow_id
		WHERE v.workflow_id=$1 ORDER BY v.version DESC`, workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.WorkflowVersion{}
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

// GetVersion loads a version with its full graph.
func (s *Store) GetVersion(ctx context.Context, q Querier, id string) (*domain.WorkflowVersion, error) {
	if q == nil {
		q = s.Pool
	}
	v, err := scanVersion(q.QueryRow(ctx, `SELECT `+verCols+` FROM workflow_versions v JOIN workflows w ON w.id=v.workflow_id WHERE v.id=$1`, id))
	if err != nil {
		return nil, err
	}
	if err := s.loadGraph(ctx, q, v); err != nil {
		return nil, err
	}
	return v, nil
}

// ResolveVersion finds the version to run for a workflow key. version<=0 means
// the latest published version. allowDraft permits running a draft (test runs).
func (s *Store) ResolveVersion(ctx context.Context, workflowKey string, version int, allowDraft bool) (*domain.WorkflowVersion, error) {
	var id string
	var err error
	if version > 0 {
		// an explicit version must be published (or a draft with allowDraft);
		// archived versions are retired and never start new orders
		var status string
		err = s.Pool.QueryRow(ctx, `SELECT v.id, v.status FROM workflow_versions v JOIN workflows w ON w.id=v.workflow_id
			WHERE (w.key=$1 OR w.id::text=$1) AND v.version=$2`, workflowKey, version).Scan(&id, &status)
		if err == nil {
			switch {
			case status == domain.VersionArchived:
				return nil, fmt.Errorf("%w: workflow %q v%d is archived and cannot start new orders (restore it, or omit version to use the latest published one)",
					ErrConflict, workflowKey, version)
			case status == domain.VersionDraft && !allowDraft:
				return nil, fmt.Errorf("%w: workflow %q v%d is a draft (workflow_admin may run it with allow_draft: true)", ErrNotFound, workflowKey, version)
			}
		}
	} else {
		err = s.Pool.QueryRow(ctx, `SELECT v.id FROM workflow_versions v JOIN workflows w ON w.id=v.workflow_id
			WHERE (w.key=$1 OR w.id::text=$1) AND v.status='published' ORDER BY v.version DESC LIMIT 1`, workflowKey).Scan(&id)
	}
	if err != nil {
		return nil, notFound(err)
	}
	return s.GetVersion(ctx, nil, id)
}

func (s *Store) loadGraph(ctx context.Context, q Querier, v *domain.WorkflowVersion) error {
	rows, err := q.Query(ctx, `SELECT id, key, name, type, description, config, retry_policy, timeout_ms, position, sample_response,
		skippable, retryable FROM stages WHERE version_id=$1 ORDER BY sort_order, key`, v.ID)
	if err != nil {
		return err
	}
	idx := map[string]int{}
	for rows.Next() {
		var st domain.Stage
		var cfg, retry, pos, sample []byte
		var skippable, retryable bool
		if err := rows.Scan(&st.ID, &st.Key, &st.Name, &st.Type, &st.Description, &cfg, &retry, &st.TimeoutMS, &pos, &sample,
			&skippable, &retryable); err != nil {
			rows.Close()
			return err
		}
		st.Config = cfg
		st.Skippable, st.Retryable = domain.BoolPtr(skippable), domain.BoolPtr(retryable)
		_ = json.Unmarshal(retry, &st.RetryPolicy)
		_ = json.Unmarshal(pos, &st.Position)
		if len(sample) > 0 {
			st.SampleResponse = sample
		}
		st.Inputs, st.Outputs = []domain.Mapping{}, []domain.Mapping{}
		idx[st.ID] = len(v.Stages)
		v.Stages = append(v.Stages, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = q.Query(ctx, `SELECT m.stage_id, m.kind, m.name, m.expression, m.default_value FROM stage_mappings m
		JOIN stages s ON s.id=m.stage_id WHERE s.version_id=$1 ORDER BY m.sort_order`, v.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var stageID, kind string
		var m domain.Mapping
		var def []byte
		if err := rows.Scan(&stageID, &kind, &m.Name, &m.Expression, &def); err != nil {
			rows.Close()
			return err
		}
		if len(def) > 0 {
			m.DefaultValue = def
		}
		i, ok := idx[stageID]
		if !ok {
			continue
		}
		if kind == "input" {
			v.Stages[i].Inputs = append(v.Stages[i].Inputs, m)
		} else {
			v.Stages[i].Outputs = append(v.Stages[i].Outputs, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = q.Query(ctx, `SELECT id, from_stage_key, to_stage_key, trigger, label, priority FROM transitions
		WHERE version_id=$1 ORDER BY from_stage_key, priority`, v.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t domain.Transition
		if err := rows.Scan(&t.ID, &t.FromStageKey, &t.ToStageKey, &t.Trigger, &t.Label, &t.Priority); err != nil {
			return err
		}
		v.Transitions = append(v.Transitions, t)
	}
	return rows.Err()
}

// CreateVersion creates a new draft, optionally cloning fromVersionID's graph.
func (s *Store) CreateVersion(ctx context.Context, workflowID, fromVersionID, actor string) (*domain.WorkflowVersion, error) {
	var newID string
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var draftExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_versions WHERE workflow_id=$1 AND status='draft')`, workflowID).Scan(&draftExists); err != nil {
			return err
		}
		if draftExists {
			return fmt.Errorf("%w: a draft version already exists; edit or delete it first", ErrConflict)
		}
		var next int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version),0)+1 FROM workflow_versions WHERE workflow_id=$1`, workflowID).Scan(&next); err != nil {
			return err
		}
		var src *domain.WorkflowVersion
		if fromVersionID != "" {
			var err error
			src, err = s.GetVersion(ctx, tx, fromVersionID)
			if err != nil {
				return err
			}
		}
		settings, start, changelog := []byte(`{}`), "", ""
		if src != nil {
			settings, _ = json.Marshal(src.Settings)
			start = src.StartStageKey
			changelog = fmt.Sprintf("Cloned from v%d", src.Version)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_versions(workflow_id,version,status,start_stage_key,settings,changelog,created_by)
			VALUES ($1,$2,'draft',$3,$4,$5,$6) RETURNING id`, workflowID, next, start, settings, changelog, actor).Scan(&newID); err != nil {
			return err
		}
		if src != nil {
			return replaceGraph(ctx, tx, newID, src.Stages, src.Transitions)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetVersion(ctx, nil, newID)
}

// SaveDefinition replaces the graph of a draft version.
func (s *Store) SaveDefinition(ctx context.Context, versionID string, def *domain.WorkflowVersion) (*domain.WorkflowVersion, error) {
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM workflow_versions WHERE id=$1 FOR UPDATE`, versionID).Scan(&status); err != nil {
			return notFound(err)
		}
		if status != domain.VersionDraft {
			return fmt.Errorf("%w: only draft versions can be saved here (this one is %s); create a new version, or edit it live with PUT /versions/{id}/live", ErrConflict, status)
		}
		settings, _ := json.Marshal(def.Settings)
		if _, err := tx.Exec(ctx, `UPDATE workflow_versions SET start_stage_key=$2, settings=$3, changelog=$4, updated_at=now() WHERE id=$1`,
			versionID, def.StartStageKey, settings, def.Changelog); err != nil {
			return err
		}
		return replaceGraph(ctx, tx, versionID, def.Stages, def.Transitions)
	})
	if err != nil {
		return nil, err
	}
	return s.GetVersion(ctx, nil, versionID)
}

func replaceGraph(ctx context.Context, tx pgx.Tx, versionID string, stages []domain.Stage, transitions []domain.Transition) error {
	if _, err := tx.Exec(ctx, `DELETE FROM stages WHERE version_id=$1`, versionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM transitions WHERE version_id=$1`, versionID); err != nil {
		return err
	}
	for i, st := range stages {
		var stageID string
		cfg := st.Config
		if len(cfg) == 0 {
			cfg = json.RawMessage(`{}`)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO stages(version_id,key,name,type,description,config,retry_policy,timeout_ms,position,sample_response,sort_order,
			skippable,retryable) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`,
			versionID, st.Key, st.Name, st.Type, st.Description, []byte(cfg), jsonbOr(st.RetryPolicy, "{}"), st.TimeoutMS,
			jsonbOr(st.Position, "{}"), jsonb(st.SampleResponse), i, st.CanSkip(), st.CanRetry()).Scan(&stageID); err != nil {
			if isUniqueViolation(err) {
				return fmt.Errorf("%w: duplicate stage key %q", ErrConflict, st.Key)
			}
			return err
		}
		for j, m := range st.Inputs {
			if _, err := tx.Exec(ctx, `INSERT INTO stage_mappings(stage_id,kind,name,expression,default_value,sort_order) VALUES ($1,'input',$2,$3,$4,$5)`,
				stageID, m.Name, m.Expression, jsonb(m.DefaultValue), j); err != nil {
				return err
			}
		}
		for j, m := range st.Outputs {
			if _, err := tx.Exec(ctx, `INSERT INTO stage_mappings(stage_id,kind,name,expression,default_value,sort_order) VALUES ($1,'output',$2,$3,$4,$5)`,
				stageID, m.Name, m.Expression, jsonb(m.DefaultValue), j); err != nil {
				return err
			}
		}
	}
	for _, t := range transitions {
		trig := t.Trigger
		if trig == "" {
			trig = domain.OutcomeSuccess
		}
		if _, err := tx.Exec(ctx, `INSERT INTO transitions(version_id,from_stage_key,to_stage_key,trigger,label,priority) VALUES ($1,$2,$3,$4,$5,$6)`,
			versionID, t.FromStageKey, t.ToStageKey, trig, t.Label, t.Priority); err != nil {
			return err
		}
	}
	return nil
}

// PublishVersion marks a draft as published (immutable from now on).
func (s *Store) PublishVersion(ctx context.Context, versionID, actor string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE workflow_versions SET status='published', published_by=$2, published_at=$3, updated_at=now()
		WHERE id=$1 AND status='draft'`, versionID, actor, time.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: version is not a draft", ErrConflict)
	}
	return nil
}

// RestoreVersion puts an archived version back to published, so it can start
// new orders again. It does not become the default unless it is the highest
// published version number.
func (s *Store) RestoreVersion(ctx context.Context, versionID string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE workflow_versions SET status='published', updated_at=now() WHERE id=$1 AND status='archived'`, versionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, gerr := s.GetVersion(ctx, nil, versionID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("%w: only archived versions can be restored", ErrConflict)
	}
	return nil
}

func (s *Store) SetVersionStatus(ctx context.Context, versionID, status string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE workflow_versions SET status=$2, updated_at=now() WHERE id=$1 AND status<>'draft'`, versionID, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: drafts must be published or deleted", ErrConflict)
	}
	return nil
}

func (s *Store) DeleteDraft(ctx context.Context, versionID string) error {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM workflow_versions WHERE id=$1 AND status='draft'
		AND NOT EXISTS (SELECT 1 FROM orders WHERE version_id=$1)`, versionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: only unused draft versions can be deleted", ErrConflict)
	}
	return nil
}

// SaveSampleResponse stores the last live-test response on a stage (feeds the
// variable picker). Allowed on any version: it is UI metadata only.
func (s *Store) SaveSampleResponse(ctx context.Context, versionID, stageKey string, sample any) error {
	_, err := s.Pool.Exec(ctx, `UPDATE stages SET sample_response=$3 WHERE version_id=$1 AND key=$2`, versionID, stageKey, jsonb(sample))
	return err
}
