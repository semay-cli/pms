package engine

import (
	"bytes"
	"encoding/json"
	"net/url"
	"sort"
	"strings"

	"pms/internal/executor"
)

// Secret variables (is_secret) must never leave the engine: not in stored
// executions, not in the order context (steps.*), not in the live-test
// response. Templates may still use them; the values are replaced in what is
// recorded or returned after the call.

const redacted = "••••(secret)"

// minSecretLen: shorter values are not replaced (too likely to collide with
// ordinary data such as "1" or "yes").
const minSecretLen = 4

type redactor struct{ pairs []string } // old, new, old, new... for strings.Replacer

func newRedactor(secrets []string) *redactor {
	uniq := map[string]bool{}
	for _, s := range secrets {
		if len(s) < minSecretLen {
			continue
		}
		uniq[s] = true
		// as it appears inside JSON strings and in URLs
		if b, err := json.Marshal(s); err == nil {
			uniq[string(b[1:len(b)-1])] = true
		}
		uniq[url.QueryEscape(s)] = true
		uniq[url.PathEscape(s)] = true
	}
	keys := make([]string, 0, len(uniq))
	for k := range uniq {
		if len(k) >= minSecretLen {
			keys = append(keys, k)
		}
	}
	// longest first, so a secret that contains another is replaced whole
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	r := &redactor{}
	for _, k := range keys {
		r.pairs = append(r.pairs, k, redacted)
	}
	return r
}

func (r *redactor) empty() bool { return r == nil || len(r.pairs) == 0 }

func (r *redactor) str(s string) string {
	if r.empty() {
		return s
	}
	return strings.NewReplacer(r.pairs...).Replace(s)
}

// value returns v with every secret replaced (round trip through JSON, so
// nested maps, slices and structs are all covered).
func (r *redactor) value(v any) any {
	if r.empty() || v == nil {
		return v
	}
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	nb := []byte(r.str(string(b)))
	if bytes.Equal(nb, b) {
		return v
	}
	var out any
	if err := json.Unmarshal(nb, &out); err != nil {
		return redacted
	}
	return out
}

func (r *redactor) mapValue(m map[string]any) map[string]any {
	if r.empty() || m == nil {
		return m
	}
	if out, ok := r.value(m).(map[string]any); ok {
		return out
	}
	return m
}

// result redacts everything of a stage result that is stored or returned.
// Routing fields (status, outcome) are untouched.
func (r *redactor) result(res *executor.Result) {
	if r.empty() || res == nil {
		return
	}
	res.Request = r.value(res.Request)
	res.Response = r.value(res.Response)
	res.Meta = r.mapValue(res.Meta)
	res.Output = r.mapValue(res.Output)
	res.Trace = r.value(res.Trace)
	res.Error = r.str(res.Error)
}
