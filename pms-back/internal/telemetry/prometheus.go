package telemetry

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// WritePrometheus writes the totals since start in the Prometheus text
// exposition format (GET /metrics). Histograms are in seconds, as Prometheus
// conventions expect; counters end in _total; gauges are sampled now.
func (r *Recorder) WritePrometheus(w io.Writer) {
	if r == nil {
		return
	}
	r.mu.Lock()
	series := make([]accum, 0, len(r.cum))
	for _, a := range r.cum {
		cp := *a
		cp.buckets = slices.Clone(a.buckets)
		series = append(series, cp)
	}
	r.mu.Unlock()
	slices.SortFunc(series, func(a, b accum) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return strings.Compare(LabelsKey(a.labels), LabelsKey(b.labels))
	})
	inst := map[string]string{"instance_name": r.opts.Instance}
	typed := map[string]bool{}
	for _, a := range series {
		switch a.kind {
		case Counter:
			n := "pms_" + a.name + "_total"
			if !typed[n] {
				fmt.Fprintf(w, "# TYPE %s counter\n", n)
				typed[n] = true
			}
			fmt.Fprintf(w, "%s%s %d\n", n, expoLabels(a.labels, inst), a.count)
		case Histogram:
			n := "pms_" + a.name + "_seconds"
			if !typed[n] {
				fmt.Fprintf(w, "# TYPE %s histogram\n", n)
				typed[n] = true
			}
			var cumul int64
			for i, b := range Bounds {
				cumul += a.buckets[i]
				le := map[string]string{"le": strconv.FormatFloat(b/1000, 'g', -1, 64)}
				fmt.Fprintf(w, "%s_bucket%s %d\n", n, expoLabels(a.labels, inst, le), cumul)
			}
			fmt.Fprintf(w, "%s_bucket%s %d\n", n, expoLabels(a.labels, inst, map[string]string{"le": "+Inf"}), a.count)
			fmt.Fprintf(w, "%s_sum%s %g\n", n, expoLabels(a.labels, inst), a.sum/1000)
			fmt.Fprintf(w, "%s_count%s %d\n", n, expoLabels(a.labels, inst), a.count)
		}
	}
	r.gmu.Lock()
	gauges := slices.Clone(r.gauges)
	r.gmu.Unlock()
	for _, g := range gauges {
		for _, v := range g() {
			n := "pms_" + v.Name
			if !typed[n] {
				fmt.Fprintf(w, "# TYPE %s gauge\n", n)
				typed[n] = true
			}
			fmt.Fprintf(w, "%s%s %g\n", n, expoLabels(v.Labels, inst), v.Value)
		}
	}
	fmt.Fprintf(w, "# TYPE pms_log_lines_dropped_total counter\npms_log_lines_dropped_total%s %d\n", expoLabels(nil, inst), r.Dropped())
}

func expoLabels(sets ...map[string]string) string {
	all := map[string]string{}
	for _, s := range sets {
		maps.Copy(all, s)
	}
	if len(all) == 0 {
		return ""
	}
	keys := slices.Sorted(maps.Keys(all))
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(expoKey(k))
		b.WriteString(`="`)
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(all[k]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func expoKey(k string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, k)
}
