package telemetry

import (
	"encoding/json"
	"maps"

	"go.uber.org/zap/zapcore"
)

const (
	maxMessage = 4 << 10  // bytes kept of a log message
	maxFields  = 16 << 10 // bytes of JSON kept of a line's fields
)

// skipFields are static on every line and only add noise.
var skipFields = map[string]bool{"service": true, "env": true}

// LogCore returns a zap core that copies log lines (at or above the capture
// level) into the recorder's buffer. Tee it with the normal cores:
//
//	log = log.WithOptions(zap.WrapCore(func(c zapcore.Core) zapcore.Core { return zapcore.NewTee(c, rec.LogCore()) }))
func (r *Recorder) LogCore() zapcore.Core {
	if r == nil {
		return zapcore.NewNopCore()
	}
	return &logCore{r: r}
}

type logCore struct {
	r      *Recorder
	fields []zapcore.Field
}

func (c *logCore) Enabled(l zapcore.Level) bool { return c.r.logLevel.Enabled(l) }

func (c *logCore) With(fs []zapcore.Field) zapcore.Core {
	return &logCore{r: c.r, fields: append(append([]zapcore.Field{}, c.fields...), fs...)}
}

func (c *logCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(e.Level) {
		return ce.AddCore(e, c)
	}
	return ce
}

func (c *logCore) Write(e zapcore.Entry, fs []zapcore.Field) error {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range c.fields {
		f.AddTo(enc)
	}
	for _, f := range fs {
		f.AddTo(enc)
	}
	fields := make(map[string]any, len(enc.Fields))
	for k, v := range enc.Fields {
		if !skipFields[k] {
			fields[k] = v
		}
	}
	if b, err := json.Marshal(fields); err != nil || len(b) > maxFields {
		small := map[string]any{"_truncated": true}
		for _, k := range []string{"request_id", "msg_id", "order_id", "stage", "error"} {
			if v, ok := fields[k]; ok {
				small[k] = v
			}
		}
		fields = small
	}
	entry := LogEntry{Time: e.Time.UTC(), Level: e.Level.String(), Logger: e.LoggerName, Message: truncate(e.Message, maxMessage),
		Instance: c.r.opts.Instance, Fields: maps.Clone(fields)}
	if e.Caller.Defined {
		entry.Caller = e.Caller.TrimmedPath()
	}
	if e.Stack != "" {
		entry.Fields["stacktrace"] = truncate(e.Stack, maxMessage)
	}
	c.r.lmu.Lock()
	if len(c.r.logs) >= c.r.opts.LogBuffer {
		c.r.lmu.Unlock()
		c.r.dropped.Add(1)
		return nil
	}
	c.r.logs = append(c.r.logs, entry)
	c.r.lmu.Unlock()
	return nil
}

func (c *logCore) Sync() error { return nil }
