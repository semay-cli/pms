package mapping

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Escape controls how interpolated values are encoded inside larger strings.
type Escape int

const (
	EscapeNone Escape = iota
	EscapeJSON        // value is embedded inside a JSON string literal
	EscapeXML         // value is embedded in an XML document
)

var placeholderRe = regexp.MustCompile(`\{\{\s*(.*?)\s*\}\}`)

// Resolver evaluates templates against a context tree and records which
// references could not be resolved (surfaced by the UI preview).
type Resolver struct {
	Ctx     map[string]any
	Missing []string
}

func NewResolver(ctx map[string]any) *Resolver { return &Resolver{Ctx: ctx} }

// HasPlaceholder reports whether s contains a {{...}} expression.
func HasPlaceholder(s string) bool { return placeholderRe.MatchString(s) }

// Value resolves a template keeping the native type when the template is a
// single placeholder ("{{order.qty}}" -> 5), otherwise returns a string.
func (r *Resolver) Value(tpl string) any {
	trimmed := strings.TrimSpace(tpl)
	if m := placeholderRe.FindStringSubmatchIndex(trimmed); m != nil && m[0] == 0 && m[1] == len(trimmed) {
		v, _ := r.Eval(trimmed[m[2]:m[3]])
		return v
	}
	return r.String(tpl, EscapeNone)
}

// String interpolates every placeholder in tpl.
func (r *Resolver) String(tpl string, esc Escape) string {
	if strings.Contains(tpl, "#each") && eachOpenRe.MatchString(tpl) {
		return r.expandEach(tpl, esc, func(s string) string { return r.interpolate(s, esc) })
	}
	return r.interpolate(tpl, esc)
}

func (r *Resolver) interpolate(tpl string, esc Escape) string {
	return placeholderRe.ReplaceAllStringFunc(tpl, func(m string) string {
		expr := placeholderRe.FindStringSubmatch(m)[1]
		v, _ := r.Eval(expr)
		s := Stringify(v)
		switch esc {
		case EscapeJSON:
			b, _ := json.Marshal(s)
			return string(b[1 : len(b)-1])
		case EscapeXML:
			return html.EscapeString(s)
		}
		return s
	})
}

// Deep walks any JSON-like value and resolves every string inside it.
func (r *Resolver) Deep(v any) any {
	switch t := v.(type) {
	case string:
		if !HasPlaceholder(t) {
			return t
		}
		return r.Value(t)
	case map[string]any:
		if isMapDirective(t) {
			return r.evalMap(t)
		}
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[r.String(k, EscapeNone)] = r.Deep(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = r.Deep(val)
		}
		return out
	}
	return v
}

// Eval evaluates "path | filter:arg | filter" and returns the value.
func (r *Resolver) Eval(expr string) (any, bool) {
	parts := splitPipes(expr)
	head := strings.TrimSpace(parts[0])
	val, ok := r.lookupHead(head)
	if !ok {
		r.Missing = append(r.Missing, head)
	}
	for _, f := range parts[1:] {
		val, ok = applyFilter(strings.TrimSpace(f), val, ok)
	}
	return val, ok
}

func (r *Resolver) lookupHead(head string) (any, bool) {
	if head == "" {
		return nil, false
	}
	// string / number literals: {{ "abc" }} {{ 42 }}
	if (strings.HasPrefix(head, `"`) && strings.HasSuffix(head, `"`) && len(head) >= 2) ||
		(strings.HasPrefix(head, `'`) && strings.HasSuffix(head, `'`) && len(head) >= 2) {
		return head[1 : len(head)-1], true
	}
	if f, err := strconv.ParseFloat(head, 64); err == nil {
		return f, true
	}
	switch head {
	case "true":
		return true, true
	case "false":
		return false, true
	case "null":
		return nil, true
	case "fn.uuid":
		return uuid.NewString(), true
	case "fn.now":
		return time.Now().UTC().Format(time.RFC3339), true
	case "fn.unix":
		return float64(time.Now().Unix()), true
	case "fn.unix_ms":
		return float64(time.Now().UnixMilli()), true
	case "fn.date":
		return time.Now().UTC().Format("2006-01-02"), true
	}
	// "$" paths are evaluated against the context root as well
	if strings.HasPrefix(head, "$") {
		return Lookup(r.Ctx, head)
	}
	return Lookup(r.Ctx, head)
}

// splitPipes splits on '|' outside quotes.
func splitPipes(s string) []string {
	var parts []string
	var cur strings.Builder
	var quote rune
	for _, c := range s {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
			cur.WriteRune(c)
		case c == '"' || c == '\'':
			quote = c
			cur.WriteRune(c)
		case c == '|':
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(c)
		}
	}
	return append(parts, cur.String())
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// Filters lists the supported template filters (also shown by the UI).
var Filters = []string{"default:<value>", "json", "string", "number", "int", "bool", "upper", "lower", "trim",
	"urlencode", "base64", "base64decode", "length", "join:<sep>", "first", "last", "xml",
	"where:<path>=<value>", "pluck:<path>", "sum", "min", "max", "unique", "flatten", "compact", "keys", "values",
	"eq:<v>", "ne:<v>", "gt:<n>", "gte:<n>", "lt:<n>", "lte:<n>", "contains:<v>", "not"}

func applyFilter(f string, v any, ok bool) (any, bool) {
	name, arg, _ := strings.Cut(f, ":")
	name = strings.TrimSpace(name)
	arg = unquote(arg)
	switch name {
	case "default":
		if !ok || v == nil || v == "" {
			var parsed any
			if err := json.Unmarshal([]byte(arg), &parsed); err == nil {
				return parsed, true
			}
			return arg, true
		}
	case "json":
		b, _ := json.Marshal(v)
		return string(b), ok
	case "string":
		return Stringify(v), ok
	case "number":
		f, err := strconv.ParseFloat(strings.TrimSpace(Stringify(v)), 64)
		if err != nil {
			return nil, false
		}
		return f, ok
	case "int":
		f, err := strconv.ParseFloat(strings.TrimSpace(Stringify(v)), 64)
		if err != nil {
			return nil, false
		}
		return float64(int64(f)), ok
	case "bool":
		b, err := strconv.ParseBool(strings.TrimSpace(Stringify(v)))
		if err != nil {
			return false, ok
		}
		return b, ok
	case "upper":
		return strings.ToUpper(Stringify(v)), ok
	case "lower":
		return strings.ToLower(Stringify(v)), ok
	case "trim":
		return strings.TrimSpace(Stringify(v)), ok
	case "urlencode":
		return url.QueryEscape(Stringify(v)), ok
	case "base64":
		return base64.StdEncoding.EncodeToString([]byte(Stringify(v))), ok
	case "base64decode":
		b, err := base64.StdEncoding.DecodeString(Stringify(v))
		if err != nil {
			return nil, false
		}
		return string(b), ok
	case "xml":
		return html.EscapeString(Stringify(v)), ok
	case "length":
		switch t := v.(type) {
		case []any:
			return float64(len(t)), ok
		case map[string]any:
			return float64(len(t)), ok
		case string:
			return float64(len(t)), ok
		}
		return float64(0), ok
	case "join":
		if arr, isArr := v.([]any); isArr {
			ss := make([]string, len(arr))
			for i, a := range arr {
				ss[i] = Stringify(a)
			}
			return strings.Join(ss, arg), ok
		}
	case "first":
		if arr, isArr := v.([]any); isArr && len(arr) > 0 {
			return arr[0], ok
		}
		return nil, false
	case "last":
		if arr, isArr := v.([]any); isArr && len(arr) > 0 {
			return arr[len(arr)-1], ok
		}
		return nil, false
	default:
		if out, handled := applyListFilter(name, arg, v); handled {
			return out, ok
		}
	}
	return v, ok
}

// Stringify renders a JSON value as a plain string (objects as JSON).
func Stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(t), 'f', -1, 32)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(b)
	}
}
