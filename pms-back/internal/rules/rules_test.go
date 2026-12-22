package rules

import (
	"encoding/json"
	"testing"
)

func TestEvaluate(t *testing.T) {
	var ctx map[string]any
	_ = json.Unmarshal([]byte(`{"order":{"total":900,"tags":["vip","eu"],"country":"US"},
		"steps":{"tier":{"output":{"tier":"GOLD","limit":1000}},"inv":{"output":{"available":true}}}}`), &ctx)

	cond := func(s string) Condition {
		var c Condition
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	cases := []struct {
		name string
		c    string
		want bool
	}{
		{"gt", `{"left":"order.total","operator":">","right":"500"}`, true},
		{"path compare", `{"left":"order.total","operator":"lte","right":"steps.tier.output.limit","right_type":"path"}`, true},
		{"in list", `{"left":"steps.tier.output.tier","operator":"in","right":"GOLD,PLATINUM"}`, true},
		{"contains array", `{"left":"order.tags","operator":"contains","right":"vip"}`, true},
		{"is_true", `{"left":"steps.inv.output.available","operator":"is_true"}`, true},
		{"exists missing", `{"left":"order.nope","operator":"exists"}`, false},
		{"and group", `{"type":"group","logic":"AND","conditions":[
			{"left":"order.country","operator":"eq","right":"US"},
			{"left":"order.total","operator":"gte","right":"1000"}]}`, false},
		{"or nested", `{"type":"group","logic":"OR","conditions":[
			{"left":"order.country","operator":"eq","right":"DE"},
			{"type":"group","logic":"AND","conditions":[{"left":"order.total","operator":"<","right":"1000"}]}]}`, true},
		{"not", `{"not":true,"left":"order.country","operator":"eq","right":"US"}`, false},
		{"regex", `{"left":"order.country","operator":"matches","right":"^U[SK]$"}`, true},
		{"template right", `{"left":"order.total","operator":"lt","right":"{{steps.tier.output.limit}}"}`, true},
	}
	for _, tc := range cases {
		got, tr := Evaluate(cond(tc.c), ctx)
		if got != tc.want {
			t.Errorf("%s: got %v want %v (trace %+v)", tc.name, got, tc.want, tr)
		}
	}
}
