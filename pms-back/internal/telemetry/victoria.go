package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Victoria writes metrics to VictoriaMetrics (Prometheus text import) and
// reads them back with MetricsQL. Each flush is written as a sample at the
// flush time holding that interval's deltas, so a step's total is
// sum_over_time(...[step]). Retention is VictoriaMetrics' -retentionPeriod.
//
// Series (prefix pms_): <name>_count, <name>_sum, <name>_max, and for
// histograms <name>_bucket{le="..."} (cumulative per flush, Prometheus style).
type Victoria struct {
	URL    string // e.g. http://localhost:8428
	Client *http.Client
}

func (v *Victoria) Kind() string { return "victoriametrics" }

func (v *Victoria) client() *http.Client {
	if v.Client != nil {
		return v.Client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func promName(name, suffix string) string { return "pms_" + name + "_" + suffix }

func promLabels(l map[string]string, extra ...string) string {
	all := maps.Clone(orEmpty(l))
	for i := 0; i+1 < len(extra); i += 2 {
		all[extra[i]] = extra[i+1]
	}
	keys := slices.Sorted(maps.Keys(all))
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(all[k]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func fmtFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// WriteMetrics sends one Prometheus text import request per flush.
func (v *Victoria) WriteMetrics(ctx context.Context, instance string, points []Point) error {
	var b bytes.Buffer
	for _, p := range points {
		ts := strconv.FormatInt(p.Time.UnixMilli(), 10)
		lbl := promLabels(p.Labels, "instance", instance)
		fmt.Fprintf(&b, "%s%s %d %s\n", promName(p.Name, "count"), lbl, p.Count, ts)
		fmt.Fprintf(&b, "%s%s %s %s\n", promName(p.Name, "sum"), lbl, fmtFloat(p.Sum), ts)
		fmt.Fprintf(&b, "%s%s %s %s\n", promName(p.Name, "max"), lbl, fmtFloat(p.Max), ts)
		if p.Kind == Histogram && len(p.Buckets) == len(Bounds)+1 {
			var cum int64
			for i, c := range p.Buckets {
				cum += c
				le := "+Inf"
				if i < len(Bounds) {
					le = fmtFloat(Bounds[i])
				}
				fmt.Fprintf(&b, "%s%s %d %s\n", promName(p.Name, "bucket"), promLabels(p.Labels, "instance", instance, "le", le), cum, ts)
			}
		}
	}
	return v.post(ctx, "/api/v1/import/prometheus", "text/plain", &b)
}

func (v *Victoria) post(ctx context.Context, path, ctype string, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(v.URL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", ctype)
	res, err := v.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("%s: HTTP %d: %s", path, res.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, res.Body)
	return nil
}

type promResult struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		Result []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
			Value  [2]any            `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

type sample struct {
	labels map[string]string
	t      time.Time
	v      float64
}

// query runs an instant (step 0, at q.To) or range query.
func (v *Victoria) query(ctx context.Context, expr string, q AggQuery) ([]sample, error) {
	// nocache: the page asks for ranges ending "now"; skip the rollup cache so
	// an answer never misses the newest flushes. New samples still become
	// searchable only a few seconds after ingestion (VictoriaMetrics buffers).
	params := url.Values{"query": {expr}, "nocache": {"1"}}
	path := "/api/v1/query"
	if q.Step > 0 {
		path = "/api/v1/query_range"
		// a value at t covers (t-step, t]: ask for the step ends
		params.Set("start", strconv.FormatInt(q.From.Add(q.Step).Unix(), 10))
		params.Set("end", strconv.FormatInt(q.To.Unix(), 10))
		params.Set("step", strconv.FormatInt(int64(q.Step.Seconds()), 10)+"s")
	} else {
		params.Set("time", strconv.FormatInt(q.To.Unix(), 10))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(v.URL, "/")+path, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := v.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var pr promResult
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&pr); err != nil {
		return nil, fmt.Errorf("victoriametrics: %s: %w", path, err)
	}
	if pr.Status != "success" {
		return nil, fmt.Errorf("victoriametrics: %s", pr.Error)
	}
	var out []sample
	add := func(m map[string]string, pair [2]any) {
		ts, _ := pair[0].(float64)
		s, _ := pair[1].(string)
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return
		}
		t := time.Unix(int64(ts), 0).UTC()
		if q.Step > 0 {
			t = t.Add(-q.Step) // report the step start, like Postgres
		} else {
			t = q.From
		}
		out = append(out, sample{labels: m, t: t, v: f})
	}
	for _, r := range pr.Data.Result {
		if q.Step > 0 {
			for _, pair := range r.Values {
				add(r.Metric, pair)
			}
		} else {
			add(r.Metric, r.Value)
		}
	}
	return out, nil
}

func (v *Victoria) selector(name, suffix string, filter map[string]string) string {
	if len(filter) == 0 {
		return promName(name, suffix)
	}
	return promName(name, suffix) + promLabels(filter)
}

func (v *Victoria) Aggregate(ctx context.Context, q AggQuery) ([]Group, error) {
	for _, l := range q.By {
		if !labelNameRe.MatchString(l) {
			return nil, fmt.Errorf("invalid label %q", l)
		}
	}
	window := q.Step
	if window <= 0 {
		window = q.To.Sub(q.From)
	}
	win := strconv.FormatInt(int64(window.Seconds()), 10) + "s"
	by := strings.Join(q.By, ",")
	groups := map[string]*Group{}
	var order []string
	at := func(s sample) *Agg {
		labels := make(map[string]string, len(q.By))
		for _, l := range q.By {
			labels[l] = s.labels[l]
		}
		key := LabelsKey(labels)
		g := groups[key]
		if g == nil {
			g = &Group{Labels: labels}
			groups[key] = g
			order = append(order, key)
		}
		for i := range g.Points {
			if g.Points[i].T.Equal(s.t) {
				return &g.Points[i]
			}
		}
		g.Points = append(g.Points, Agg{T: s.t})
		return &g.Points[len(g.Points)-1]
	}
	run := func(agg, fn, suffix string, extraBy string, set func(*Agg, sample)) error {
		b := by
		if extraBy != "" {
			b = strings.Trim(b+","+extraBy, ",")
		}
		expr := fmt.Sprintf("%s by (%s) (%s(%s[%s]))", agg, b, fn, v.selector(q.Name, suffix, q.Filter), win)
		samples, err := v.query(ctx, expr, q)
		if err != nil {
			return err
		}
		for _, s := range samples {
			set(at(s), s)
		}
		return nil
	}
	if err := run("sum", "sum_over_time", "count", "", func(a *Agg, s sample) { a.Count = int64(s.v) }); err != nil {
		return nil, err
	}
	if err := run("sum", "sum_over_time", "sum", "", func(a *Agg, s sample) { a.Sum = s.v }); err != nil {
		return nil, err
	}
	if err := run("max", "max_over_time", "max", "", func(a *Agg, s sample) { a.Max = s.v }); err != nil {
		return nil, err
	}
	if q.Buckets {
		cum := map[*Agg][]float64{}
		err := run("sum", "sum_over_time", "bucket", "le", func(a *Agg, s sample) {
			idx := len(Bounds)
			if le := s.labels["le"]; le != "+Inf" {
				f, err := strconv.ParseFloat(le, 64)
				if err != nil {
					return
				}
				i, found := slices.BinarySearch(Bounds, f)
				if !found {
					return
				}
				idx = i
			}
			if cum[a] == nil {
				cum[a] = make([]float64, len(Bounds)+1)
			}
			cum[a][idx] = s.v
		})
		if err != nil {
			return nil, err
		}
		for a, c := range cum { // cumulative → per bucket
			a.Buckets = make([]int64, len(c))
			prev := 0.0
			for i, x := range c {
				a.Buckets[i] = max(0, int64(x-prev))
				prev = max(prev, x)
			}
		}
	}
	out := make([]Group, 0, len(order))
	for _, k := range order {
		g := groups[k]
		slices.SortFunc(g.Points, func(a, b Agg) int { return a.T.Compare(b.T) })
		out = append(out, *g)
	}
	return out, nil
}

func (v *Victoria) PruneMetrics(context.Context, time.Time) (int64, error) { return 0, nil }

func (v *Victoria) Usage(context.Context) (Usage, error) {
	return Usage{Kind: v.Kind(), ExternalRetention: true, Endpoint: redactURL(v.URL)}, nil
}

// redactURL drops credentials and query from a URL before it is shown.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	u.User, u.RawQuery = nil, ""
	return u.String()
}

// ------------------------------------------------------------------ logs

// VictoriaLogs stores log lines in VictoriaLogs (JSON lines ingestion,
// LogsQL queries). Retention is VictoriaLogs' -retentionPeriod.
type VictoriaLogs struct {
	URL    string // e.g. http://localhost:9428
	Client *http.Client
}

func (v *VictoriaLogs) Kind() string { return "victorialogs" }

func (v *VictoriaLogs) client() *http.Client {
	if v.Client != nil {
		return v.Client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (v *VictoriaLogs) WriteLogs(ctx context.Context, logs []LogEntry) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, l := range logs {
		f, _ := json.Marshal(orEmptyAny(l.Fields))
		_ = enc.Encode(map[string]any{"_time": l.Time.Format(time.RFC3339Nano), "_msg": l.Message, "level": l.Level,
			"logger": l.Logger, "caller": l.Caller, "instance": l.Instance, "fields": string(f)})
	}
	vm := &Victoria{URL: v.URL, Client: v.client()}
	return vm.post(ctx, "/insert/jsonline?_stream_fields=instance,level", "application/stream+json", &b)
}

// logsqlQuote quotes a LogsQL phrase.
func logsqlQuote(s string) string { return strconv.Quote(s) }

func (v *VictoriaLogs) timeFilter(from, to time.Time) string {
	return fmt.Sprintf("_time:[%s, %s)", from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
}

func (v *VictoriaLogs) select_(ctx context.Context, query string, limit int, each func(map[string]any)) error {
	params := url.Values{"query": {query}}
	if limit > 0 {
		params.Set("limit", strconv.Itoa(limit))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(v.URL, "/")+"/select/logsql/query",
		strings.NewReader(params.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := v.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("victorialogs: HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	sc := bufio.NewScanner(io.LimitReader(res.Body, 64<<20))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) == nil {
			each(m)
		}
	}
	return sc.Err()
}

func (v *VictoriaLogs) QueryLogs(ctx context.Context, q LogQuery) ([]LogEntry, error) {
	parts := []string{v.timeFilter(q.From, q.To)}
	if len(q.Levels) > 0 {
		quoted := make([]string, len(q.Levels))
		for i, l := range q.Levels {
			quoted[i] = logsqlQuote(l)
		}
		parts = append(parts, "level:in("+strings.Join(quoted, ",")+")")
	}
	if t := strings.TrimSpace(q.Text); t != "" {
		// case-insensitive substring of the message, logger or fields (same as
		// Postgres ILIKE); a bare LogsQL filter would only search _msg, by word
		re := logsqlQuote("(?i)" + regexp.QuoteMeta(t))
		parts = append(parts, fmt.Sprintf("(_msg:~%[1]s or logger:~%[1]s or fields:~%[1]s)", re))
	}
	query := strings.Join(parts, " ") + fmt.Sprintf(" | sort by (_time desc) | limit %d", q.Limit)
	out := []LogEntry{}
	err := v.select_(ctx, query, 0, func(m map[string]any) {
		l := LogEntry{Message: str(m["_msg"]), Level: str(m["level"]), Logger: str(m["logger"]), Caller: str(m["caller"]),
			Instance: str(m["instance"])}
		l.Time, _ = time.Parse(time.RFC3339Nano, str(m["_time"]))
		if f := str(m["fields"]); f != "" {
			_ = json.Unmarshal([]byte(f), &l.Fields)
		}
		out = append(out, l)
	})
	return out, err
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func (v *VictoriaLogs) LogCounts(ctx context.Context, from, to time.Time, step time.Duration) ([]Group, error) {
	query := fmt.Sprintf("%s | stats by (_time:%ds, level) count() as hits", v.timeFilter(from, to), int64(step.Seconds()))
	byLevel := map[string]*Group{}
	var order []string
	err := v.select_(ctx, query, 0, func(m map[string]any) {
		t, err := time.Parse(time.RFC3339Nano, str(m["_time"]))
		if err != nil {
			return
		}
		n, _ := strconv.ParseInt(str(m["hits"]), 10, 64)
		level := str(m["level"])
		g := byLevel[level]
		if g == nil {
			g = &Group{Labels: map[string]string{"level": level}}
			byLevel[level] = g
			order = append(order, level)
		}
		g.Points = append(g.Points, Agg{T: t.UTC(), Count: n})
	})
	out := make([]Group, 0, len(order))
	for _, l := range order {
		g := byLevel[l]
		slices.SortFunc(g.Points, func(a, b Agg) int { return a.T.Compare(b.T) })
		out = append(out, *g)
	}
	return out, err
}

func (v *VictoriaLogs) PruneLogs(context.Context, time.Time, int) (int64, error) { return 0, nil }

func (v *VictoriaLogs) Usage(context.Context) (Usage, error) {
	return Usage{Kind: v.Kind(), ExternalRetention: true, Endpoint: redactURL(v.URL)}, nil
}
