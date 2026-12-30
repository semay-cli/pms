// Package telemetry collects the server's own metrics (HTTP requests, stage
// executions, order lifecycle events, engine messages, runtime and DB pool
// gauges) and captured log lines, and stores them for the Monitoring page.
//
// Metrics are aggregated in memory per series and flushed every
// FlushInterval. Storage is pluggable: Postgres (default, tables
// telemetry_metrics / telemetry_logs) or VictoriaMetrics + VictoriaLogs.
// Retention is enforced by the pruner (Postgres) or by Victoria's own
// -retentionPeriod. Recording never blocks the caller and never fails a
// request: a full buffer drops data and counts the drop.
//
// Every method of a nil *Recorder is a no-op, so callers need no checks.
package telemetry

import (
	"context"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Bounds are the histogram bucket upper bounds in milliseconds. A histogram
// point has len(Bounds)+1 buckets; the last one is +Inf.
var Bounds = []float64{5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000}

// Kind of a metric series.
type Kind string

const (
	Counter   Kind = "counter"
	Histogram Kind = "histogram"
	Gauge     Kind = "gauge"
)

// Metric names recorded by the server.
const (
	MetricHTTP     = "http_requests"    // histogram ms: method, route, status (2xx..5xx)
	MetricStage    = "stage_executions" // histogram ms: workflow, stage, type, result
	MetricMessages = "engine_messages"  // histogram ms: type, result (ok|error)
	MetricEvents   = "order_events"     // counter: event, workflow, channel
)

// Point is one aggregated series sample, as written to a store.
type Point struct {
	Name    string
	Kind    Kind
	Labels  map[string]string
	Bucket  time.Time // the minute it belongs to (Postgres key)
	Time    time.Time // flush time (Victoria sample timestamp)
	Count   int64
	Sum     float64
	Max     float64
	Buckets []int64 // histograms only, non-cumulative, len(Bounds)+1
}

// LogEntry is one captured log line.
type LogEntry struct {
	ID       int64          `json:"id,omitempty"`
	Time     time.Time      `json:"ts"`
	Level    string         `json:"level"`
	Logger   string         `json:"logger,omitempty"`
	Message  string         `json:"message"`
	Caller   string         `json:"caller,omitempty"`
	Instance string         `json:"instance,omitempty"`
	Fields   map[string]any `json:"fields,omitempty"`
}

// Options configure a Recorder.
type Options struct {
	Instance      string        // label for this process, e.g. host:all
	Retention     time.Duration // default retention (env); the UI may override
	FlushInterval time.Duration
	LogLevel      string // minimum captured level: debug|info|warn|error
	LogMaxRows    int    // Postgres: keep at most this many log rows (0 = no cap)
	LogBuffer     int    // max log lines held in memory between flushes
}

// Recorder aggregates metrics and buffers log lines until the next flush.
type Recorder struct {
	opts Options

	mu  sync.Mutex
	acc map[string]*accum
	// cum holds totals since start for GET /metrics (Prometheus scrapes
	// cumulative counters); acc holds the delta since the last flush.
	cum map[string]*accum
	fmu sync.Mutex // one flush at a time (concurrent upserts of the same rows could deadlock)

	gmu    sync.Mutex
	gauges []GaugeFunc

	lmu      sync.Mutex
	logs     []LogEntry
	dropped  atomic.Int64
	logLevel zap.AtomicLevel

	retention atomic.Int64 // effective retention (ns)

	metrics  MetricStore
	logStore LogStore
	settings *SettingsStore
	log      *zap.Logger // internal logger: never captured (no feedback loop)

	lastErr atomic.Int64 // unix seconds of the last reported write error
	done    chan struct{}
}

type accum struct {
	name    string
	kind    Kind
	labels  map[string]string
	count   int64
	sum     float64
	max     float64
	buckets []int64
}

// GaugeFunc reports gauge values at flush time.
type GaugeFunc func() []GaugeValue

// GaugeValue is one gauge sample.
type GaugeValue struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// New returns a recorder that buffers until Start is called.
func New(opts Options) *Recorder {
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = 15 * time.Second
	}
	if opts.Retention <= 0 {
		opts.Retention = 48 * time.Hour
	}
	if opts.LogBuffer <= 0 {
		opts.LogBuffer = 10000
	}
	r := &Recorder{opts: opts, acc: map[string]*accum{}, logLevel: zap.NewAtomicLevelAt(parseLevel(opts.LogLevel, zapcore.InfoLevel)),
		log: zap.NewNop(), done: make(chan struct{})}
	r.retention.Store(int64(opts.Retention))
	return r
}

func parseLevel(s string, def zapcore.Level) zapcore.Level {
	l, err := zapcore.ParseLevel(strings.ToLower(strings.TrimSpace(s)))
	if err != nil || s == "" {
		return def
	}
	return l
}

// Instance is this process's label.
func (r *Recorder) Instance() string {
	if r == nil {
		return ""
	}
	return r.opts.Instance
}

// Observe adds one duration (ms) to a histogram. labels are key/value pairs.
func (r *Recorder) Observe(name string, ms float64, labels ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, c := r.series(name, Histogram, labels)
	if a == nil {
		return
	}
	b := bucketIndex(ms)
	for _, x := range []*accum{a, c} {
		x.count++
		x.sum += ms
		x.max = math.Max(x.max, ms)
		x.buckets[b]++
	}
}

// Inc adds one to a counter.
func (r *Recorder) Inc(name string, labels ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, c := r.series(name, Counter, labels); a != nil {
		a.count++
		c.count++
	}
}

// AddGauge registers a gauge source sampled at every flush.
func (r *Recorder) AddGauge(f GaugeFunc) {
	if r == nil {
		return
	}
	r.gmu.Lock()
	r.gauges = append(r.gauges, f)
	r.gmu.Unlock()
}

// series finds or creates a series (delta and cumulative); the caller holds r.mu.
func (r *Recorder) series(name string, kind Kind, kv []string) (*accum, *accum) {
	labels := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		// copies: callers may pass zero-copy strings (fiber) whose bytes are reused
		labels[strings.Clone(kv[i])] = strings.Clone(truncate(kv[i+1], 200))
	}
	key := name + "|" + LabelsKey(labels)
	mk := func() *accum {
		a := &accum{name: name, kind: kind, labels: labels}
		if kind == Histogram {
			a.buckets = make([]int64, len(Bounds)+1)
		}
		return a
	}
	c := r.cum[key]
	if c == nil {
		if len(r.cum) > 20000 { // cardinality guard
			return nil, nil
		}
		if r.cum == nil {
			r.cum = map[string]*accum{}
		}
		c = mk()
		r.cum[key] = c
	}
	a := r.acc[key]
	if a == nil {
		a = mk()
		r.acc[key] = a
	}
	return a, c
}

func bucketIndex(ms float64) int {
	i, _ := slices.BinarySearch(Bounds, ms) // first bound >= ms
	return i
}

// LabelsKey is the canonical, sorted "k=v,k=v" form of a label set.
func LabelsKey(l map[string]string) string {
	keys := slices.Sorted(maps.Keys(l))
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(l[k])
	}
	return b.String()
}

// StatusClass maps 204 → "2xx".
func StatusClass(code int) string { return fmt.Sprintf("%dxx", code/100) }

// ------------------------------------------------------------------ lifecycle

// Stores wires the backends. Settings always live in Postgres.
type Stores struct {
	Metrics  MetricStore
	Logs     LogStore
	Settings *SettingsStore
}

// Start begins flushing and pruning. The returned function performs a final
// flush and must be called before the stores are closed.
func (r *Recorder) Start(ctx context.Context, st Stores, internal *zap.Logger) func() {
	if r == nil {
		return func() {}
	}
	r.metrics, r.logStore, r.settings = st.Metrics, st.Logs, st.Settings
	if internal != nil {
		r.log = internal
	}
	r.reloadSettings(ctx)
	loopCtx, cancel := context.WithCancel(ctx)
	go r.loop(loopCtx)
	return func() {
		cancel()
		<-r.done
		fctx, c := context.WithTimeout(context.Background(), 3*time.Second)
		defer c()
		r.Flush(fctx)
	}
}

func (r *Recorder) loop(ctx context.Context) {
	defer close(r.done)
	flush := time.NewTicker(r.opts.FlushInterval)
	settings := time.NewTicker(time.Minute)
	prune := time.NewTicker(10 * time.Minute)
	defer flush.Stop()
	defer settings.Stop()
	defer prune.Stop()
	r.Prune(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			r.Flush(ctx)
		case <-settings.C:
			r.reloadSettings(ctx)
		case <-prune.C:
			r.Prune(ctx)
		}
	}
}

// Flush writes everything aggregated since the last flush.
func (r *Recorder) Flush(ctx context.Context) {
	if r == nil || r.metrics == nil {
		return
	}
	r.fmu.Lock()
	defer r.fmu.Unlock()
	now := time.Now().UTC()
	minute := now.Truncate(time.Minute)
	r.mu.Lock()
	acc := r.acc
	r.acc = make(map[string]*accum, len(acc))
	points := make([]Point, 0, len(acc)+8)
	for _, a := range acc {
		points = append(points, Point{Name: a.name, Kind: a.kind, Labels: a.labels, Bucket: minute, Time: now,
			Count: a.count, Sum: a.sum, Max: a.max, Buckets: a.buckets})
	}
	r.mu.Unlock()
	r.gmu.Lock()
	gauges := slices.Clone(r.gauges)
	r.gmu.Unlock()
	for _, g := range gauges {
		for _, v := range g() {
			points = append(points, Point{Name: v.Name, Kind: Gauge, Labels: orEmpty(v.Labels), Bucket: minute, Time: now,
				Count: 1, Sum: v.Value, Max: v.Value})
		}
	}
	if len(points) > 0 {
		if err := r.metrics.WriteMetrics(ctx, r.opts.Instance, points); err != nil {
			r.reportErr("telemetry: writing metrics failed (data for this interval is dropped)", err)
		}
	}

	r.lmu.Lock()
	logs := r.logs
	r.logs = nil
	r.lmu.Unlock()
	if len(logs) > 0 && r.logStore != nil {
		if err := r.logStore.WriteLogs(ctx, logs); err != nil {
			r.reportErr("telemetry: writing logs failed (lines are dropped)", err)
		}
	}
}

// reportErr logs a write failure at most once a minute (internal logger).
func (r *Recorder) reportErr(msg string, err error) {
	now := time.Now().Unix()
	if last := r.lastErr.Load(); now-last < 60 || !r.lastErr.CompareAndSwap(last, now) {
		return
	}
	r.log.Warn(msg, zap.Error(err))
}

func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// ------------------------------------------------------------------ settings

// Settings are the effective telemetry settings.
type Settings struct {
	RetentionHours int    `json:"retention_hours"`
	LogLevel       string `json:"log_level"`
}

// Retention is the effective retention.
func (r *Recorder) Retention() time.Duration {
	if r == nil {
		return 0
	}
	return time.Duration(r.retention.Load())
}

// LogLevel is the effective capture level.
func (r *Recorder) LogLevel() string {
	if r == nil {
		return ""
	}
	return r.logLevel.Level().String()
}

// Options returns the configuration the recorder was built with.
func (r *Recorder) Options() Options { return r.opts }

// Dropped is the number of log lines dropped because the buffer was full.
func (r *Recorder) Dropped() int64 {
	if r == nil {
		return 0
	}
	return r.dropped.Load()
}

// Backends names the active stores.
func (r *Recorder) Backends() (metrics, logs string) {
	if r == nil || r.metrics == nil {
		return "", ""
	}
	metrics = r.metrics.Kind()
	if r.logStore != nil {
		logs = r.logStore.Kind()
	}
	return
}

// MetricStore returns the metric backend (for queries).
func (r *Recorder) MetricStore() MetricStore { return r.metrics }

// LogStore returns the log backend (for queries).
func (r *Recorder) LogStore() LogStore { return r.logStore }

// SettingsStore returns the settings table accessor.
func (r *Recorder) SettingsStore() *SettingsStore { return r.settings }

// ApplySettings makes stored overrides effective (0 / "" = env default).
func (r *Recorder) ApplySettings(retentionHours int, level string) {
	ret := r.opts.Retention
	if retentionHours > 0 {
		ret = time.Duration(retentionHours) * time.Hour
	}
	r.retention.Store(int64(ret))
	r.logLevel.SetLevel(parseLevel(level, parseLevel(r.opts.LogLevel, zapcore.InfoLevel)))
}

func (r *Recorder) reloadSettings(ctx context.Context) {
	if r.settings == nil {
		return
	}
	s, err := r.settings.Get(ctx)
	if err != nil {
		r.reportErr("telemetry: reading settings failed", err)
		return
	}
	r.ApplySettings(s.RetentionHours, s.LogLevel)
}

// PruneResult reports what a prune deleted.
type PruneResult struct {
	Before         time.Time `json:"before"`
	MetricsDeleted int64     `json:"metrics_deleted"`
	LogsDeleted    int64     `json:"logs_deleted"`
}

// Prune deletes data older than the retention (and logs over LogMaxRows).
func (r *Recorder) Prune(ctx context.Context) PruneResult {
	if r == nil || r.metrics == nil {
		return PruneResult{}
	}
	res := PruneResult{Before: time.Now().Add(-r.Retention()).UTC()}
	var err error
	if res.MetricsDeleted, err = r.metrics.PruneMetrics(ctx, res.Before); err != nil && ctx.Err() == nil {
		r.reportErr("telemetry: pruning metrics failed", err)
	}
	if r.logStore != nil {
		if res.LogsDeleted, err = r.logStore.PruneLogs(ctx, res.Before, r.opts.LogMaxRows); err != nil && ctx.Err() == nil {
			r.reportErr("telemetry: pruning logs failed", err)
		}
	}
	if r.settings != nil && ctx.Err() == nil {
		_ = r.settings.MarkPruned(ctx, res.MetricsDeleted+res.LogsDeleted)
	}
	if n := res.MetricsDeleted + res.LogsDeleted; n > 0 {
		r.log.Info("telemetry pruned", zap.Int64("metrics_rows", res.MetricsDeleted), zap.Int64("log_rows", res.LogsDeleted),
			zap.Time("before", res.Before))
	}
	return res
}

var labelNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
