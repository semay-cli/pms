package mapping

import (
	"encoding/json"
	"reflect"
	"testing"
)

func iterCtx(t *testing.T) map[string]any {
	var ctx map[string]any
	if err := json.Unmarshal([]byte(`{
	  "order": {"id": "O-1", "tags": ["a", "b", "c"], "customer": {"id": "C9"}},
	  "steps": {
	    "rows": {"response": {"rows": [
	      {"sku": "S1", "qty": 2, "price": 5, "status": "ACTIVE", "lines": [{"n": 1}, {"n": 2}]},
	      {"sku": "S2", "qty": 0, "price": 7, "status": "DONE",   "lines": []},
	      {"sku": "S3", "qty": "4", "price": 1.5, "status": "ACTIVE", "lines": [{"n": 3}]}
	    ]}},
	    "soap": {"response": {"Item": {"Code": "X"}}},
	    "evil": {"response": {"rows": [{"name": "{{vars.SECRET}}"}]}}
	  },
	  "vars": {"SECRET": "s3cret"}
	}`), &ctx); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func asJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestMapDirectiveInJSONBody(t *testing.T) {
	r := NewResolver(iterCtx(t))
	got, err := r.ResolveJSONTemplate(`{
	  "order_id": "{{order.id}}",
	  "items": {
	    "$map": "steps.rows.response.rows", "$as": "row",
	    "$where": "row.qty",
	    "$to": {"sku": "{{row.sku}}", "qty": "{{row.qty | int}}", "line": "{{loop.number}}", "customer": "{{order.customer.id}}",
	            "ns": {"$map": "{{row.lines}}", "$as": "l", "$to": "{{l.n}}"}}
	  },
	  "skus": {"$map": "steps.rows.response.rows", "$to": "{{item.sku}}"},
	  "single": {"$map": "steps.soap.response.Item", "$to": "{{item.Code}}"},
	  "none": {"$map": "steps.missing.rows", "$to": "{{item}}"},
	  "keep": {"$map": "steps.rows.response.rows", "$where": "{{item.status | eq:ACTIVE}}"}
	}`)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"items":[{"customer":"C9","line":1,"ns":[1,2],"qty":2,"sku":"S1"},{"customer":"C9","line":2,"ns":[3],"qty":4,"sku":"S3"}],` +
		`"keep":[{"lines":[{"n":1},{"n":2}],"price":5,"qty":2,"sku":"S1","status":"ACTIVE"},{"lines":[{"n":3}],"price":1.5,"qty":"4","sku":"S3","status":"ACTIVE"}],` +
		`"none":[],"order_id":"O-1","single":["X"],"skus":["S1","S2","S3"]}`
	if s := asJSON(got); s != want {
		t.Fatalf("got  %s\nwant %s", s, want)
	}
}

func TestMapDirectiveInKeyValueMapping(t *testing.T) {
	r := NewResolver(iterCtx(t))
	obj, err := r.BuildObject([]KV{
		{Key: "lines", Value: `{"$map":"steps.rows.response.rows","$as":"r","$to":{"code":"{{r.sku}}","amount":"{{r.price}}"}}`},
		{Key: "count", Value: "{{steps.rows.response.rows | length}}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := asJSON(obj); s != `{"count":3,"lines":[{"amount":5,"code":"S1"},{"amount":7,"code":"S2"},{"amount":1.5,"code":"S3"}]}` {
		t.Fatal(s)
	}
}

func TestEachBlockInText(t *testing.T) {
	r := NewResolver(iterCtx(t))
	xml := r.String(`<Items>{{#each steps.rows.response.rows as row}}<Item n="{{loop.number}}" sku="{{row.sku}}">{{#each row.lines as l sep=","}}{{l.n}}{{/each}}</Item>{{/each}}</Items>`, EscapeXML)
	if want := `<Items><Item n="1" sku="S1">1,2</Item><Item n="2" sku="S2"></Item><Item n="3" sku="S3">3</Item></Items>`; xml != want {
		t.Fatalf("got %s", xml)
	}
	if s := r.String(`tags: {{#each order.tags sep=", "}}{{item | upper}}{{/each}}.`, EscapeNone); s != "tags: A, B, C." {
		t.Fatal(s)
	}
	// values containing "{{" are data, never evaluated again
	if s := r.String(`{{#each steps.evil.response.rows as x}}{{x.name}}{{/each}}`, EscapeNone); s != "{{vars.SECRET}}" {
		t.Fatalf("re-evaluated: %s", s)
	}
	if s := asJSON(NewResolver(iterCtx(t)).Deep(map[string]any{"n": map[string]any{"$map": "steps.evil.response.rows", "$to": "{{item.name}}"}})); s != `{"n":["{{vars.SECRET}}"]}` {
		t.Fatalf("re-evaluated: %s", s)
	}
	// an unclosed block is reported, not silently swallowed
	r2 := NewResolver(iterCtx(t))
	_ = r2.String(`{{#each order.tags}}x`, EscapeNone)
	if len(r2.Missing) == 0 {
		t.Fatal("unclosed block not reported")
	}
}

func TestListFilters(t *testing.T) {
	r := NewResolver(iterCtx(t))
	cases := map[string]any{
		`{{steps.rows.response.rows | where:"status=ACTIVE" | pluck:"sku"}}`: []any{"S1", "S3"},
		`{{steps.rows.response.rows | where:"status!=ACTIVE" | pluck:sku}}`:  []any{"S2"},
		`{{steps.rows.response.rows | where:qty | length}}`:                  float64(2),
		`{{steps.rows.response.rows | pluck:price | sum}}`:                   13.5,
		`{{steps.rows.response.rows | pluck:price | max}}`:                   float64(7),
		`{{steps.rows.response.rows | pluck:price | min}}`:                   1.5,
		`{{steps.rows.response.rows | pluck:lines | flatten | pluck:n}}`:     []any{float64(1), float64(2), float64(3)},
		`{{steps.rows.response.rows | pluck:status | unique}}`:               []any{"ACTIVE", "DONE"},
		`{{order.customer | keys}}`:                                          []any{"id"},
		`{{order.tags | contains:b}}`:                                        true,
		`{{order.id | eq:"O-1"}}`:                                            true,
		`{{order.id | ne:"O-1" | not}}`:                                      true,
		`{{steps.rows.response.rows | first | pluck:sku}}`:                   []any{"S1"},
	}
	for tpl, want := range cases {
		if got := r.Value(tpl); !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, want %#v", tpl, got, want)
		}
	}
}
