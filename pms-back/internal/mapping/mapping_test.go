package mapping

import (
	"encoding/json"
	"reflect"
	"testing"
)

func ctx() map[string]any {
	var c map[string]any
	_ = json.Unmarshal([]byte(`{
		"order": {"id": "SO-1", "qty": 3, "customer": {"name": "Acme \"Co\"", "tier": "GOLD"},
		          "items": [{"sku": "A", "in_stock": true}, {"sku": "B", "in_stock": false}]},
		"steps": {"credit": {"output": {"score": 720}, "response": {"data": {"x": 1}}}},
		"vars": {"BASE": "http://svc"}
	}`), &c)
	return c
}

func TestLookup(t *testing.T) {
	c := ctx()
	cases := map[string]any{
		"order.id":                                  "SO-1",
		"order.items[1].sku":                        "B",
		"order.items.0.sku":                         "A",
		"order.items[-1].sku":                       "B",
		"order.items.length":                        float64(2),
		"$.order.customer.tier":                     "GOLD",
		"steps.credit.output.score":                 float64(720),
		"order['customer']['tier']":                 "GOLD",
		"$.order.items[?(@.in_stock == false)].sku": []any{"B"},
		"$.order.items[*].sku":                      []any{"A", "B"},
	}
	for path, want := range cases {
		got, ok := Lookup(c, path)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("Lookup(%q) = %#v,%v want %#v", path, got, ok, want)
		}
	}
	if _, ok := Lookup(c, "order.nope.x"); ok {
		t.Error("expected missing path")
	}
}

func TestTemplates(t *testing.T) {
	r := NewResolver(ctx())
	if got := r.String("{{vars.BASE}}/orders/{{order.id}}?q={{order.customer.name | urlencode}}", EscapeNone); got != "http://svc/orders/SO-1?q=Acme+%22Co%22" {
		t.Errorf("String = %q", got)
	}
	if got := r.Value("{{order.qty}}"); got != float64(3) {
		t.Errorf("Value keeps type: %#v", got)
	}
	if got := r.Value("{{order.missing | default:\"x\"}}"); got != "x" {
		t.Errorf("default filter: %#v", got)
	}
	if got := r.Value("{{order.items | length}}"); got != float64(2) {
		t.Errorf("length: %#v", got)
	}
	if got := r.String("<n>{{order.customer.name}}</n>", EscapeXML); got != "<n>Acme &#34;Co&#34;</n>" {
		t.Errorf("xml escape: %q", got)
	}
	if len(r.Missing) != 1 || r.Missing[0] != "order.missing" {
		t.Errorf("missing tracking: %v", r.Missing)
	}
}

func TestJSONTemplate(t *testing.T) {
	r := NewResolver(ctx())
	// valid JSON template keeps native types for whole-string placeholders
	v, err := r.ResolveJSONTemplate(`{"id":"{{order.id}}","qty":"{{order.qty}}","items":"{{order.items}}","msg":"hi {{order.customer.name}}"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["qty"] != float64(3) || m["msg"] != `hi Acme "Co"` || len(m["items"].([]any)) != 2 {
		t.Errorf("json template: %#v", m)
	}
	// text template with unquoted placeholders
	v, err = r.ResolveJSONTemplate(`{"qty": {{order.qty}}, "name": "n={{order.customer.name}}", "c": {{order.customer}}}`)
	if err != nil {
		t.Fatal(err)
	}
	m = v.(map[string]any)
	if m["qty"] != float64(3) || m["name"] != `n=Acme "Co"` || m["c"].(map[string]any)["tier"] != "GOLD" {
		t.Errorf("text json template: %#v", m)
	}
}

func TestBuildObject(t *testing.T) {
	r := NewResolver(ctx())
	obj, err := r.BuildObject([]KV{
		{Key: "customer.name", Value: "order.customer.name"},
		{Key: "lines[1].sku", Value: "order.items[1].sku"},
		{Key: "score", Value: "steps.credit.output.score"},
		{Key: "literal", Value: "42"},
		{Key: "text", Value: "Order {{order.id}}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(obj)
	want := `{"customer":{"name":"Acme \"Co\""},"lines":[null,{"sku":"B"}],"literal":42,"score":720,"text":"Order SO-1"}`
	if string(b) != want {
		t.Errorf("BuildObject = %s\nwant %s", b, want)
	}
}

func TestExtract(t *testing.T) {
	resp := map[string]any{"data": map[string]any{"customer": map[string]any{"creditScore": 640.0}}}
	v, ok := Extract(resp, ctx(), "$.data.customer.creditScore", nil)
	if !ok || v != 640.0 {
		t.Errorf("extract jsonpath: %v %v", v, ok)
	}
	v, ok = Extract(resp, ctx(), "data.missing", json.RawMessage(`"n/a"`))
	if !ok || v != "n/a" {
		t.Errorf("extract default: %v %v", v, ok)
	}
	v, _ = Extract(resp, ctx(), "{{order.id}}-{{steps.credit.output.score}}", nil)
	if v != "SO-1-720" {
		t.Errorf("extract template: %v", v)
	}
}
