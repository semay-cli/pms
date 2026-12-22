// Command server runs the PMS workflow engine: the Fiber HTTP API and/or the
// RabbitMQ worker (APP_MODE=all|api|worker).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	pmsapi "pms/api"
	"pms/internal/api"
	"pms/internal/auth"
	"pms/internal/broker"
	"pms/internal/config"
	"pms/internal/db"
	"pms/internal/engine"
	"pms/internal/executor"
	"pms/internal/seed"
	"pms/internal/store"
)

func main() {
	cfg := config.Load()
	level := slog.LevelInfo
	if os.Getenv("LOG_LEVEL") == "debug" {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config) error {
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
	if cfg.SeedDemo {
		if err := seed.Run(ctx, st, cfg); err != nil {
			slog.Warn("demo seed failed", "err", err)
		}
	}

	var b broker.Broker
	switch strings.ToLower(cfg.Broker) {
	case "memory":
		b = broker.NewMemory()
		if cfg.Mode != "all" {
			slog.Warn("BROKER=memory only works with APP_MODE=all (single process)")
		}
	default:
		rb, err := broker.NewRabbit(ctx, cfg.RabbitURL, cfg.RabbitPrefix)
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

	errCh := make(chan error, 2)
	if cfg.Mode == "all" || cfg.Mode == "worker" {
		go func() {
			slog.Info("worker started", "concurrency", cfg.WorkerConcurrency, "broker", cfg.Broker)
			errCh <- b.Consume(ctx, eng.HandleMessage, cfg.WorkerConcurrency)
		}()
	}

	var app interface{ ShutdownWithTimeout(time.Duration) error }
	if cfg.Mode == "all" || cfg.Mode == "api" {
		a, err := auth.New(ctx, cfg.Keycloak)
		if err != nil {
			return err
		}
		srv := &api.Server{Cfg: cfg, Store: st, Engine: eng, Auth: a, Broker: b, OpenAPI: pmsapi.OpenAPISpec}
		fapp := srv.App()
		app = fapp
		go func() {
			slog.Info("http listening", "addr", cfg.HTTPAddr, "keycloak_enabled", cfg.Keycloak.Enabled)
			if err := fapp.Listen(cfg.HTTPAddr); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err := <-errCh:
		if err != nil {
			return err
		}
	}
	if app != nil {
		_ = app.ShutdownWithTimeout(10 * time.Second)
	}
	return nil
}
