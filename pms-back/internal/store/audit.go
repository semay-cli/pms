package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// AuditEntry is one mutating API call.
type AuditEntry struct {
	ID        int64             `json:"id"`
	At        time.Time         `json:"at"`
	Actor     string            `json:"actor"`
	Roles     []string          `json:"roles"`
	Method    string            `json:"method"`
	Route     string            `json:"route"`
	Path      string            `json:"path"`
	Target    map[string]string `json:"target,omitempty"`
	Status    int               `json:"status"`
	RequestID string            `json:"request_id"`
	IP        string            `json:"ip"`
}

func (s *Store) AddAudit(ctx context.Context, a *AuditEntry) error {
	var target []byte
	if len(a.Target) > 0 {
		target, _ = json.Marshal(a.Target)
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO audit_log(actor, roles, method, route, path, target, status, request_id, ip)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.Actor, orEmpty(a.Roles), a.Method, a.Route, a.Path, target, a.Status, a.RequestID, a.IP)
	return err
}

// AuditFilter selects audit entries, newest first.
type AuditFilter struct {
	Actor  string
	Search string // route, path or target contains
	Before int64  // id cursor
	Limit  int
}

func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]AuditEntry, error) {
	var conds []string
	var args []any
	add := func(c string, v any) {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf(c, len(args)))
	}
	if f.Actor != "" {
		add("actor = $%d", f.Actor)
	}
	if f.Search != "" {
		add("(route || ' ' || path || ' ' || coalesce(target::text,'')) ILIKE '%%' || $%d || '%%'", f.Search)
	}
	if f.Before > 0 {
		add("id < $%d", f.Before)
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	w := ""
	if len(conds) > 0 {
		w = " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, f.Limit)
	rows, err := s.reader().Query(ctx, `SELECT id, at, actor, roles, method, route, path, coalesce(target, '{}'::jsonb), status, request_id, ip
		FROM audit_log`+w+fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var a AuditEntry
		var target []byte
		if err := rows.Scan(&a.ID, &a.At, &a.Actor, &a.Roles, &a.Method, &a.Route, &a.Path, &target, &a.Status, &a.RequestID, &a.IP); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(target, &a.Target)
		out = append(out, a)
	}
	return out, rows.Err()
}

// PurgeAudit deletes entries older than age.
func (s *Store) PurgeAudit(ctx context.Context, age time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM audit_log WHERE at < now() - make_interval(secs => $1)`, age.Seconds())
	return tag.RowsAffected(), err
}
