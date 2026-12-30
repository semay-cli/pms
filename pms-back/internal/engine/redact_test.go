package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"pms/internal/executor"
)

func TestRedactorHidesSecretsEverywhere(t *testing.T) {
	r := newRedactor([]string{"s3cr3t/key+x", "ab"}) // "ab" is too short to replace
	res := &executor.Result{
		Request:  map[string]any{"url": "https://x/api?api_key=s3cr3t%2Fkey%2Bx", "headers": map[string]any{"X": "Bearer s3cr3t/key+x"}},
		Response: "echo s3cr3t/key+x ab",
		Output:   map[string]any{"token": "s3cr3t/key+x"},
		Error:    "call failed with s3cr3t/key+x",
	}
	r.result(res)
	for _, v := range []any{res.Request, res.Response, res.Output, res.Error} {
		s := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(toJSON(v), "%2f", "/"), "%2b", "+"))
		if strings.Contains(s, "s3cr3t") {
			t.Errorf("secret leaked: %s", toJSON(v))
		}
	}
	if !strings.Contains(toJSON(res.Response), " ab") {
		t.Errorf("short value must not be replaced: %v", res.Response)
	}
	var nilR *redactor
	if nilR.str("x") != "x" || nilR.value(1) != 1 {
		t.Error("nil redactor must be a no-op")
	}
}

func toJSON(v any) string {
	switch x := v.(type) {
	case string:
		return x
	}
	b, _ := jsonMarshal(v)
	return string(b)
}

var jsonMarshal = func(v any) ([]byte, error) { return json.Marshal(v) }
