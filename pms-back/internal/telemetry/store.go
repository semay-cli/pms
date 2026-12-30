package telemetry

import (
	"context"
	"time"
)

// MetricStore writes and aggregates metric points.
type MetricStore interface {
	Kind() string
	WriteMetrics(ctx context.Context, instance string, points []Point) error
	// Aggregate sums a series over [From, To) grouped by labels (or
	// "instance"), per Step, or one total per group when Step is 0.
	Aggregate(ctx context.Context, q AggQuery) ([]Group, error)
	// PruneMetrics deletes points older than before (no-op where the store
	// enforces its own retention).
	PruneMetrics(ctx context.Context, before time.Time) (int64, error)
	Usage(ctx context.Context) (Usage, error)
}

// LogStore writes and searches captured log lines.
type LogStore interface {
	Kind() string
	WriteLogs(ctx context.Context, logs []LogEntry) error
	QueryLogs(ctx context.Context, q LogQuery) ([]LogEntry, error)
	// LogCounts counts lines per step and level.
	LogCounts(ctx context.Context, from, to time.Time, step time.Duration) ([]Group, error)
	PruneLogs(ctx context.Context, before time.Time, maxRows int) (int64, error)
	Usage(ctx context.Context) (Usage, error)
}

// AggQuery selects one series.
type AggQuery struct {
	Name     string
	Filter   map[string]string
	By       []string // label names; "instance" groups by process
	From, To time.Time
	Step     time.Duration // 0 = one total per group
	Buckets  bool          // also sum histogram buckets
}

// Group is one label combination with its points.
type Group struct {
	Labels map[string]string
	Points []Agg
}

// Agg is the aggregate of one step (T = start of the step).
type Agg struct {
	T       time.Time
	Count   int64
	Sum     float64
	Max     float64
	Buckets []int64
}

// LogQuery filters captured logs, newest first.
type LogQuery struct {
	From, To time.Time
	Levels   []string // empty = all
	Text     string   // substring of the message or fields
	Before   int64    // Postgres cursor: only ids below this
	Limit    int
}

// Usage describes how much a store holds.
type Usage struct {
	Kind   string     `json:"kind"`
	Rows   int64      `json:"rows"`
	Bytes  int64      `json:"bytes"`
	Oldest *time.Time `json:"oldest,omitempty"`
	// Retention managed by the store itself (Victoria -retentionPeriod).
	ExternalRetention bool   `json:"external_retention,omitempty"`
	Endpoint          string `json:"endpoint,omitempty"`
}

// LevelsAtLeast lists zap level names at or above min.
func LevelsAtLeast(min string) []string {
	all := []string{"debug", "info", "warn", "error", "dpanic", "panic", "fatal"}
	for i, l := range all {
		if l == min {
			return all[i:]
		}
	}
	return nil
}
