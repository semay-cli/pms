package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pruneBatch = 5000

// Postgres stores metrics and logs in the engine database (schema from the
// pool's search_path). It is the default store.
type Postgres struct{ Pool *pgxpool.Pool }

func (p *Postgres) Kind() string { return "postgres" }

const upsertMetric = `
INSERT INTO telemetry_metrics (bucket, name, labels_key, labels, instance, count, sum, max, buckets)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (name, labels_key, instance, bucket) DO UPDATE SET
  count = telemetry_metrics.count + EXCLUDED.count,
  sum   = telemetry_metrics.sum + EXCLUDED.sum,
  max   = GREATEST(telemetry_metrics.max, EXCLUDED.max),
  buckets = CASE
    WHEN telemetry_metrics.buckets IS NULL OR EXCLUDED.buckets IS NULL THEN COALESCE(EXCLUDED.buckets, telemetry_metrics.buckets)
    ELSE ARRAY(SELECT a + b FROM unnest(telemetry_metrics.buckets, EXCLUDED.buckets) WITH ORDINALITY AS u(a, b, i) ORDER BY i)
  END`

func (p *Postgres) WriteMetrics(ctx context.Context, instance string, points []Point) error {
	b := &pgx.Batch{}
	for _, pt := range points {
		labels, _ := json.Marshal(orEmpty(pt.Labels))
		var buckets []int64
		if pt.Kind == Histogram {
			buckets = pt.Buckets
		}
		b.Queue(upsertMetric, pt.Bucket, pt.Name, LabelsKey(pt.Labels), labels, instance, pt.Count, pt.Sum, pt.Max, buckets)
	}
	return p.Pool.SendBatch(ctx, b).Close()
}

// groupCols returns the SQL expressions for the group-by labels.
func groupCols(by []string) ([]string, error) {
	cols := make([]string, len(by))
	for i, l := range by {
		switch {
		case l == "instance":
			cols[i] = "instance"
		case labelNameRe.MatchString(l):
			cols[i] = fmt.Sprintf("coalesce(labels->>'%s', '')", l)
		default:
			return nil, fmt.Errorf("invalid label %q", l)
		}
	}
	return cols, nil
}

func (p *Postgres) Aggregate(ctx context.Context, q AggQuery) ([]Group, error) {
	cols, err := groupCols(q.By)
	if err != nil {
		return nil, err
	}
	filter, _ := json.Marshal(orEmpty(q.Filter))
	args := []any{q.Name, q.From, q.To, filter}
	tExpr := "$2::timestamptz"
	if q.Step > 0 {
		args = append(args, q.Step)
		tExpr = "date_bin($5::interval, bucket, $2::timestamptz)"
	}
	sel := append([]string{tExpr}, cols...)
	groupBy := make([]string, len(sel))
	for i := range sel {
		groupBy[i] = fmt.Sprint(i + 1)
	}
	where := "name = $1 AND bucket >= $2 AND bucket < $3 AND labels @> $4::jsonb"

	groups := map[string]*Group{}
	var order []string
	point := func(t time.Time, vals []string) *Agg {
		labels := make(map[string]string, len(q.By))
		for i, l := range q.By {
			labels[l] = vals[i]
		}
		key := LabelsKey(labels)
		g := groups[key]
		if g == nil {
			g = &Group{Labels: labels}
			groups[key] = g
			order = append(order, key)
		}
		for i := range g.Points {
			if g.Points[i].T.Equal(t) {
				return &g.Points[i]
			}
		}
		g.Points = append(g.Points, Agg{T: t})
		return &g.Points[len(g.Points)-1]
	}

	rows, err := p.Pool.Query(ctx, fmt.Sprintf(`SELECT %s, sum(count)::bigint, sum(sum), max(max) FROM telemetry_metrics
		WHERE %s GROUP BY %s ORDER BY 1`, strings.Join(sel, ", "), where, strings.Join(groupBy, ", ")), args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t time.Time
		vals := make([]string, len(cols))
		var count int64
		var sum, max float64
		dst := []any{&t}
		for i := range vals {
			dst = append(dst, &vals[i])
		}
		if err := rows.Scan(append(dst, &count, &sum, &max)...); err != nil {
			rows.Close()
			return nil, err
		}
		a := point(t, vals)
		a.Count, a.Sum, a.Max = count, sum, max
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if q.Buckets {
		rows, err := p.Pool.Query(ctx, fmt.Sprintf(`SELECT %s, u.i, sum(u.c)::bigint
			FROM telemetry_metrics m CROSS JOIN LATERAL unnest(m.buckets) WITH ORDINALITY AS u(c, i)
			WHERE %s GROUP BY %s, u.i`, strings.Join(sel, ", "), where, strings.Join(groupBy, ", ")), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t time.Time
			vals := make([]string, len(cols))
			var idx, c int64
			dst := []any{&t}
			for i := range vals {
				dst = append(dst, &vals[i])
			}
			if err := rows.Scan(append(dst, &idx, &c)...); err != nil {
				rows.Close()
				return nil, err
			}
			a := point(t, vals)
			if a.Buckets == nil {
				a.Buckets = make([]int64, len(Bounds)+1)
			}
			if i := int(idx) - 1; i >= 0 && i < len(a.Buckets) {
				a.Buckets[i] += c
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]Group, 0, len(order))
	for _, k := range order {
		out = append(out, *groups[k])
	}
	return out, nil
}

// deleteBatches runs a batched DELETE until it removes fewer rows than a batch.
func (p *Postgres) deleteBatches(ctx context.Context, sql string, args ...any) (int64, error) {
	var total int64
	for ctx.Err() == nil {
		tag, err := p.Pool.Exec(ctx, sql, args...)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < pruneBatch {
			break
		}
	}
	return total, ctx.Err()
}

func (p *Postgres) PruneMetrics(ctx context.Context, before time.Time) (int64, error) {
	return p.deleteBatches(ctx, `DELETE FROM telemetry_metrics WHERE ctid = ANY(ARRAY(
		SELECT ctid FROM telemetry_metrics WHERE bucket < $1 LIMIT $2))`, before, pruneBatch)
}

func (p *Postgres) Usage(ctx context.Context) (Usage, error) {
	u := Usage{Kind: p.Kind()}
	err := p.Pool.QueryRow(ctx, `SELECT count(*), pg_total_relation_size('telemetry_metrics'::regclass), min(bucket) FROM telemetry_metrics`).
		Scan(&u.Rows, &u.Bytes, &u.Oldest)
	return u, err
}

// ------------------------------------------------------------------ logs

// PostgresLogs stores captured log lines in telemetry_logs.
type PostgresLogs struct{ Pool *pgxpool.Pool }

func (p *PostgresLogs) Kind() string { return "postgres" }

func (p *PostgresLogs) WriteLogs(ctx context.Context, logs []LogEntry) error {
	_, err := p.Pool.CopyFrom(ctx, pgx.Identifier{"telemetry_logs"},
		[]string{"ts", "level", "logger", "message", "caller", "instance", "fields"},
		pgx.CopyFromSlice(len(logs), func(i int) ([]any, error) {
			l := logs[i]
			f, err := json.Marshal(orEmptyAny(l.Fields))
			if err != nil {
				f = []byte(`{}`)
			}
			return []any{l.Time, l.Level, l.Logger, strings.ToValidUTF8(l.Message, "?"), l.Caller, l.Instance, f}, nil
		}))
	return err
}

func orEmptyAny(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func likePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

func (p *PostgresLogs) QueryLogs(ctx context.Context, q LogQuery) ([]LogEntry, error) {
	args := []any{q.From, q.To}
	where := []string{"ts >= $1", "ts < $2"}
	if len(q.Levels) > 0 {
		args = append(args, q.Levels)
		where = append(where, fmt.Sprintf("level = ANY($%d)", len(args)))
	}
	if t := strings.TrimSpace(q.Text); t != "" {
		args = append(args, likePattern(t))
		where = append(where, fmt.Sprintf("(message ILIKE $%[1]d OR logger ILIKE $%[1]d OR fields::text ILIKE $%[1]d)", len(args)))
	}
	if q.Before > 0 {
		args = append(args, q.Before)
		where = append(where, fmt.Sprintf("id < $%d", len(args)))
	}
	args = append(args, q.Limit)
	rows, err := p.Pool.Query(ctx, fmt.Sprintf(`SELECT id, ts, level, logger, message, caller, instance, fields FROM telemetry_logs
		WHERE %s ORDER BY id DESC LIMIT $%d`, strings.Join(where, " AND "), len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LogEntry{}
	for rows.Next() {
		var l LogEntry
		if err := rows.Scan(&l.ID, &l.Time, &l.Level, &l.Logger, &l.Message, &l.Caller, &l.Instance, &l.Fields); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (p *PostgresLogs) LogCounts(ctx context.Context, from, to time.Time, step time.Duration) ([]Group, error) {
	rows, err := p.Pool.Query(ctx, `SELECT date_bin($3::interval, ts, $1::timestamptz) AS t, level, count(*)
		FROM telemetry_logs WHERE ts >= $1 AND ts < $2 GROUP BY 1, 2 ORDER BY 1`, from, to, step)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byLevel := map[string]*Group{}
	var order []string
	for rows.Next() {
		var t time.Time
		var level string
		var n int64
		if err := rows.Scan(&t, &level, &n); err != nil {
			return nil, err
		}
		g := byLevel[level]
		if g == nil {
			g = &Group{Labels: map[string]string{"level": level}}
			byLevel[level] = g
			order = append(order, level)
		}
		g.Points = append(g.Points, Agg{T: t, Count: n})
	}
	out := make([]Group, 0, len(order))
	for _, l := range order {
		out = append(out, *byLevel[l])
	}
	return out, rows.Err()
}

func (p *PostgresLogs) PruneLogs(ctx context.Context, before time.Time, maxRows int) (int64, error) {
	pg := &Postgres{Pool: p.Pool}
	n, err := pg.deleteBatches(ctx, `DELETE FROM telemetry_logs WHERE id IN (
		SELECT id FROM telemetry_logs WHERE ts < $1 ORDER BY id LIMIT $2)`, before, pruneBatch)
	if err != nil || maxRows <= 0 {
		return n, err
	}
	// row cap: keep the newest maxRows lines
	var cutoff int64
	err = p.Pool.QueryRow(ctx, `SELECT id FROM telemetry_logs ORDER BY id DESC OFFSET $1 LIMIT 1`, maxRows).Scan(&cutoff)
	if errors.Is(err, pgx.ErrNoRows) {
		return n, nil
	}
	if err != nil {
		return n, err
	}
	m, err := pg.deleteBatches(ctx, `DELETE FROM telemetry_logs WHERE id IN (
		SELECT id FROM telemetry_logs WHERE id <= $1 ORDER BY id LIMIT $2)`, cutoff, pruneBatch)
	return n + m, err
}

func (p *PostgresLogs) Usage(ctx context.Context) (Usage, error) {
	u := Usage{Kind: p.Kind()}
	err := p.Pool.QueryRow(ctx, `SELECT count(*), pg_total_relation_size('telemetry_logs'::regclass), min(ts) FROM telemetry_logs`).
		Scan(&u.Rows, &u.Bytes, &u.Oldest)
	return u, err
}

// ------------------------------------------------------------------ settings

// SettingsStore reads and writes the telemetry_settings row.
type SettingsStore struct{ Pool *pgxpool.Pool }

// StoredSettings is the settings row (0 / "" = env default).
type StoredSettings struct {
	RetentionHours int        `json:"retention_hours"`
	LogLevel       string     `json:"log_level"`
	UpdatedBy      string     `json:"updated_by,omitempty"`
	UpdatedAt      time.Time  `json:"updated_at"`
	LastPrunedAt   *time.Time `json:"last_pruned_at,omitempty"`
	LastPrunedRows int64      `json:"last_pruned_rows"`
}

func (s *SettingsStore) Get(ctx context.Context) (StoredSettings, error) {
	var st StoredSettings
	err := s.Pool.QueryRow(ctx, `SELECT coalesce(retention_hours, 0), coalesce(log_level, ''), updated_by, updated_at, last_pruned_at, last_pruned_rows
		FROM telemetry_settings WHERE id = 1`).Scan(&st.RetentionHours, &st.LogLevel, &st.UpdatedBy, &st.UpdatedAt, &st.LastPrunedAt, &st.LastPrunedRows)
	if errors.Is(err, pgx.ErrNoRows) {
		return StoredSettings{}, nil
	}
	return st, err
}

// Save stores overrides; 0 / "" resets to the env default.
func (s *SettingsStore) Save(ctx context.Context, retentionHours int, level, by string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO telemetry_settings (id, retention_hours, log_level, updated_by, updated_at)
		VALUES (1, NULLIF($1, 0), NULLIF($2, ''), $3, now())
		ON CONFLICT (id) DO UPDATE SET retention_hours = EXCLUDED.retention_hours, log_level = EXCLUDED.log_level,
		  updated_by = EXCLUDED.updated_by, updated_at = now()`, retentionHours, level, by)
	return err
}

func (s *SettingsStore) MarkPruned(ctx context.Context, rows int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE telemetry_settings SET last_pruned_at = now(), last_pruned_rows = $1 WHERE id = 1`, rows)
	return err
}
