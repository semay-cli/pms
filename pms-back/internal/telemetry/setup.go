package telemetry

import (
	"fmt"
	"os"
	"runtime"

	"github.com/jackc/pgx/v5/pgxpool"

	"pms/internal/config"
)

// NewFromConfig builds a recorder (or nil when telemetry is disabled).
func NewFromConfig(c config.TelemetryConfig, mode string) *Recorder {
	if !c.Enabled {
		return nil
	}
	inst := c.Instance
	if inst == "" {
		host, _ := os.Hostname()
		inst = host + ":" + mode
	}
	return New(Options{Instance: inst, Retention: c.Retention, FlushInterval: c.FlushInterval, LogLevel: c.LogLevel, LogMaxRows: c.LogMaxRows})
}

// OpenStores picks the backends: VictoriaMetrics when configured, otherwise
// Postgres. Logs go to VictoriaLogs only when its URL is set as well.
func OpenStores(c config.TelemetryConfig, pool *pgxpool.Pool) (Stores, error) {
	st := Stores{Settings: &SettingsStore{Pool: pool}}
	store := c.Store
	if store == "" {
		store = "postgres"
		if c.VictoriaMetricsURL != "" {
			store = "victoria"
		}
	}
	switch store {
	case "postgres":
		st.Metrics, st.Logs = &Postgres{Pool: pool}, &PostgresLogs{Pool: pool}
	case "victoria":
		if c.VictoriaMetricsURL == "" {
			return st, fmt.Errorf("TELEMETRY_STORE=victoria needs VICTORIA_METRICS_URL")
		}
		st.Metrics = &Victoria{URL: c.VictoriaMetricsURL}
		st.Logs = &PostgresLogs{Pool: pool}
		if c.VictoriaLogsURL != "" {
			st.Logs = &VictoriaLogs{URL: c.VictoriaLogsURL}
		}
	default:
		return st, fmt.Errorf("TELEMETRY_STORE: unknown store %q (use postgres or victoria)", store)
	}
	return st, nil
}

// RuntimeGauges reports goroutines and heap size.
func RuntimeGauges() []GaugeValue {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return []GaugeValue{
		{Name: "go_goroutines", Value: float64(runtime.NumGoroutine())},
		{Name: "go_heap_mb", Value: float64(m.HeapAlloc) / (1 << 20)},
	}
}

// PoolGauges reports the pgx pool's connections.
func PoolGauges(pool *pgxpool.Pool) GaugeFunc {
	return func() []GaugeValue {
		s := pool.Stat()
		return []GaugeValue{
			{Name: "db_conns_in_use", Value: float64(s.AcquiredConns())},
			{Name: "db_conns_total", Value: float64(s.TotalConns())},
		}
	}
}
