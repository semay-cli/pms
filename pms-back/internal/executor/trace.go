package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"strings"
)

// W3C Trace Context: every order has a trace id (order metadata trace_id),
// taken from the initiating request's traceparent header or generated.
// Outbound REST/SOAP/webhook calls carry "traceparent: 00-<trace>-<span>-01"
// with a new span id per call, so partner logs can be joined to the order.

type traceKey struct{}

var traceIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// WithTrace stores the order's trace id in ctx for outbound calls.
func WithTrace(ctx context.Context, traceID string) context.Context {
	if !traceIDRe.MatchString(traceID) {
		return ctx
	}
	return context.WithValue(ctx, traceKey{}, traceID)
}

// TraceID returns the trace id carried by ctx, or "".
func TraceID(ctx context.Context) string {
	s, _ := ctx.Value(traceKey{}).(string)
	return s
}

// NewTraceID returns a random 16-byte trace id.
func NewTraceID() string { return randHex(16) }

// ParseTraceParent extracts the trace id of a traceparent header ("" if invalid).
func ParseTraceParent(h string) string {
	parts := strings.Split(strings.TrimSpace(strings.ToLower(h)), "-")
	if len(parts) < 4 || len(parts[0]) != 2 || parts[0] == "ff" || !traceIDRe.MatchString(parts[1]) ||
		parts[1] == strings.Repeat("0", 32) || len(parts[2]) != 16 {
		return ""
	}
	return parts[1]
}

func traceParent(traceID string) string { return "00-" + traceID + "-" + randHex(8) + "-01" }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
