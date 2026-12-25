package mapping

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

// applyListFilter implements the collection and comparison filters:
//
//	rows | where:"status=ACTIVE"   keep items whose path equals the value
//	rows | where:"active"          keep items whose path is truthy
//	rows | pluck:"customer.id"     the value at path of every item
//	nums | sum / min / max         numeric aggregates (non-numbers skipped)
//	list | unique / flatten / compact
//	obj  | keys / values
//	x | eq:"A"  ne:"A"  gt:5  gte:5  lt:5  lte:5  contains:"x"  not   (booleans)
func applyListFilter(name, arg string, v any) (any, bool) {
	switch name {
	case "where":
		path, want, hasWant := strings.Cut(arg, "=")
		path = strings.TrimSpace(path)
		var neg bool
		if strings.HasSuffix(path, "!") { // where:"status!=DONE"
			neg, path = true, strings.TrimSpace(strings.TrimSuffix(path, "!"))
		}
		out := []any{}
		for _, it := range asList(v) {
			got, _ := Lookup(it, path)
			keep := Truthy(got)
			if hasWant {
				keep = looseEqual(got, strings.TrimSpace(want))
			}
			if keep != neg {
				out = append(out, it)
			}
		}
		return out, true
	case "pluck", "map":
		out := []any{}
		for _, it := range asList(v) {
			got, _ := Lookup(it, arg)
			out = append(out, got)
		}
		return out, true
	case "sum", "min", "max":
		var acc float64
		n := 0
		for _, it := range asList(v) {
			f, err := strconv.ParseFloat(strings.TrimSpace(Stringify(it)), 64)
			if err != nil {
				continue
			}
			switch {
			case n == 0 && name != "sum":
				acc = f
			case name == "sum":
				acc += f
			case name == "min":
				acc = math.Min(acc, f)
			default:
				acc = math.Max(acc, f)
			}
			n++
		}
		if n == 0 && name != "sum" {
			return nil, true
		}
		return acc, true
	case "unique":
		seen := map[string]bool{}
		out := []any{}
		for _, it := range asList(v) {
			k := Stringify(it)
			if !seen[k] {
				seen[k] = true
				out = append(out, it)
			}
		}
		return out, true
	case "flatten":
		out := []any{}
		for _, it := range asList(v) {
			out = append(out, asList(it)...)
		}
		return out, true
	case "compact":
		out := []any{}
		for _, it := range asList(v) {
			if it != nil && it != "" {
				out = append(out, it)
			}
		}
		return out, true
	case "keys", "values":
		m, isMap := v.(map[string]any)
		if !isMap {
			return []any{}, true
		}
		out := make([]any, 0, len(m))
		for _, k := range sortedKeys(m) {
			if name == "keys" {
				out = append(out, k)
			} else {
				out = append(out, m[k])
			}
		}
		return out, true
	case "eq":
		return looseEqual(v, arg), true
	case "ne":
		return !looseEqual(v, arg), true
	case "gt", "gte", "lt", "lte":
		a, err1 := strconv.ParseFloat(strings.TrimSpace(Stringify(v)), 64)
		b, err2 := strconv.ParseFloat(strings.TrimSpace(arg), 64)
		if err1 != nil || err2 != nil {
			return false, true
		}
		switch name {
		case "gt":
			return a > b, true
		case "gte":
			return a >= b, true
		case "lt":
			return a < b, true
		}
		return a <= b, true
	case "contains":
		switch t := v.(type) {
		case []any:
			for _, it := range t {
				if looseEqual(it, arg) {
					return true, true
				}
			}
			return false, true
		case map[string]any:
			_, has := t[arg]
			return has, true
		}
		return strings.Contains(Stringify(v), arg), true
	case "not":
		return !Truthy(v), true
	}
	return nil, false
}

// looseEqual compares a value with a filter argument: numerically when both
// are numbers, otherwise as strings (so 5 eq "5", true eq "true").
func looseEqual(v any, arg string) bool {
	s := Stringify(v)
	if a, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
		if b, err := strconv.ParseFloat(strings.TrimSpace(arg), 64); err == nil {
			return a == b
		}
	}
	if arg == "null" {
		return v == nil
	}
	return s == arg
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys) // deterministic, like encoding/json
	return keys
}
