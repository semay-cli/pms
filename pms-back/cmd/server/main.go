// Command server runs the PMS workflow engine: the Fiber HTTP API and/or the
// RabbitMQ worker (APP_MODE=all|api|worker).
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	pmsapi "pms/api"
	"pms/internal/api"
	"pms/internal/auth"
	"pms/internal/broker"
	"pms/internal/config"
	"pms/internal/db"
	"pms/internal/engine"
	"pms/internal/executor"
	"pms/internal/logging"
	"pms/internal/seed"
	"pms/internal/store"
	"pms/internal/telemetry"
)

func main() {
	cfg := config.Load()
	lc := cfg.Log
	log, flush, err := logging.New(logging.Config{Level: lc.Level, Outputs: lc.Outputs, Format: lc.Format, File: lc.File,
		FileFormat: lc.FileFormat, MaxSizeMB: lc.MaxSizeMB, MaxBackups: lc.MaxBackups, MaxAgeDays: lc.MaxAgeDays, Compress: lc.Compress,
		Service: "pms-server", Env: cfg.AppEnv})
	if err != nil {
		fmt.Fprintln(os.Stderr, "logging:", err)
		os.Exit(2)
	}
	// telemetry: log lines are also captured for the Monitoring page. The
	// recorder's own logger is the uncaptured one (no feedback loop).
	base := log
	tel := telemetry.NewFromConfig(cfg.Telemetry, cfg.Mode)
	if tel != nil {
		log = log.WithOptions(zap.WrapCore(func(c zapcore.Core) zapcore.Core { return zapcore.NewTee(c, tel.LogCore()) }))
	}
	// zap.L() for the few startup-only packages (auth, db, seed); the
	// standard library logger (used by some dependencies) goes to zap too.
	zap.ReplaceGlobals(log)
	undoStd := zap.RedirectStdLog(log.Named("stdlib"))
	log.Info("logging configured", zap.Strings("outputs", lc.Outputs), zap.String("level", lc.Level), zap.String("format", lc.Format),
		zap.String("file", map[bool]string{true: lc.File}[contains(lc.Outputs, "file")]))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = run(ctx, cfg, log, base, tel)
	stop()
	if err != nil {
		log.Error("fatal", zap.Error(err))
	}
	undoStd()
	flush()
	if err != nil {
		os.Exit(1)
	}
}

func contains(list []string, v string) bool {
	return slices.Contains(list, v)
}

func run(ctx context.Context, cfg config.Config, log, base *zap.Logger, tel *telemetry.Recorder) error {
	pool, err := db.Connect(ctx, cfg.DatabaseURL, cfg.DBSchema)
	if err != nil {
		return err
	}
	defer pool.Close()
	if cfg.AutoMigrate {
		if err := db.Migrate(ctx, pool, cfg.DBSchema); err != nil {
			return err
		}
	}
	st := store.New(pool)
	if tel != nil {
		stores, err := telemetry.OpenStores(cfg.Telemetry, pool)
		if err != nil {
			return err
		}
		tel.AddGauge(telemetry.RuntimeGauges)
		tel.AddGauge(telemetry.PoolGauges(pool))
		stop := tel.Start(ctx, stores, base.Named("telemetry"))
		defer stop() // final flush, before the pool closes
		mk, lk := tel.Backends()
		log.Info("telemetry enabled", zap.String("metrics_store", mk), zap.String("logs_store", lk),
			zap.Duration("retention", tel.Retention()), zap.String("capture_level", tel.LogLevel()), zap.String("instance", tel.Instance()))
	}
	if cfg.SeedDemo {
		// under a lock: instances starting together would race on the
		// check-then-insert of the demo data
		if err := db.WithLock(ctx, pool, "pms:seed:"+cfg.DBSchema, func() error { return seed.Run(ctx, st, cfg) }); err != nil {
			log.Warn("demo seed failed", zap.Error(err))
		}
	}

	var b broker.Broker
	switch strings.ToLower(cfg.Broker) {
	case "memory":
		b = broker.NewMemory(log)
		if cfg.Mode != "all" {
			log.Warn("BROKER=memory only works with APP_MODE=all (single process)")
		}
		// the queue lives in this process: other instances never see its
		// messages and delayed retries are lost on restart
		log.Warn("BROKER=memory: run a single instance only; use RabbitMQ to run several")
	default:
		rb, err := broker.NewRabbit(ctx, cfg.RabbitURL, cfg.RabbitPrefix, log)
		if err != nil {
			return err
		}
		b = rb
	}
	defer b.Close()

	deps := &executor.Deps{
		HTTP:           &http.Client{Timeout: 0}, // per-request timeouts via context
		Connections:    st,
		DefaultTimeout: cfg.DefaultHTTPTimeout,
		AllowInternal:  cfg.AllowInternalSQL,
	}
	runner := &executor.Runner{Registry: executor.NewDefaultRegistry(deps), Deps: deps}
	eng := engine.New(st, b, runner)
	eng.Log = log.Named("engine")
	eng.DefaultChannel, eng.ChannelRequired = cfg.DefaultChannel, cfg.ChannelRequired
	eng.Telemetry = tel

	eng.StallGrace = cfg.StallGrace

	errCh := make(chan error, 2)
	consumerDone := make(chan struct{})
	if cfg.Mode == "all" || cfg.Mode == "worker" {
		go func() {
			defer close(consumerDone)
			log.Info("worker started", zap.Int("concurrency", cfg.WorkerConcurrency), zap.String("broker", cfg.Broker))
			if err := b.Consume(ctx, eng.HandleMessage, cfg.WorkerConcurrency); err != nil {
				errCh <- err
			}
		}()
	} else {
		close(consumerDone)
	}

	var app interface{ ShutdownWithTimeout(time.Duration) error }
	if cfg.Mode == "all" || cfg.Mode == "api" {
		a, err := auth.New(ctx, cfg.Keycloak)
		if err != nil {
			return err
		}
		srv := &api.Server{Cfg: cfg, Store: st, Engine: eng, Auth: a, Broker: b, OpenAPI: pmsapi.OpenAPISpec, Log: log.Named("http"),
			Telemetry: tel}
		go purgeIdempotencyKeys(ctx, st, log)
		fapp := srv.App()
		app = fapp
		go func() {
			log.Info("http listening", zap.String("addr", cfg.HTTPAddr), zap.Bool("keycloak_enabled", cfg.Keycloak.Enabled),
				zap.String("default_channel", cfg.DefaultChannel), zap.Bool("channel_required", cfg.ChannelRequired))
			if err := fapp.Listen(cfg.HTTPAddr); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errCh:
		if err != nil {
			return err
		}
	}
	// Graceful drain: stop accepting HTTP requests, then wait for stages that
	// are executing. The broker and the DB pool are closed (deferred) only
	// after that, so in-flight work can record its result.
	deadline := time.Now().Add(cfg.ShutdownTimeout)
	if app != nil {
		_ = app.ShutdownWithTimeout(cfg.ShutdownTimeout)
	}
	select {
	case <-consumerDone:
		log.Info("in-flight messages finished")
	case <-time.After(time.Until(deadline)):
		// unacked messages go back to the queue; another instance takes over
		// the executions they started (see engine.recoverClaim)
		log.Warn("shutdown timeout: stages still executing are left to other instances", zap.Duration("timeout", cfg.ShutdownTimeout))
	}
	return nil
}

// purgeIdempotencyKeys deletes expired Idempotency-Key records and stale
// sign-in attempt counters hourly.
func purgeIdempotencyKeys(ctx context.Context, st *store.Store, log *zap.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := st.PurgeIdempotencyKeys(ctx); err != nil && ctx.Err() == nil {
			log.Warn("purge idempotency keys failed", zap.Error(err))
		} else if n > 0 {
			log.Info("purged expired idempotency keys", zap.Int64("count", n))
		}
		if _, err := st.PurgeLoginAttempts(ctx, time.Hour); err != nil && ctx.Err() == nil {
			log.Warn("purge login attempts failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
