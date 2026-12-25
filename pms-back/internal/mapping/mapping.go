package mapping

import (
	"encoding/json"
	"fmt"
	"strings"
)

// KV is one row of a key-value mapper: target path <- source expression.
// Source may be a bare path ("order.customer.id"), a template
// ("Order {{order.id}}") or a JSON literal when Literal is set.
type KV struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Enabled *bool  `json:"enabled,omitempty"`
}

func (kv KV) IsEnabled() bool { return kv.Enabled == nil || *kv.Enabled }

// ResolveSource resolves a mapping source expression. Bare paths are treated
// as {{path}} so users can type "steps.x.output.y" without braces.
func (r *Resolver) ResolveSource(expr string) any {
	e := strings.TrimSpace(expr)
	if e == "" {
		return ""
	}
	if e[0] == '{' || e[0] == '[' { // JSON object/array: may hold templates or a $map
		var lit any
		if err := json.Unmarshal([]byte(e), &lit); err == nil {
			return r.Deep(lit)
		}
	}
	if HasPlaceholder(e) {
		return r.Value(e)
	}
	if looksLikePath(e) {
		v, ok := r.Eval(e)
		if ok {
			return v
		}
		return nil
	}
	// JSON literal (number, bool, object, array) or plain string
	var lit any
	if err := json.Unmarshal([]byte(e), &lit); err == nil {
		return lit
	}
	return e
}

// looksLikePath: identifiers starting with a known context root.
func looksLikePath(e string) bool {
	if strings.HasPrefix(e, "$") {
		return true
	}
	if strings.ContainsAny(e, " \t\n{}\"'") {
		return false
	}
	root := e
	if i := strings.IndexAny(e, ".["); i >= 0 {
		root = e[:i]
	}
	switch root {
	case "order", "steps", "input", "vars", "meta", "fn", "item", "loop":
		return true
	}
	return false
}

// BuildObject builds a nested object from key-value rows (target paths may be
// nested: "customer.address.city", "items[0].sku").
func (r *Resolver) BuildObject(rows []KV) (map[string]any, error) {
	out := map[string]any{}
	for _, kv := range rows {
		if !kv.IsEnabled() || strings.TrimSpace(kv.Key) == "" {
			continue
		}
		if err := SetPath(out, r.String(kv.Key, EscapeNone), r.ResolveSource(kv.Value)); err != nil {
			return nil, fmt.Errorf("mapping %q: %w", kv.Key, err)
		}
	}
	return out, nil
}

// StringPairs resolves rows into flat string pairs (headers, query params).
func (r *Resolver) StringPairs(rows []KV) [][2]string {
	var out [][2]string
	for _, kv := range rows {
		if !kv.IsEnabled() || strings.TrimSpace(kv.Key) == "" {
			continue
		}
		out = append(out, [2]string{r.String(kv.Key, EscapeNone), Stringify(r.ResolveSource(kv.Value))})
	}
	return out
}

// ResolveJSONTemplate resolves a JSON body template. When the template parses
// as JSON, each string node is resolved preserving native types; otherwise it
// is interpolated as text with JSON string escaping.
func (r *Resolver) ResolveJSONTemplate(tpl string) (any, error) {
	if strings.TrimSpace(tpl) == "" {
		return nil, nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(tpl), &parsed); err == nil {
		return r.Deep(parsed), nil
	}
	// text template, e.g. {"qty": {{order.qty}}} (unquoted numeric placeholder)
	s := placeholderRe.ReplaceAllStringFunc(tpl, func(m string) string {
		expr := placeholderRe.FindStringSubmatch(m)[1]
		v, _ := r.Eval(expr)
		return "\x00" + jsonFragment(v) + "\x00"
	})
	// placeholders inside quotes must not be double quoted: "{{x}}" -> "value"
	s = fixQuoted(s)
	var out any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return s, fmt.Errorf("body is not valid JSON after resolution: %w", err)
	}
	return out, nil
}

func jsonFragment(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

// fixQuoted rewrites `"\x00"text"\x00"` (a JSON string fragment inserted into an
// existing quoted string) into its unquoted content, and drops the markers
// elsewhere.
func fixQuoted(s string) string {
	var b strings.Builder
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0 {
			// find the end marker
			j := strings.IndexByte(s[i+1:], 0)
			if j < 0 {
				continue
			}
			frag := s[i+1 : i+1+j]
			i += j + 1
			if inStr {
				// strip quotes of string fragments; embed others as text
				if len(frag) >= 2 && frag[0] == '"' {
					b.WriteString(frag[1 : len(frag)-1])
				} else {
					esc, _ := json.Marshal(frag)
					b.WriteString(string(esc[1 : len(esc)-1]))
				}
			} else {
				b.WriteString(frag)
			}
			continue
		}
		if c == '"' {
			// count preceding backslashes
			bs := 0
			for k := i - 1; k >= 0 && s[k] == '\\'; k-- {
				bs++
			}
			if bs%2 == 0 {
				inStr = !inStr
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Extract evaluates an output extractor against the stage response (or against
// the full context when the expression is a template).
func Extract(response any, ctx map[string]any, expression string, defaultValue json.RawMessage) (any, bool) {
	expr := strings.TrimSpace(expression)
	var v any
	var ok bool
	if HasPlaceholder(expr) {
		r := NewResolver(ctx)
		v = r.Value(expr)
		ok = len(r.Missing) == 0
	} else {
		v, ok = Lookup(response, expr)
	}
	if (!ok || v == nil) && len(defaultValue) > 0 {
		var d any
		if err := json.Unmarshal(defaultValue, &d); err == nil {
			return d, true
		}
	}
	return v, ok
}

// Normalize converts arbitrary Go values (structs, typed slices, ints) into
// the canonical JSON tree representation used by the context.
func Normalize(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}
