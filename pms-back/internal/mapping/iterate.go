package mapping

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Iteration lets templates build lists from lists (rows of a database stage,
// an array in an upstream response, an order's items ...).
//
// JSON bodies and mappings use the $map directive, which keeps native types:
//
//	"items": {
//	  "$map":   "steps.get_rows.response.rows",     // list: path or {{template}}
//	  "$as":    "row",                              // item name (default "item")
//	  "$where": "{{row.qty | gt:0}}",               // optional: keep truthy items
//	  "$to":    { "sku": "{{row.sku}}", "qty": "{{row.qty | int}}", "n": "{{loop.number}}" }
//	}
//
// Text bodies (raw, SOAP/XML) use a block:
//
//	{{#each steps.get_rows.response.rows as row}}<Item sku="{{row.sku}}"/>{{/each}}
//	{{#each order.tags as t sep=", "}}{{t}}{{/each}}
//
// Inside both, loop.index (0-based), loop.number (1-based), loop.count,
// loop.first and loop.last are available ($where runs first, so in $to they
// describe the filtered list), and every outer variable (order.*,
// steps.*, an outer loop's item ...) stays visible, so loops nest.

const (
	mapKey   = "$map"
	asKey    = "$as"
	whereKey = "$where"
	toKey    = "$to"
)

var eachOpenRe = regexp.MustCompile(`\{\{\s*#each\s+(.+?)\s*\}\}`)
var eachCloseRe = regexp.MustCompile(`\{\{\s*/each\s*\}\}`)
var eachHeadRe = regexp.MustCompile(`^(.+?)(?:\s+as\s+([A-Za-z_]\w*))?(?:\s+sep\s*=\s*("(?:[^"\\]|\\.)*"|'[^']*'))?$`)

// isMapDirective reports whether an object is a {"$map": ...} directive.
func isMapDirective(m map[string]any) bool {
	_, ok := m[mapKey]
	return ok
}

// asList turns a resolved value into the items to iterate: arrays as they are,
// nil as no items, anything else (e.g. a single XML element converted to an
// object) as a one-item list.
func asList(v any) []any {
	switch t := v.(type) {
	case nil:
		return nil
	case []any:
		return t
	}
	return []any{v}
}

// child returns a resolver whose context adds the loop variables on top of the
// parent's (shallow copy: the parent context is never modified).
func (r *Resolver) child(alias string, item any, i, n int) *Resolver {
	ctx := make(map[string]any, len(r.Ctx)+2)
	maps.Copy(ctx, r.Ctx)
	ctx[alias] = item
	ctx["loop"] = map[string]any{
		"index": float64(i), "number": float64(i + 1), "count": float64(n),
		"first": i == 0, "last": i == n-1,
	}
	return &Resolver{Ctx: ctx}
}

func (r *Resolver) adopt(c *Resolver) {
	for _, m := range c.Missing {
		r.Missing = appendUnique(r.Missing, m)
	}
}

func appendUnique(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// resolveExpr resolves a loop expression ($map, $where, #each): a {{template}}, or a
// bare path, which may start at a loop alias ("row.lines").
func (r *Resolver) resolveExpr(expr string) any {
	e := strings.TrimSpace(expr)
	if e == "" {
		return nil
	}
	if HasPlaceholder(e) {
		return r.Value(e)
	}
	v, _ := r.Eval(e)
	return v
}

// evalMap evaluates a $map directive.
func (r *Resolver) evalMap(m map[string]any) []any {
	src, _ := m[mapKey].(string)
	alias, _ := m[asKey].(string)
	alias = strings.TrimSpace(alias)
	if alias == "" {
		alias = "item"
	}
	where, _ := m[whereKey].(string)
	tpl, hasTo := m[toKey]

	items := asList(r.resolveExpr(src))
	// filter first, so loop.* inside $to describes the new list (1, 2, 3 …)
	if strings.TrimSpace(where) != "" {
		kept := make([]any, 0, len(items))
		for i, it := range items {
			c := r.child(alias, it, i, len(items))
			if Truthy(c.resolveExpr(where)) {
				kept = append(kept, it)
			}
			r.adopt(c)
		}
		items = kept
	}
	if !hasTo {
		return items
	}
	out := make([]any, 0, len(items))
	for i, it := range items {
		c := r.child(alias, it, i, len(items))
		out = append(out, c.Deep(tpl))
		r.adopt(c)
	}
	return out
}

// expandEach renders a text template that contains {{#each}}…{{/each}}
// blocks. Text outside blocks goes through plain (placeholder interpolation);
// block bodies are rendered once per item. Output is never re-scanned, so
// values that happen to contain "{{" are not evaluated.
func (r *Resolver) expandEach(tpl string, esc Escape, plain func(string) string) string {
	var b strings.Builder
	rest := tpl
	for {
		open := eachOpenRe.FindStringSubmatchIndex(rest)
		if open == nil {
			b.WriteString(plain(rest))
			return b.String()
		}
		b.WriteString(plain(rest[:open[0]]))
		head := rest[open[2]:open[3]]
		body, after, ok := matchEach(rest[open[1]:])
		if !ok { // unbalanced: drop the stray tag, keep the rest
			r.Missing = appendUnique(r.Missing, "{{#each "+head+"}} without {{/each}}")
			b.WriteString(plain(rest[open[1]:]))
			return b.String()
		}
		b.WriteString(r.renderEach(head, body, esc))
		rest = after
	}
}

// matchEach finds the {{/each}} that closes the block starting at s, honouring
// nested blocks. It returns the block body and the text after the close tag.
func matchEach(s string) (body, after string, ok bool) {
	depth, pos := 1, 0
	for {
		c := eachCloseRe.FindStringIndex(s[pos:])
		if c == nil {
			return "", "", false
		}
		o := eachOpenRe.FindStringIndex(s[pos:])
		if o != nil && o[0] < c[0] {
			depth++
			pos += o[1]
			continue
		}
		depth--
		if depth == 0 {
			return s[:pos+c[0]], s[pos+c[1]:], true
		}
		pos += c[1]
	}
}

func (r *Resolver) renderEach(head, body string, esc Escape) string {
	m := eachHeadRe.FindStringSubmatch(strings.TrimSpace(head))
	if m == nil {
		return ""
	}
	alias := m[2]
	if alias == "" {
		alias = "item"
	}
	sep := ""
	if m[3] != "" {
		sep = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\"`, `"`).Replace(m[3][1 : len(m[3])-1])
	}
	items := asList(r.resolveExpr(m[1]))
	parts := make([]string, 0, len(items))
	for i, it := range items {
		c := r.child(alias, it, i, len(items))
		parts = append(parts, c.String(body, esc))
		r.adopt(c)
	}
	return strings.Join(parts, sep)
}

// Truthy is the template notion of "true": false, nil, 0, "", "false", "0",
// empty lists and empty objects are false; everything else is true.
func Truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		s := strings.TrimSpace(strings.ToLower(t))
		return s != "" && s != "false" && s != "0" && s != "null"
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}
