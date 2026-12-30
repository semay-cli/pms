package telemetry

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// Overview is everything the Monitoring page shows for one time range.
type Overview struct {
	From        time.Time           `json:"from"`
	To          time.Time           `json:"to"`
	StepSeconds int64               `json:"step_seconds"`
	Totals      map[string]float64  `json:"totals"`
	Series      map[string][]Series `json:"series"`
	Routes      []RouteRow          `json:"routes"`
	Stages      []StageRow          `json:"stages"`
	Workflows   []WorkflowEventsRow `json:"workflows"`
	Errors      map[string]string   `json:"errors,omitempty"` // panel → error (partial results)
	Instances   []string            `json:"instances"`
}

// Series is one chart line: points are [unix ms, value]; value is null where
// a gauge had no sample.
type Series struct {
	Labels map[string]string `json:"labels"`
	Points [][2]any          `json:"points"`
}

type RouteRow struct {
	Method string  `json:"method"`
	Route  string  `json:"route"`
	Count  int64   `json:"count"`
	Errors int64   `json:"errors"` // 5xx
	Client int64   `json:"client_errors"`
	AvgMS  float64 `json:"avg_ms"`
	P95MS  float64 `json:"p95_ms"`
	MaxMS  float64 `json:"max_ms"`
}

type StageRow struct {
	Workflow string  `json:"workflow"`
	Stage    string  `json:"stage"`
	Type     string  `json:"type"`
	Count    int64   `json:"count"`
	Failed   int64   `json:"failed"`
	AvgMS    float64 `json:"avg_ms"`
	P95MS    float64 `json:"p95_ms"`
	MaxMS    float64 `json:"max_ms"`
}

type WorkflowEventsRow struct {
	Workflow string           `json:"workflow"`
	Events   map[string]int64 `json:"events"`
}

// StepFor picks a step giving about 60 points (at least one minute).
func StepFor(r time.Duration) time.Duration {
	s := (r / 60).Truncate(time.Minute)
	if s < time.Minute {
		return time.Minute
	}
	return s
}

// Quantile estimates the q-quantile (0..1) from histogram buckets by linear
// interpolation inside the bucket; the open last bucket is capped by max.
func Quantile(q float64, buckets []int64, maxSeen float64) float64 {
	var total int64
	for _, c := range buckets {
		total += c
	}
	if total == 0 {
		return 0
	}
	rank := q * float64(total)
	var cum int64
	for i, c := range buckets {
		if c == 0 {
			cum += c
			continue
		}
		if float64(cum+c) >= rank {
			lower := 0.0
			if i > 0 {
				lower = Bounds[i-1]
			}
			upper := maxSeen
			if i < len(Bounds) {
				upper = Bounds[i]
			}
			upper = math.Min(upper, math.Max(maxSeen, lower))
			frac := (rank - float64(cum)) / float64(c)
			return round(lower + (upper-lower)*frac)
		}
		cum += c
	}
	return round(maxSeen)
}

func round(f float64) float64 { return math.Round(f*100) / 100 }

// BuildOverview queries every panel in parallel. A failing panel is reported
// in Errors and the rest is still returned.
func BuildOverview(ctx context.Context, ms MetricStore, ls LogStore, from, to time.Time) (*Overview, error) {
	if ms == nil {
		return nil, fmt.Errorf("telemetry is not started")
	}
	step := StepFor(to.Sub(from))
	from = from.Truncate(time.Minute)
	ov := &Overview{From: from, To: to, StepSeconds: int64(step.Seconds()), Totals: map[string]float64{}, Series: map[string][]Series{},
		Errors: map[string]string{}, Routes: []RouteRow{}, Stages: []StageRow{}, Workflows: []WorkflowEventsRow{}, Instances: []string{}}
	n := int(math.Ceil(float64(to.Sub(from)) / float64(step)))

	type panel struct {
		name string
		run  func(context.Context) error
	}
	agg := func(ctx context.Context, q AggQuery) ([]Group, error) {
		q.From, q.To = from, to
		return ms.Aggregate(ctx, q)
	}
	var (
		httpByStatus, httpTotal, stageByResult, stageTotal, events, routes, stages, wf, logs []Group
		gauges                                                                               = map[string][]Group{}
	)
	gaugeNames := []string{"go_goroutines", "go_heap_mb", "db_conns_in_use", "db_conns_total"}
	panels := []panel{
		{"http", func(ctx context.Context) (err error) {
			httpByStatus, err = agg(ctx, AggQuery{Name: MetricHTTP, By: []string{"status"}, Step: step})
			return
		}},
		{"http_latency", func(ctx context.Context) (err error) {
			httpTotal, err = agg(ctx, AggQuery{Name: MetricHTTP, Step: step, Buckets: true})
			return
		}},
		{"routes", func(ctx context.Context) (err error) {
			routes, err = agg(ctx, AggQuery{Name: MetricHTTP, By: []string{"method", "route", "status"}, Buckets: true})
			return
		}},
		{"stages", func(ctx context.Context) (err error) {
			stageByResult, err = agg(ctx, AggQuery{Name: MetricStage, By: []string{"result"}, Step: step})
			return
		}},
		{"stage_latency", func(ctx context.Context) (err error) {
			stageTotal, err = agg(ctx, AggQuery{Name: MetricStage, Step: step, Buckets: true})
			return
		}},
		{"stage_table", func(ctx context.Context) (err error) {
			stages, err = agg(ctx, AggQuery{Name: MetricStage, By: []string{"workflow", "stage", "type", "result"}, Buckets: true})
			return
		}},
		{"events", func(ctx context.Context) (err error) {
			events, err = agg(ctx, AggQuery{Name: MetricEvents, By: []string{"event"}, Step: step})
			return
		}},
		{"workflows", func(ctx context.Context) (err error) {
			wf, err = agg(ctx, AggQuery{Name: MetricEvents, By: []string{"workflow", "event"}})
			return
		}},
	}
	if ls != nil {
		panels = append(panels, panel{"logs", func(ctx context.Context) (err error) {
			logs, err = ls.LogCounts(ctx, from, to, step)
			return
		}})
	}
	gres := make([][]Group, len(gaugeNames))
	for i, g := range gaugeNames {
		panels = append(panels, panel{"runtime", func(ctx context.Context) (err error) {
			gres[i], err = agg(ctx, AggQuery{Name: g, By: []string{"instance"}, Step: step})
			return
		}})
	}
	errs := make([]error, len(panels))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, p := range panels {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = p.run(ctx)
		})
	}
	wg.Wait()
	for i, p := range panels {
		if errs[i] != nil {
			ov.Errors[p.name] = errs[i].Error()
		}
	}
	for i, g := range gaugeNames {
		gauges[g] = gres[i]
	}

	idx := func(t time.Time) int { return int(t.Sub(from) / step) }
	counts := func(gs []Group, val func(Agg) float64) []Series {
		out := make([]Series, 0, len(gs))
		for _, g := range gs {
			vals := make([]float64, n)
			for _, p := range g.Points {
				if i := idx(p.T); i >= 0 && i < n {
					vals[i] += val(p)
				}
			}
			s := Series{Labels: g.Labels, Points: make([][2]any, n)}
			for i := range vals {
				s.Points[i] = [2]any{from.Add(time.Duration(i) * step).UnixMilli(), round(vals[i])}
			}
			out = append(out, s)
		}
		slices.SortFunc(out, func(a, b Series) int { return strings.Compare(LabelsKey(a.Labels), LabelsKey(b.Labels)) })
		return out
	}
	count := func(a Agg) float64 { return float64(a.Count) }
	quantiles := func(gs []Group) []Series {
		var out []Series
		for _, q := range []struct {
			name string
			q    float64
		}{{"p50", 0.5}, {"p95", 0.95}, {"p99", 0.99}} {
			s := Series{Labels: map[string]string{"quantile": q.name}, Points: make([][2]any, n)}
			for i := range s.Points {
				s.Points[i] = [2]any{from.Add(time.Duration(i) * step).UnixMilli(), nil}
			}
			for _, g := range gs {
				for _, p := range g.Points {
					if i := idx(p.T); i >= 0 && i < n && p.Count > 0 {
						s.Points[i][1] = Quantile(q.q, p.Buckets, p.Max)
					}
				}
			}
			out = append(out, s)
		}
		return out
	}
	gaugeSeries := func(gs []Group) []Series {
		out := make([]Series, 0, len(gs))
		for _, g := range gs {
			s := Series{Labels: g.Labels, Points: make([][2]any, n)}
			for i := range s.Points {
				s.Points[i] = [2]any{from.Add(time.Duration(i) * step).UnixMilli(), nil}
			}
			for _, p := range g.Points {
				if i := idx(p.T); i >= 0 && i < n && p.Count > 0 {
					s.Points[i][1] = round(p.Sum / float64(p.Count))
				}
			}
			out = append(out, s)
		}
		return out
	}

	ov.Series["http_requests"] = counts(httpByStatus, count)
	ov.Series["http_latency"] = quantiles(httpTotal)
	ov.Series["stage_runs"] = counts(stageByResult, count)
	ov.Series["stage_latency"] = quantiles(stageTotal)
	ov.Series["order_events"] = counts(events, count)
	ov.Series["logs"] = counts(logs, count)
	instances := map[string]bool{}
	for g, gs := range gauges {
		ov.Series[g] = gaugeSeries(gs)
		for _, x := range gs {
			instances[x.Labels["instance"]] = true
		}
	}
	ov.Instances = slices.Sorted(func(yield func(string) bool) {
		for k := range instances {
			if !yield(k) {
				return
			}
		}
	})

	// totals
	sumGroups := func(gs []Group, keep func(map[string]string) bool) (cnt int64, merged Agg) {
		merged.Buckets = make([]int64, len(Bounds)+1)
		for _, g := range gs {
			if keep != nil && !keep(g.Labels) {
				continue
			}
			for _, p := range g.Points {
				cnt += p.Count
				merged.Count += p.Count
				merged.Sum += p.Sum
				merged.Max = math.Max(merged.Max, p.Max)
				for i := range p.Buckets {
					merged.Buckets[i] += p.Buckets[i]
				}
			}
		}
		return
	}
	reqs, _ := sumGroups(httpByStatus, nil)
	errs5, _ := sumGroups(httpByStatus, func(l map[string]string) bool { return l["status"] == "5xx" })
	errs4, _ := sumGroups(httpByStatus, func(l map[string]string) bool { return l["status"] == "4xx" })
	_, hAll := sumGroups(httpTotal, nil)
	runs, _ := sumGroups(stageByResult, nil)
	failed, _ := sumGroups(stageByResult, func(l map[string]string) bool { return l["result"] == "failed" })
	_, sAll := sumGroups(stageTotal, nil)
	t := ov.Totals
	t["http_requests"], t["http_5xx"], t["http_4xx"] = float64(reqs), float64(errs5), float64(errs4)
	t["http_p95_ms"], t["http_avg_ms"] = Quantile(0.95, hAll.Buckets, hAll.Max), avg(hAll)
	t["stage_runs"], t["stage_failed"] = float64(runs), float64(failed)
	t["stage_p95_ms"], t["stage_avg_ms"] = Quantile(0.95, sAll.Buckets, sAll.Max), avg(sAll)
	for _, g := range events {
		c, _ := sumGroups([]Group{g}, nil)
		t["events."+g.Labels["event"]] = float64(c)
	}
	for _, g := range logs {
		c, _ := sumGroups([]Group{g}, nil)
		t["logs."+g.Labels["level"]] = float64(c)
	}

	// routes: merge status classes per (method, route)
	type rk struct{ m, r string }
	rm := map[rk]*struct {
		row RouteRow
		agg Agg
	}{}
	for _, g := range routes {
		k := rk{g.Labels["method"], g.Labels["route"]}
		e := rm[k]
		if e == nil {
			e = &struct {
				row RouteRow
				agg Agg
			}{row: RouteRow{Method: k.m, Route: k.r}, agg: Agg{Buckets: make([]int64, len(Bounds)+1)}}
			rm[k] = e
		}
		c, a := sumGroups([]Group{g}, nil)
		e.row.Count += c
		switch g.Labels["status"] {
		case "5xx":
			e.row.Errors += c
		case "4xx":
			e.row.Client += c
		}
		mergeAgg(&e.agg, a)
	}
	for _, e := range rm {
		e.row.AvgMS, e.row.P95MS, e.row.MaxMS = avg(e.agg), Quantile(0.95, e.agg.Buckets, e.agg.Max), round(e.agg.Max)
		ov.Routes = append(ov.Routes, e.row)
	}
	slices.SortFunc(ov.Routes, func(a, b RouteRow) int { return int(b.Count - a.Count) })

	type sk struct{ w, s, t string }
	sm := map[sk]*struct {
		row StageRow
		agg Agg
	}{}
	for _, g := range stages {
		k := sk{g.Labels["workflow"], g.Labels["stage"], g.Labels["type"]}
		e := sm[k]
		if e == nil {
			e = &struct {
				row StageRow
				agg Agg
			}{row: StageRow{Workflow: k.w, Stage: k.s, Type: k.t}, agg: Agg{Buckets: make([]int64, len(Bounds)+1)}}
			sm[k] = e
		}
		c, a := sumGroups([]Group{g}, nil)
		e.row.Count += c
		if g.Labels["result"] == "failed" {
			e.row.Failed += c
		}
		mergeAgg(&e.agg, a)
	}
	for _, e := range sm {
		e.row.AvgMS, e.row.P95MS, e.row.MaxMS = avg(e.agg), Quantile(0.95, e.agg.Buckets, e.agg.Max), round(e.agg.Max)
		ov.Stages = append(ov.Stages, e.row)
	}
	slices.SortFunc(ov.Stages, func(a, b StageRow) int {
		if a.Failed != b.Failed {
			return int(b.Failed - a.Failed)
		}
		return int(b.Count - a.Count)
	})

	wm := map[string]*WorkflowEventsRow{}
	for _, g := range wf {
		w := g.Labels["workflow"]
		if w == "" {
			continue
		}
		r := wm[w]
		if r == nil {
			r = &WorkflowEventsRow{Workflow: w, Events: map[string]int64{}}
			wm[w] = r
		}
		c, _ := sumGroups([]Group{g}, nil)
		r.Events[g.Labels["event"]] += c
	}
	for _, r := range wm {
		ov.Workflows = append(ov.Workflows, *r)
	}
	slices.SortFunc(ov.Workflows, func(a, b WorkflowEventsRow) int { return strings.Compare(a.Workflow, b.Workflow) })
	return ov, nil
}

func mergeAgg(dst *Agg, a Agg) {
	dst.Count += a.Count
	dst.Sum += a.Sum
	dst.Max = math.Max(dst.Max, a.Max)
	for i := range a.Buckets {
		dst.Buckets[i] += a.Buckets[i]
	}
}

func avg(a Agg) float64 {
	if a.Count == 0 {
		return 0
	}
	return round(a.Sum / float64(a.Count))
}
