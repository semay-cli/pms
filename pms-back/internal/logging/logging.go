// Package logging builds the process logger (zap) from configuration and
// carries request/message scoped loggers through context.Context.
//
// Outputs are configurable: any combination of stdout, stderr and a rotating
// file (LOG_OUTPUT=stdout,file). Each output can have its own encoding: the
// console encoder is pleasant in a terminal, JSON is what log shippers want.
package logging

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Config selects level, outputs and encodings.
type Config struct {
	Level string // debug | info | warn | error
	// Outputs is a list of sinks: stdout, stderr, file.
	Outputs []string
	// Format for stdout/stderr: console | json.
	Format string
	// File sink (used when Outputs contains "file").
	File       string // path, e.g. .dev/logs/pms-server.log
	FileFormat string // json (default) | console
	MaxSizeMB  int    // rotate after this size (default 100)
	MaxBackups int    // rotated files to keep (default 5)
	MaxAgeDays int    // delete rotated files older than this (0 = keep)
	Compress   bool   // gzip rotated files
	// Static fields added to every line.
	Service string
	Env     string
}

// New returns the logger and a flush function to call before exit.
func New(cfg Config) (*zap.Logger, func(), error) {
	level, err := zapcore.ParseLevel(strings.ToLower(strings.TrimSpace(orDefault(cfg.Level, "info"))))
	if err != nil {
		return nil, nil, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	outputs := cfg.Outputs
	if len(outputs) == 0 {
		outputs = []string{"stdout"}
	}
	var cores []zapcore.Core
	var closers []func()
	seen := map[string]bool{}
	for _, o := range outputs {
		o = strings.ToLower(strings.TrimSpace(o))
		if o == "" || seen[o] {
			continue
		}
		seen[o] = true
		switch o {
		case "stdout", "console":
			cores = append(cores, zapcore.NewCore(encoder(cfg.Format, true), zapcore.Lock(os.Stdout), level))
		case "stderr":
			cores = append(cores, zapcore.NewCore(encoder(cfg.Format, true), zapcore.Lock(os.Stderr), level))
		case "file":
			path := orDefault(cfg.File, "logs/pms-server.log")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return nil, nil, fmt.Errorf("LOG_FILE directory: %w", err)
			}
			lj := &lumberjack.Logger{Filename: path, MaxSize: positive(cfg.MaxSizeMB, 100), MaxBackups: positive(cfg.MaxBackups, 5),
				MaxAge: cfg.MaxAgeDays, Compress: cfg.Compress}
			closers = append(closers, func() { _ = lj.Close() })
			cores = append(cores, zapcore.NewCore(encoder(orDefault(cfg.FileFormat, "json"), false), zapcore.AddSync(lj), level))
		default:
			return nil, nil, fmt.Errorf("LOG_OUTPUT: unknown output %q (use stdout, stderr, file)", o)
		}
	}
	core := zapcore.NewTee(cores...)
	opts := []zap.Option{zap.AddCaller(), zap.AddStacktrace(zapcore.DPanicLevel)} // panics log their own stack
	fields := []zap.Field{}
	if cfg.Service != "" {
		fields = append(fields, zap.String("service", cfg.Service))
	}
	if cfg.Env != "" {
		fields = append(fields, zap.String("env", cfg.Env))
	}
	log := zap.New(core, opts...).With(fields...)
	flush := func() {
		_ = log.Sync()
		for _, c := range closers {
			c()
		}
	}
	return log, flush, nil
}

func encoder(format string, terminal bool) zapcore.Encoder {
	ec := zap.NewProductionEncoderConfig()
	ec.TimeKey = "ts"
	ec.EncodeTime = zapcore.ISO8601TimeEncoder
	// durations as fractional milliseconds; duration fields are named *_ms
	ec.EncodeDuration = func(d time.Duration, enc zapcore.PrimitiveArrayEncoder) {
		enc.AppendFloat64(float64(d.Microseconds()) / 1000)
	}
	if strings.EqualFold(format, "console") {
		ec.EncodeLevel = zapcore.CapitalLevelEncoder
		if terminal && isTerminal(os.Stdout) {
			ec.EncodeLevel = zapcore.CapitalColorLevelEncoder
		}
		ec.ConsoleSeparator = "  "
		return zapcore.NewConsoleEncoder(ec)
	}
	return zapcore.NewJSONEncoder(ec)
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func positive(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

// ------------------------------------------------------------- context

type ctxKey struct{}

// WithLogger returns ctx carrying l (request or message scoped logger).
func WithLogger(ctx context.Context, l *zap.Logger) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

// From returns the logger stored in ctx, or fallback (or a no-op logger).
// It also understands fasthttp request contexts, where the API middleware
// stores the request logger as a user value.
func From(ctx context.Context, fallback *zap.Logger) *zap.Logger {
	if ctx != nil {
		if l, ok := ctx.Value(ctxKey{}).(*zap.Logger); ok && l != nil {
			return l
		}
		if l, ok := ctx.Value(CtxKey).(*zap.Logger); ok && l != nil {
			return l
		}
	}
	if fallback != nil {
		return fallback
	}
	return zap.NewNop()
}

// CtxKey is the fasthttp user-value key used by the HTTP middleware.
const CtxKey = "pms.logger"
