// Package rules evaluates the UI-built condition trees used by Decision
// stages (and optional stage guards). A condition is either a rule
// (left operator right) or a group of conditions joined by AND / OR.
package rules

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"pms/internal/mapping"
)

type Condition struct {
	// "group" or "rule" (inferred when empty)
	Type       string      `json:"type,omitempty"`
	Logic      string      `json:"logic,omitempty"` // AND | OR
	Not        bool        `json:"not,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`

	Left     string `json:"left,omitempty"`     // path or template, e.g. steps.credit.output.score
	Operator string `json:"operator,omitempty"` // eq, neq, gt, ...
	Right    string `json:"right,omitempty"`    // literal, path or template
	// "value" (literal, default) or "path" (resolved from context)
	RightType string `json:"right_type,omitempty"`
}

func (c Condition) isGroup() bool {
	return c.Type == "group" || (c.Type == "" && len(c.Conditions) > 0)
}

// Trace records the evaluation of each rule (shown in the UI preview).
type Trace struct {
	Left     string `json:"left"`
	Operator string `json:"operator"`
	Right    string `json:"right"`
	LeftVal  any    `json:"left_value"`
	RightVal any    `json:"right_value"`
	Result   bool   `json:"result"`
	Error    string `json:"error,omitempty"`
}

// Operators supported by the condition builder, with their symbol aliases.
var Operators = []string{"eq", "neq", "gt", "gte", "lt", "lte", "contains", "not_contains", "starts_with",
	"ends_with", "in", "not_in", "exists", "not_exists", "empty", "not_empty", "is_true", "is_false", "matches"}

var aliases = map[string]string{
	"==": "eq", "=": "eq", "!=": "neq", "<>": "neq", ">": "gt", ">=": "gte", "<": "lt", "<=": "lte",
	"equals": "eq", "not_equals": "neq",
}

// Evaluate evaluates c against the context.
func Evaluate(c Condition, ctx map[string]any) (bool, []Trace) {
	var traces []Trace
	res := eval(c, ctx, &traces)
	return res, traces
}

func eval(c Condition, ctx map[string]any, traces *[]Trace) bool {
	var res bool
	if c.isGroup() {
		logic := strings.ToUpper(c.Logic)
		if len(c.Conditions) == 0 {
			res = true
		} else if logic == "OR" {
			res = false
			for _, sub := range c.Conditions {
				if eval(sub, ctx, traces) {
					res = true
					break
				}
			}
		} else {
			res = true
			for _, sub := range c.Conditions {
				if !eval(sub, ctx, traces) {
					res = false
					break
				}
			}
		}
	} else if c.Type == "" && c.Left == "" && c.Operator == "" {
		res = true // empty condition always matches
	} else {
		res = evalRule(c, ctx, traces)
	}
	if c.Not {
		return !res
	}
	return res
}

func evalRule(c Condition, ctx map[string]any, traces *[]Trace) bool {
	r := mapping.NewResolver(ctx)
	op := strings.ToLower(strings.TrimSpace(c.Operator))
	if a, ok := aliases[op]; ok {
		op = a
	}
	left, leftOK := resolveOperand(r, c.Left, true)
	var right any
	if c.RightType == "path" {
		right, _ = resolveOperand(r, c.Right, true)
	} else {
		right = parseLiteral(r, c.Right)
	}
	t := Trace{Left: c.Left, Operator: op, Right: c.Right, LeftVal: left, RightVal: right}
	res, err := compare(op, left, leftOK, right)
	t.Result = res
	if err != nil {
		t.Error = err.Error()
	}
	*traces = append(*traces, t)
	return res
}

func resolveOperand(r *mapping.Resolver, expr string, isPath bool) (any, bool) {
	e := strings.TrimSpace(expr)
	if e == "" {
		return nil, false
	}
	if mapping.HasPlaceholder(e) {
		before := len(r.Missing)
		v := r.Value(e)
		return v, len(r.Missing) == before
	}
	if isPath {
		return r.Eval(e)
	}
	return e, true
}

// parseLiteral: templates are resolved, JSON literals parsed, else string.
func parseLiteral(r *mapping.Resolver, s string) any {
	if mapping.HasPlaceholder(s) {
		return r.Value(s)
	}
	t := strings.TrimSpace(s)
	var v any
	if err := json.Unmarshal([]byte(t), &v); err == nil {
		return v
	}
	return s
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case bool:
		return 0, false
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(t) == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

func equal(a, b any) bool {
	if fa, ok := toFloat(a); ok {
		if fb, ok := toFloat(b); ok {
			return fa == fb
		}
	}
	if ba, ok := a.(bool); ok {
		switch bb := b.(type) {
		case bool:
			return ba == bb
		case string:
			return strconv.FormatBool(ba) == strings.ToLower(strings.TrimSpace(bb))
		}
	}
	if bb, ok := b.(bool); ok {
		if sa, ok := a.(string); ok {
			return strconv.FormatBool(bb) == strings.ToLower(strings.TrimSpace(sa))
		}
	}
	return mapping.Stringify(a) == mapping.Stringify(b)
}

func listOf(v any) []any {
	switch t := v.(type) {
	case []any:
		return t
	case string:
		// comma separated literal list
		parts := strings.Split(t, ",")
		out := make([]any, len(parts))
		for i, p := range parts {
			out[i] = strings.TrimSpace(p)
		}
		return out
	}
	return []any{v}
}

func compare(op string, left any, leftOK bool, right any) (bool, error) {
	switch op {
	case "exists":
		return leftOK && left != nil, nil
	case "not_exists":
		return !leftOK || left == nil, nil
	case "empty":
		return isEmpty(left), nil
	case "not_empty":
		return !isEmpty(left), nil
	case "is_true":
		return equal(left, true), nil
	case "is_false":
		return !equal(left, true), nil
	case "eq":
		return equal(left, right), nil
	case "neq":
		return !equal(left, right), nil
	case "gt", "gte", "lt", "lte":
		lf, ok1 := toFloat(left)
		rf, ok2 := toFloat(right)
		if !ok1 || !ok2 {
			// fall back to lexical comparison (dates in ISO format compare fine)
			ls, rs := mapping.Stringify(left), mapping.Stringify(right)
			if !leftOK {
				return false, fmt.Errorf("left operand not found")
			}
			switch op {
			case "gt":
				return ls > rs, nil
			case "gte":
				return ls >= rs, nil
			case "lt":
				return ls < rs, nil
			default:
				return ls <= rs, nil
			}
		}
		switch op {
		case "gt":
			return lf > rf, nil
		case "gte":
			return lf >= rf, nil
		case "lt":
			return lf < rf, nil
		default:
			return lf <= rf, nil
		}
	case "contains", "not_contains":
		var res bool
		switch t := left.(type) {
		case []any:
			for _, item := range t {
				if equal(item, right) {
					res = true
					break
				}
			}
		case map[string]any:
			_, res = t[mapping.Stringify(right)]
		default:
			res = strings.Contains(mapping.Stringify(left), mapping.Stringify(right))
		}
		if op == "not_contains" {
			return !res, nil
		}
		return res, nil
	case "starts_with":
		return strings.HasPrefix(mapping.Stringify(left), mapping.Stringify(right)), nil
	case "ends_with":
		return strings.HasSuffix(mapping.Stringify(left), mapping.Stringify(right)), nil
	case "in", "not_in":
		found := false
		for _, item := range listOf(right) {
			if equal(left, item) {
				found = true
				break
			}
		}
		if op == "not_in" {
			return !found, nil
		}
		return found, nil
	case "matches":
		re, err := regexp.Compile(mapping.Stringify(right))
		if err != nil {
			return false, err
		}
		return re.MatchString(mapping.Stringify(left)), nil
	}
	return false, fmt.Errorf("unknown operator %q", op)
}
