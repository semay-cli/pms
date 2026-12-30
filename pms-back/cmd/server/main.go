// Command server runs the PMS workflow engine: the Fiber HTTP API and/or the
// RabbitMQ worker (APP_MODE=all|api|worker).
package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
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
	"pms/internal/webhook"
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
	pool, err := db.Connect(ctx, cfg.DatabaseURL, cfg.DBSchema, cfg.DBPoolMax)
	if err != nil {
		return err
	}
	defer pool.Close()
	// direct pool: migrations and session advisory locks must not go through
	// a transaction-pooling proxy such as PgBouncer
	lockPool := pool
	if cfg.DatabaseDirectURL != "" {
		lp, err := db.Connect(ctx, cfg.DatabaseDirectURL, cfg.DBSchema, 4)
		if err != nil {
			return fmt.Errorf("direct database: %w", err)
		}
		defer lp.Close()
		lockPool = lp
	}
	if cfg.AutoMigrate {
		if err := db.Migrate(ctx, lockPool, cfg.DBSchema); err != nil {
			return err
		}
	}
	st := store.New(pool)
	st.Locks = lockPool
	if cfg.SecretsKey != "" {
		if err := st.SetSecretsKey(cfg.SecretsKey); err != nil {
			return err
		}
		_ = db.WithLock(ctx, lockPool, "pms:encrypt-secrets:"+cfg.DBSchema, func() error {
			n, err := st.EncryptPlainSecrets(ctx)
			if err != nil {
				log.Error("encrypting stored secrets failed", zap.Error(err))
			} else if n > 0 {
				log.Info("encrypted secrets that were stored in plain text", zap.Int("count", n))
			}
			return nil
		})
	} else if strings.EqualFold(cfg.AppEnv, "production") {
		log.Warn("SECRETS_KEY is not set: secret variables and connection DSNs are stored in plain text")
	}
	if cfg.DatabaseReadURL != "" {
		rp, err := db.Connect(ctx, cfg.DatabaseReadURL, cfg.DBSchema, cfg.DBPoolMax)
		if err != nil {
			return fmt.Errorf("read replica: %w", err)
		}
		defer rp.Close()
		st.Read = rp
		log.Info("read replica enabled for order lists and stats")
	}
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
		if err := db.WithLock(ctx, lockPool, "pms:seed:"+cfg.DBSchema, func() error { return seed.Run(ctx, st, cfg) }); err != nil {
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

	oc := cfg.Outbound
	outbound := executor.NewOutbound(oc.BlockPrivate, oc.AllowHosts, oc.MaxPerHost, oc.BreakerFailures, oc.BreakerCooldown)
	outbound.OnStateChange = func(host string, open bool) {
		if open {
			log.Warn("circuit breaker opened: calls to this host fail fast", zap.String("host", host), zap.Duration("cooldown", oc.BreakerCooldown))
			tel.Inc("breaker_opened", "host", host)
		} else {
			log.Info("circuit breaker closed: host is answering again", zap.String("host", host))
		}
	}
	log.Info("outbound calls", zap.Bool("block_private", oc.BlockPrivate), zap.Strings("allow_hosts", oc.AllowHosts),
		zap.Int("max_per_host", oc.MaxPerHost), zap.Int("breaker_failures", oc.BreakerFailures))
	deps := &executor.Deps{
		HTTP:           &http.Client{Timeout: 0, Transport: outbound}, // per-request timeouts via context
		Connections:    st,
		DefaultTimeout: cfg.DefaultHTTPTimeout,
		AllowInternal:  cfg.AllowInternalSQL,
		EngineDB:       engineDB(cfg),
	}
	runner := &executor.Runner{Registry: executor.NewDefaultRegistry(deps), Deps: deps}
	eng := engine.New(st, b, runner)
	eng.Log = log.Named("engine")
	eng.DefaultChannel, eng.ChannelRequired = cfg.DefaultChannel, cfg.ChannelRequired
	eng.Telemetry = tel

	eng.StallGrace = cfg.StallGrace
	hooks := &webhook.Dispatcher{Store: st, Client: &http.Client{Transport: outbound}, Log: log.Named("webhook"),
		OnResult: func(event string, ok bool) {
			tel.Inc("webhook_deliveries", "event", event, "result", map[bool]string{true: "ok", false: "error"}[ok])
		}}
	eng.Webhooks = hooks
	go hooks.Run(ctx, 2*time.Second)
	if tel != nil && cfg.Ops.StuckAfter > 0 {
		tel.AddGauge(stalledGauge(ctx, st, cfg.Ops.StuckAfter))
	}

	// background safety nets: every instance runs them; the work is shared
	// through row leases (outbox) and advisory locks (sweeper, retention)
	go eng.RunOutboxRelay(ctx, 2*time.Second)
	go eng.RunSweeper(ctx, engine.SweeperConfig{Every: cfg.Ops.SweepEvery, StuckAfter: cfg.Ops.StuckAfter})
	go housekeeping(ctx, st, cfg, log)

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
			Telemetry: tel, Outbound: outbound, Webhooks: hooks}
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

	if cfg.Mode == "worker" {
		// probes and metrics for worker pods
		ops := (&api.Server{Cfg: cfg, Store: st, Engine: eng, Broker: b, Log: log.Named("http"), Telemetry: tel, Outbound: outbound}).OpsApp()
		app = ops
		go func() {
			log.Info("ops endpoints listening (health, metrics)", zap.String("addr", cfg.HTTPAddr))
			if err := ops.Listen(cfg.HTTPAddr); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
		// readiness turns 503 first, so load balancers stop sending traffic
		// before the listener closes
		api.SetDraining()
		if d := cfg.HTTP.DrainDelay; d > 0 && d < cfg.ShutdownTimeout {
			log.Info("draining: readiness is now 503", zap.Duration("delay", d))
			time.Sleep(d)
		}
		_ = app.ShutdownWithTimeout(time.Until(deadline))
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

// housekeeping runs hourly: expired idempotency keys, stale sign-in and
// rate-limit counters, and (ORDER_RETENTION) finished orders. Deletes are
// idempotent; retention runs on one instance at a time.
func housekeeping(ctx context.Context, st *store.Store, cfg config.Config, log *zap.Logger) {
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
		if err := st.PurgeRateLimits(ctx); err != nil && ctx.Err() == nil {
			log.Warn("purge rate limits failed", zap.Error(err))
		}
		if _, err := st.PurgeDeliveries(ctx, 7*24*time.Hour); err != nil && ctx.Err() == nil {
			log.Warn("purge webhook deliveries failed", zap.Error(err))
		}
		if cfg.Ops.AuditRetention > 0 {
			if _, err := st.PurgeAudit(ctx, cfg.Ops.AuditRetention); err != nil && ctx.Err() == nil {
				log.Warn("purge audit log failed", zap.Error(err))
			}
		}
		if age := cfg.Ops.OrderRetention; age > 0 {
			_, _ = st.TryLocked(ctx, "pms:order-retention", func() error {
				n, err := st.PurgeFinishedOrders(ctx, age, 500)
				if err != nil && ctx.Err() == nil {
					log.Warn("order retention failed", zap.Error(err))
				} else if n > 0 {
					log.Info("deleted finished orders past retention", zap.Int64("count", n), zap.Duration("retention", age))
				}
				return nil
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// stalledGauge reports active orders unchanged for longer than after.
func stalledGauge(ctx context.Context, st *store.Store, after time.Duration) telemetry.GaugeFunc {
	return func() []telemetry.GaugeValue {
		qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		n, err := st.CountStalled(qctx, after)
		if err != nil {
			return nil
		}
		return []telemetry.GaugeValue{{Name: "orders_stalled", Value: float64(n)}}
	}
}

// engineDB identifies the engine database for the ALLOW_INTERNAL_SQL guard.
func engineDB(cfg config.Config) *executor.EngineDB {
	pc, err := pgx.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil
	}
	return &executor.EngineDB{Host: pc.Host, Port: pc.Port, Database: pc.Database, Schema: cfg.DBSchema}
}
