// Package mapping implements the variable resolution engine used by every
// stage: dot-path lookup, JSONPath extraction, {{template}} interpolation,
// structured key-value mappings and nested path assignment.
//
// The workflow context is a plain JSON tree (map[string]any / []any / scalars):
//
//	order.*                      initial payload
//	steps.<stage_key>.response.*  raw (parsed) response of a completed stage
//	steps.<stage_key>.output.*    named values extracted by output extractors
//	steps.<stage_key>.status      COMPLETED | FAILED | ...
//	input.*                       stage-local input mappings (current stage only)
//	vars.*                        global variables configured in the UI
//	meta.*                        order_id, reference, workflow_key, version ...
//	fn.uuid | fn.now | fn.unix    generated values
package mapping

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ohler55/ojg/jp"
)

// segment of a parsed dot path: either a map key or an array index.
type segment struct {
	key   string
	index int
	isIdx bool
}

// parsePath parses "a.b[0].c", "a['x y'].b", "a.0.b" into segments.
func parsePath(p string) ([]segment, error) {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "$.")
	if p == "$" || p == "" {
		return nil, nil
	}
	var segs []segment
	i := 0
	for i < len(p) {
		switch p[i] {
		case '.':
			i++
		case '[':
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				return nil, fmt.Errorf("unclosed '[' in path %q", p)
			}
			inner := strings.TrimSpace(p[i+1 : i+end])
			i += end + 1
			if len(inner) >= 2 && (inner[0] == '\'' || inner[0] == '"') {
				segs = append(segs, segment{key: inner[1 : len(inner)-1]})
				continue
			}
			n, err := strconv.Atoi(inner)
			if err != nil {
				return nil, fmt.Errorf("invalid index %q in path %q", inner, p)
			}
			segs = append(segs, segment{index: n, isIdx: true})
		default:
			j := i
			for j < len(p) && p[j] != '.' && p[j] != '[' {
				j++
			}
			segs = append(segs, segment{key: p[i:j]})
			i = j
		}
	}
	return segs, nil
}

// Lookup resolves a dot path (or a JSONPath starting with "$") against data.
// For JSONPath expressions that match several nodes a []any is returned.
func Lookup(data any, path string) (any, bool) {
	path = strings.TrimSpace(path)
	if isJSONPath(path) {
		return lookupJSONPath(data, path)
	}
	segs, err := parsePath(path)
	if err != nil {
		return nil, false
	}
	cur := data
	for _, s := range segs {
		switch node := cur.(type) {
		case map[string]any:
			if s.isIdx {
				v, ok := node[strconv.Itoa(s.index)]
				if !ok {
					return nil, false
				}
				cur = v
				continue
			}
			v, ok := node[s.key]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			idx := s.index
			if !s.isIdx {
				// allow a.0.b and the virtual "length" key
				if s.key == "length" {
					cur = float64(len(node))
					continue
				}
				n, err := strconv.Atoi(s.key)
				if err != nil {
					return nil, false
				}
				idx = n
			}
			if idx < 0 {
				idx = len(node) + idx
			}
			if idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

// isJSONPath reports whether the expression needs the full JSONPath engine
// (wildcards, filters, recursive descent).
func isJSONPath(p string) bool {
	if !strings.HasPrefix(p, "$") {
		return false
	}
	return strings.ContainsAny(p, "*?()") || strings.Contains(p, "..")
}

func lookupJSONPath(data any, path string) (any, bool) {
	x, err := jp.ParseString(path)
	if err != nil {
		return nil, false
	}
	res := x.Get(data)
	if len(res) == 0 {
		// wildcard over an empty collection is a legitimate empty result
		if strings.Contains(path, "*") || strings.Contains(path, "?") {
			return []any{}, true
		}
		return nil, false
	}
	// filters and wildcards always yield a list, plain paths yield a scalar
	if len(res) == 1 && !strings.ContainsAny(path, "*?") && !strings.Contains(path, "..") {
		return res[0], true
	}
	return res, true
}

// SetPath assigns value at a dot path inside root, creating intermediate maps
// and arrays as needed. root must be a map.
func SetPath(root map[string]any, path string, value any) error {
	segs, err := parsePath(path)
	if err != nil {
		return err
	}
	if len(segs) == 0 {
		return fmt.Errorf("empty target path")
	}
	var cur any = root
	for i, s := range segs {
		last := i == len(segs)-1
		var next segment
		if !last {
			next = segs[i+1]
		}
		newChild := func() any {
			if next.isIdx {
				return []any{}
			}
			return map[string]any{}
		}
		switch node := cur.(type) {
		case map[string]any:
			if last {
				node[s.key] = value
				return nil
			}
			child, ok := node[s.key]
			if !ok || child == nil {
				child = newChild()
				node[s.key] = child
			}
			// arrays may need to grow; re-read after possible growth
			if arr, isArr := child.([]any); isArr && next.isIdx {
				if next.index >= len(arr) {
					grown := make([]any, next.index+1)
					copy(grown, arr)
					node[s.key] = grown
					child = grown
				}
			}
			cur = child
		case []any:
			if !s.isIdx || s.index < 0 || s.index >= len(node) {
				return fmt.Errorf("index out of range at %q", path)
			}
			if last {
				node[s.index] = value
				return nil
			}
			child := node[s.index]
			if child == nil {
				child = newChild()
				node[s.index] = child
			}
			if arr, isArr := child.([]any); isArr && next.isIdx && next.index >= len(arr) {
				grown := make([]any, next.index+1)
				copy(grown, arr)
				node[s.index] = grown
				child = grown
			}
			cur = child
		default:
			return fmt.Errorf("cannot set %q: %q is not an object", path, s.key)
		}
	}
	return nil
}
