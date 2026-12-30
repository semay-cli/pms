package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// memStore keeps written points; Aggregate is unused here.
type memStore struct {
	mu     sync.Mutex
	points []Point
}

func (m *memStore) Kind() string { return "mem" }
func (m *memStore) WriteMetrics(_ context.Context, _ string, p []Point) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.points = append(m.points, p...)
	return nil
}
func (m *memStore) Aggregate(context.Context, AggQuery) ([]Group, error)   { return nil, nil }
func (m *memStore) PruneMetrics(context.Context, time.Time) (int64, error) { return 0, nil }
func (m *memStore) Usage(context.Context) (Usage, error)                   { return Usage{}, nil }

type memLogs struct{ lines []LogEntry }

func (m *memLogs) Kind() string { return "mem" }
func (m *memLogs) WriteLogs(_ context.Context, l []LogEntry) error {
	m.lines = append(m.lines, l...)
	return nil
}
func (m *memLogs) QueryLogs(context.Context, LogQuery) ([]LogEntry, error) { return m.lines, nil }
func (m *memLogs) LogCounts(context.Context, time.Time, time.Time, time.Duration) ([]Group, error) {
	return nil, nil
}
func (m *memLogs) PruneLogs(context.Context, time.Time, int) (int64, error) { return 0, nil }
func (m *memLogs) Usage(context.Context) (Usage, error)                     { return Usage{}, nil }

func TestRecorderAggregatesAndFlushes(t *testing.T) {
	r := New(Options{Instance: "test"})
	ms, ls := &memStore{}, &memLogs{}
	r.metrics, r.logStore = ms, ls
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() { r.Observe(MetricHTTP, float64(i), "route", "/x", "status", "2xx") })
	}
	wg.Wait()
	r.Inc(MetricEvents, "event", "order.created")
	r.Inc(MetricEvents, "event", "order.created")
	r.AddGauge(func() []GaugeValue { return []GaugeValue{{Name: "g", Value: 7}} })
	r.Flush(context.Background())

	byName := map[string]Point{}
	for _, p := range ms.points {
		byName[p.Name] = p
	}
	h := byName[MetricHTTP]
	if h.Count != 100 || h.Max != 99 || h.Sum != 4950 {
		t.Fatalf("histogram: %+v", h)
	}
	var n int64
	for _, c := range h.Buckets {
		n += c
	}
	if n != 100 || h.Buckets[0] != 6 { // 0..5 ms fall in the first bucket
		t.Fatalf("buckets: %v", h.Buckets)
	}
	if byName[MetricEvents].Count != 2 || byName["g"].Sum != 7 || byName["g"].Kind != Gauge {
		t.Fatalf("counter/gauge: %+v %+v", byName[MetricEvents], byName["g"])
	}
	ms.points = nil
	r.Flush(context.Background())
	for _, p := range ms.points {
		if p.Kind != Gauge {
			t.Fatalf("second flush must only carry gauges, got %+v", p)
		}
	}
}

func TestNilRecorderIsSafe(t *testing.T) {
	var r *Recorder
	r.Observe("x", 1)
	r.Inc("x")
	r.Flush(context.Background())
	r.Prune(context.Background())
	_ = zap.New(r.LogCore())
}

func TestLogCoreCapturesAtLevel(t *testing.T) {
	r := New(Options{Instance: "i1", LogLevel: "warn"})
	ls := &memLogs{}
	r.metrics, r.logStore = &memStore{}, ls
	log := zap.New(r.LogCore()).With(zap.String("service", "pms"), zap.String("request_id", "R1")).Named("engine")
	log.Info("not captured")
	log.Warn("stage failed", zap.String("stage", "credit"), zap.Int("attempt", 2))
	r.ApplySettings(0, "info")
	log.Info("now captured")
	r.Flush(context.Background())
	if len(ls.lines) != 2 {
		t.Fatalf("want 2 lines, got %+v", ls.lines)
	}
	l := ls.lines[0]
	if l.Level != "warn" || l.Logger != "engine" || l.Instance != "i1" || l.Fields["request_id"] != "R1" || l.Fields["stage"] != "credit" {
		t.Fatalf("entry: %+v", l)
	}
	if _, ok := l.Fields["service"]; ok {
		t.Fatal("static service field should be dropped")
	}
}

func TestLogBufferDropsWhenFull(t *testing.T) {
	r := New(Options{LogBuffer: 2, LogLevel: "info"})
	log := zap.New(r.LogCore())
	for range 5 {
		log.Info("x")
	}
	if r.Dropped() != 3 {
		t.Fatalf("dropped = %d", r.Dropped())
	}
}

func TestQuantile(t *testing.T) {
	b := make([]int64, len(Bounds)+1)
	b[bucketIndex(3)] = 90   // ≤5ms
	b[bucketIndex(400)] = 10 // 250..500ms
	if q := Quantile(0.5, b, 400); q > 5 {
		t.Fatalf("p50 = %v", q)
	}
	if q := Quantile(0.95, b, 400); q < 250 || q > 400 {
		t.Fatalf("p95 = %v", q)
	}
	b = make([]int64, len(Bounds)+1)
	b[len(Bounds)] = 1 // +Inf bucket is capped by the max seen
	if q := Quantile(0.99, b, 45000); q > 45000 || q < 30000 {
		t.Fatalf("p99 = %v", q)
	}
	if Quantile(0.5, make([]int64, len(Bounds)+1), 0) != 0 {
		t.Fatal("empty histogram")
	}
}

// fakeAgg answers Aggregate from fixed groups keyed by name.
type fakeAgg struct{ memStore }

func (f *fakeAgg) Aggregate(_ context.Context, q AggQuery) ([]Group, error) {
	b := make([]int64, len(Bounds)+1)
	b[bucketIndex(20)] = 8
	b[bucketIndex(800)] = 2
	switch {
	case q.Name == MetricHTTP && q.Step > 0 && len(q.By) == 1:
		return []Group{
			{Labels: map[string]string{"status": "2xx"}, Points: []Agg{{T: q.From, Count: 8}}},
			{Labels: map[string]string{"status": "5xx"}, Points: []Agg{{T: q.From.Add(q.Step), Count: 2}}},
		}, nil
	case q.Name == MetricHTTP && q.Step == 0:
		return []Group{
			{Labels: map[string]string{"method": "GET", "route": "/a", "status": "2xx"}, Points: []Agg{{T: q.From, Count: 8, Sum: 160, Max: 20, Buckets: b}}},
			{Labels: map[string]string{"method": "GET", "route": "/a", "status": "5xx"}, Points: []Agg{{T: q.From, Count: 2, Sum: 1600, Max: 800, Buckets: make([]int64, len(Bounds)+1)}}},
		}, nil
	case q.Name == MetricHTTP:
		return []Group{{Labels: map[string]string{}, Points: []Agg{{T: q.From, Count: 10, Sum: 1760, Max: 800, Buckets: b}}}}, nil
	case q.Name == "go_goroutines":
		return []Group{{Labels: map[string]string{"instance": "a"}, Points: []Agg{{T: q.From, Count: 4, Sum: 40}}}}, nil
	}
	return nil, nil
}

func TestBuildOverview(t *testing.T) {
	to := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ov, err := BuildOverview(context.Background(), &fakeAgg{}, nil, to.Add(-time.Hour), to)
	if err != nil {
		t.Fatal(err)
	}
	if ov.StepSeconds != 60 || len(ov.Series["http_requests"]) != 2 || len(ov.Series["http_requests"][0].Points) != 60 {
		t.Fatalf("series: step=%d %+v", ov.StepSeconds, ov.Series["http_requests"])
	}
	if ov.Totals["http_requests"] != 10 || ov.Totals["http_5xx"] != 2 {
		t.Fatalf("totals: %+v", ov.Totals)
	}
	if len(ov.Routes) != 1 || ov.Routes[0].Count != 10 || ov.Routes[0].Errors != 2 || ov.Routes[0].AvgMS != 176 || ov.Routes[0].MaxMS != 800 {
		t.Fatalf("routes: %+v", ov.Routes)
	}
	if g := ov.Series["go_goroutines"]; len(g) != 1 || g[0].Points[0][1] != 10.0 || g[0].Points[1][1] != nil {
		t.Fatalf("gauge average / gaps: %+v", g)
	}
	if len(ov.Instances) != 1 || ov.Instances[0] != "a" {
		t.Fatalf("instances: %v", ov.Instances)
	}
}

func TestVictoriaWriteAndQuery(t *testing.T) {
	var body string
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/import/prometheus":
			b, _ := io.ReadAll(r.Body)
			body = string(b)
		case "/api/v1/query_range":
			_ = r.ParseForm()
			q := r.PostForm.Get("query")
			queries = append(queries, q)
			start, _ := url.QueryUnescape(r.PostForm.Get("start"))
			var res string
			switch {
			case strings.Contains(q, "_bucket"):
				res = `[{"metric":{"route":"/a","le":"5"},"values":[[` + start + `,"3"]]},{"metric":{"route":"/a","le":"+Inf"},"values":[[` + start + `,"4"]]}]`
			default:
				res = `[{"metric":{"route":"/a"},"values":[[` + start + `,"4"]]}]`
			}
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":` + res + `}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	v := &Victoria{URL: srv.URL}
	now := time.Unix(1767268800, 0).UTC()
	b := make([]int64, len(Bounds)+1)
	b[0], b[len(Bounds)] = 3, 1
	err := v.WriteMetrics(context.Background(), "host:all", []Point{{Name: MetricHTTP, Kind: Histogram, Time: now,
		Labels: map[string]string{"route": `/a"b`}, Count: 4, Sum: 40000.5, Max: 40000, Buckets: b}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`pms_http_requests_count{instance="host:all",route="/a\"b"} 4 1767268800000`,
		`pms_http_requests_sum{instance="host:all",route="/a\"b"} 40000.5 1767268800000`,
		`pms_http_requests_bucket{instance="host:all",le="5",route="/a\"b"} 3 1767268800000`,
		`pms_http_requests_bucket{instance="host:all",le="+Inf",route="/a\"b"} 4 1767268800000`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in\n%s", want, body)
		}
	}

	groups, err := v.Aggregate(context.Background(), AggQuery{Name: MetricHTTP, By: []string{"route"}, From: now.Add(-time.Hour), To: now,
		Step: time.Minute, Buckets: true, Filter: map[string]string{"status": "5xx"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || len(groups[0].Points) != 1 {
		t.Fatalf("groups: %+v", groups)
	}
	p := groups[0].Points[0]
	if !p.T.Equal(now.Add(-time.Hour)) || p.Count != 4 || p.Buckets[0] != 3 || p.Buckets[len(Bounds)] != 1 {
		t.Fatalf("point: %+v", p)
	}
	if !strings.Contains(queries[0], `sum by (route) (sum_over_time(pms_http_requests_count{status="5xx"}[60s]))`) {
		t.Fatalf("query: %s", queries[0])
	}
}

func TestVictoriaLogs(t *testing.T) {
	var ingested []map[string]any
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/insert/jsonline":
			dec := json.NewDecoder(r.Body)
			for {
				var m map[string]any
				if dec.Decode(&m) != nil {
					break
				}
				ingested = append(ingested, m)
			}
		case "/select/logsql/query":
			_ = r.ParseForm()
			query = r.PostForm.Get("query")
			_, _ = w.Write([]byte(`{"_time":"2026-01-01T12:00:00Z","_msg":"boom","level":"error","logger":"engine","fields":"{\"order_id\":\"O1\"}"}` + "\n"))
		}
	}))
	defer srv.Close()
	v := &VictoriaLogs{URL: srv.URL}
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := v.WriteLogs(context.Background(), []LogEntry{{Time: at, Level: "error", Message: "boom", Fields: map[string]any{"order_id": "O1"}}}); err != nil {
		t.Fatal(err)
	}
	if len(ingested) != 1 || ingested[0]["_msg"] != "boom" || ingested[0]["level"] != "error" {
		t.Fatalf("ingested: %+v", ingested)
	}
	got, err := v.QueryLogs(context.Background(), LogQuery{From: at.Add(-time.Hour), To: at, Levels: []string{"error"}, Text: `a "b"`, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Fields["order_id"] != "O1" || !got[0].Time.Equal(at) {
		t.Fatalf("logs: %+v", got)
	}
	if !strings.Contains(query, `level:in("error")`) || !strings.Contains(query, `fields:~"(?i)a \"b\""`) || !strings.Contains(query, "| limit 50") {
		t.Fatalf("query: %s", query)
	}
}

func TestLevelsAtLeast(t *testing.T) {
	if l := LevelsAtLeast("warn"); l[0] != "warn" || len(l) != 5 {
		t.Fatal(l)
	}
	if LevelsAtLeast("nope") != nil {
		t.Fatal("unknown level")
	}
	_ = zapcore.InfoLevel
}
