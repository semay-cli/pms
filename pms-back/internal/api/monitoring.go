package api

import (
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"pms/internal/telemetry"
)

const maxMonitoringRange = 90 * 24 * time.Hour

func (s *Server) telemetryOn() error {
	if s.Telemetry == nil || s.Telemetry.MetricStore() == nil {
		return fiber.NewError(fiber.StatusNotFound, "telemetry is disabled (TELEMETRY_ENABLED=false)")
	}
	return nil
}

// monitoringRange reads ?range=1h|2d (default 1h) or ?from=&to= (RFC 3339).
func monitoringRange(c *fiber.Ctx) (time.Time, time.Time, error) {
	to := time.Now().UTC()
	if v := c.Query("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, time.Time{}, bad("to: use RFC 3339")
		}
		to = t.UTC()
	}
	if v := c.Query("from"); v != "" {
		f, err := time.Parse(time.RFC3339, v)
		if err != nil || !f.Before(to) {
			return time.Time{}, time.Time{}, bad("from: use RFC 3339, before to")
		}
		if to.Sub(f) > maxMonitoringRange {
			f = to.Add(-maxMonitoringRange)
		}
		return f.UTC(), to, nil
	}
	d, err := parseRange(c.Query("range", "1h"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return to.Add(-d), to, nil
}

func parseRange(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	var d time.Duration
	if n, ok := strings.CutSuffix(v, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil {
			return 0, bad("range: use e.g. 15m, 1h, 24h or 2d")
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			return 0, bad("range: use e.g. 15m, 1h, 24h or 2d")
		}
	}
	if d < 5*time.Minute || d > maxMonitoringRange {
		return 0, bad("range must be between 5m and 90d")
	}
	return d, nil
}

func (s *Server) monitoringOverview(c *fiber.Ctx) error {
	if err := s.telemetryOn(); err != nil {
		return err
	}
	from, to, err := monitoringRange(c)
	if err != nil {
		return err
	}
	// what has been aggregated so far is not stored yet: flush first so the
	// page includes the last seconds (cheap; skipped when nothing is pending)
	s.Telemetry.Flush(c.Context())
	ov, err := telemetry.BuildOverview(c.Context(), s.Telemetry.MetricStore(), s.Telemetry.LogStore(), from, to)
	if err != nil {
		return err
	}
	return c.JSON(ov)
}

func (s *Server) monitoringLogs(c *fiber.Ctx) error {
	if err := s.telemetryOn(); err != nil {
		return err
	}
	ls := s.Telemetry.LogStore()
	if ls == nil {
		return fiber.NewError(fiber.StatusNotFound, "log capture is not configured")
	}
	from, to, err := monitoringRange(c)
	if err != nil {
		return err
	}
	limit := min(max(c.QueryInt("limit", 200), 1), 1000)
	q := telemetry.LogQuery{From: from, To: to, Text: c.Query("q"), Limit: limit, Before: int64(c.QueryInt("before", 0))}
	if lvl := strings.ToLower(c.Query("level")); lvl != "" && lvl != "all" {
		if q.Levels = telemetry.LevelsAtLeast(lvl); q.Levels == nil {
			return bad("level: use debug, info, warn or error")
		}
	}
	s.Telemetry.Flush(c.Context())
	logs, err := ls.QueryLogs(c.Context(), q)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": logs, "limit": limit, "store": ls.Kind()})
}

func (s *Server) monitoringSettings(c *fiber.Ctx) error {
	if s.Telemetry == nil || s.Telemetry.SettingsStore() == nil {
		return c.JSON(fiber.Map{"enabled": false})
	}
	ctx := c.Context()
	stored, err := s.Telemetry.SettingsStore().Get(ctx)
	if err != nil {
		return err
	}
	opts := s.Telemetry.Options()
	stores := fiber.Map{}
	if ms := s.Telemetry.MetricStore(); ms != nil {
		if u, err := ms.Usage(ctx); err == nil {
			stores["metrics"] = u
		} else {
			stores["metrics"] = fiber.Map{"kind": ms.Kind(), "error": err.Error()}
		}
	}
	if ls := s.Telemetry.LogStore(); ls != nil {
		if u, err := ls.Usage(ctx); err == nil {
			stores["logs"] = u
		} else {
			stores["logs"] = fiber.Map{"kind": ls.Kind(), "error": err.Error()}
		}
	}
	return c.JSON(fiber.Map{
		"enabled":                true,
		"retention_hours":        int(s.Telemetry.Retention() / time.Hour),
		"log_level":              s.Telemetry.LogLevel(),
		"stored":                 stored,
		"defaults":               fiber.Map{"retention_hours": int(opts.Retention / time.Hour), "log_level": opts.LogLevel},
		"flush_interval_seconds": int(opts.FlushInterval / time.Second),
		"log_max_rows":           opts.LogMaxRows,
		"instance":               s.Telemetry.Instance(),
		"dropped_logs":           s.Telemetry.Dropped(),
		"stores":                 stores,
	})
}

type monitoringSettingsBody struct {
	RetentionHours int    `json:"retention_hours"` // 0 = env default
	LogLevel       string `json:"log_level"`       // "" = env default
}

func (s *Server) saveMonitoringSettings(c *fiber.Ctx) error {
	if s.Telemetry == nil || s.Telemetry.SettingsStore() == nil {
		return s.telemetryOn()
	}
	var b monitoringSettingsBody
	if err := c.BodyParser(&b); err != nil {
		return bad("invalid JSON body")
	}
	if b.RetentionHours < 0 || b.RetentionHours > int(maxMonitoringRange/time.Hour) {
		return bad("retention_hours must be between 1 and 2160 (90 days), or 0 for the default")
	}
	b.LogLevel = strings.ToLower(strings.TrimSpace(b.LogLevel))
	switch b.LogLevel {
	case "", "info", "warn", "error":
	default:
		return bad("log_level: use info, warn or error (debug is not captured)")
	}
	if err := s.Telemetry.SettingsStore().Save(c.Context(), b.RetentionHours, b.LogLevel, actor(c)); err != nil {
		return err
	}
	s.Telemetry.ApplySettings(b.RetentionHours, b.LogLevel) // other processes pick it up within a minute
	return s.monitoringSettings(c)
}

func (s *Server) pruneMonitoring(c *fiber.Ctx) error {
	if err := s.telemetryOn(); err != nil {
		return err
	}
	return c.JSON(s.Telemetry.Prune(c.Context()))
}
