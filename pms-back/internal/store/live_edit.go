package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"pms/internal/domain"
)

// activeStatuses are order states that still execute stages of their version.
var activeStatuses = []string{domain.OrderPending, domain.OrderRunning, domain.OrderWaiting, domain.OrderWaitingApproval}

// ActiveOrderCount returns how many unfinished orders run on a version.
func (s *Store) ActiveOrderCount(ctx context.Context, versionID string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM orders WHERE version_id=$1 AND status = ANY($2)`, versionID, activeStatuses).Scan(&n)
	return n, err
}

// CurrentRevision returns a version's revision number (cheap; used by the
// engine to notice live edits made by any server instance).
func (s *Store) CurrentRevision(ctx context.Context, versionID string) (int, error) {
	var r int
	err := s.Pool.QueryRow(ctx, `SELECT revision FROM workflow_versions WHERE id=$1`, versionID).Scan(&r)
	return r, notFound(err)
}

// LiveEditResult reports what a live edit touched.
type LiveEditResult struct {
	Version      *domain.WorkflowVersion `json:"version"`
	ActiveOrders int                     `json:"active_orders"` // unfinished orders that will use the new definition
}

// SaveLiveDefinition replaces the graph of a published (or archived) version
// in place. Unlike drafts this changes what running orders execute from their
// next stage on, so it is guarded:
//
//   - expectRevision (when > 0) must equal the stored revision, so two editors
//     cannot overwrite each other silently
//   - every stage an unfinished order is currently on must still exist with
//     the same type (removing or retyping it would strand the order)
//
// The replaced definition is kept in workflow_version_revisions, the revision
// counter is bumped and every unfinished order gets an audit event.
func (s *Store) SaveLiveDefinition(ctx context.Context, versionID string, def *domain.WorkflowVersion, expectRevision int, actor, note string) (*LiveEditResult, error) {
	res := &LiveEditResult{}
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var status string
		var revision int
		if err := tx.QueryRow(ctx, `SELECT status, revision FROM workflow_versions WHERE id=$1 FOR UPDATE`, versionID).Scan(&status, &revision); err != nil {
			return notFound(err)
		}
		if status == domain.VersionDraft {
			return fmt.Errorf("%w: this version is a draft; save it normally (live edit is for published versions)", ErrConflict)
		}
		if expectRevision > 0 && expectRevision != revision {
			return fmt.Errorf("%w: version was changed by someone else (now revision %d, you loaded %d); reload and re-apply your changes",
				ErrConflict, revision, expectRevision)
		}
		old, err := s.GetVersion(ctx, tx, versionID)
		if err != nil {
			return err
		}

		// stages in use by unfinished orders must survive with the same type
		newType := map[string]string{}
		for _, st := range def.Stages {
			newType[st.Key] = st.Type
		}
		rows, err := tx.Query(ctx, `SELECT id, reference, current_stage_key FROM orders WHERE version_id=$1 AND status = ANY($2)`, versionID, activeStatuses)
		if err != nil {
			return err
		}
		type active struct{ id, ref, stage string }
		var orders []active
		for rows.Next() {
			var a active
			var stage *string
			if err := rows.Scan(&a.id, &a.ref, &stage); err != nil {
				rows.Close()
				return err
			}
			if stage != nil {
				a.stage = *stage
			}
			orders = append(orders, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		blocked := map[string][]string{}
		for _, o := range orders {
			if o.stage == "" {
				continue
			}
			st := old.StageByKey(o.stage)
			nt, ok := newType[o.stage]
			if !ok || (st != nil && st.Type != nt) {
				blocked[o.stage] = append(blocked[o.stage], o.ref)
			}
		}
		if len(blocked) > 0 {
			var parts []string
			for k, refs := range blocked {
				shown := refs
				if len(shown) > 3 {
					shown = append(slices.Clone(refs[:3]), fmt.Sprintf("+%d more", len(refs)-3))
				}
				parts = append(parts, fmt.Sprintf("%q (%s)", k, strings.Join(shown, ", ")))
			}
			slices.Sort(parts)
			return fmt.Errorf("%w: cannot remove or change the type of stages that running orders are on: %s. Keep those stages, or let the orders finish (or cancel them) first",
				ErrConflict, strings.Join(parts, "; "))
		}

		snapshot, _ := json.Marshal(map[string]any{
			"start_stage_key": old.StartStageKey, "settings": old.Settings, "changelog": old.Changelog,
			"stages": old.Stages, "transitions": old.Transitions,
		})
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_version_revisions(version_id, revision, definition, replaced_by, note) VALUES ($1,$2,$3,$4,$5)`,
			versionID, revision, snapshot, actor, note); err != nil {
			return err
		}
		settings, _ := json.Marshal(def.Settings)
		if _, err := tx.Exec(ctx, `UPDATE workflow_versions SET start_stage_key=$2, settings=$3, changelog=$4, revision=revision+1,
			edited_by=$5, edited_at=now(), updated_at=now() WHERE id=$1`,
			versionID, def.StartStageKey, settings, def.Changelog, actor); err != nil {
			return err
		}
		if err := replaceGraph(ctx, tx, versionID, def.Stages, def.Transitions); err != nil {
			return err
		}
		msg := fmt.Sprintf("workflow v%d edited live (revision %d → %d)", old.Version, revision, revision+1)
		if note != "" {
			msg += ": " + note
		}
		for _, o := range orders {
			if err := s.AddEvent(ctx, tx, o.id, "workflow.version_edited", "", msg, actor,
				map[string]any{"version_id": versionID, "from_revision": revision, "to_revision": revision + 1}); err != nil {
				return err
			}
		}
		res.ActiveOrders = len(orders)
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Version, err = s.GetVersion(ctx, nil, versionID)
	return res, err
}

// ListVersionRevisions lists the snapshots of earlier revisions (newest first),
// without their definitions.
func (s *Store) ListVersionRevisions(ctx context.Context, versionID string) ([]domain.VersionRevision, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, version_id, revision, replaced_by, note, replaced_at FROM workflow_version_revisions
		WHERE version_id=$1 ORDER BY revision DESC`, versionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.VersionRevision{}
	for rows.Next() {
		var r domain.VersionRevision
		if err := rows.Scan(&r.ID, &r.VersionID, &r.Revision, &r.ReplacedBy, &r.Note, &r.ReplacedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetVersionRevision returns one earlier revision with its full definition,
// shaped like a version (stages, transitions, settings) so it can be loaded
// into the editor and saved back to roll back.
func (s *Store) GetVersionRevision(ctx context.Context, versionID string, revision int) (*domain.VersionRevision, error) {
	var r domain.VersionRevision
	var def []byte
	err := s.Pool.QueryRow(ctx, `SELECT id, version_id, revision, replaced_by, note, replaced_at, definition FROM workflow_version_revisions
		WHERE version_id=$1 AND revision=$2`, versionID, revision).Scan(&r.ID, &r.VersionID, &r.Revision, &r.ReplacedBy, &r.Note, &r.ReplacedAt, &def)
	if err != nil {
		return nil, notFound(err)
	}
	var v domain.WorkflowVersion
	if err := json.Unmarshal(def, &v); err != nil {
		return nil, fmt.Errorf("decode revision %d: %w", revision, err)
	}
	r.Definition = &v
	return &r, nil
}
