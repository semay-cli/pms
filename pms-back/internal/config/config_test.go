package config

import "testing"

func TestAPIDocsDefault(t *testing.T) {
	for _, tc := range []struct {
		env, flag string
		want      bool
	}{
		{"development", "", true},
		{"production", "", false},
		{"Prod", "", false},
		{"production", "true", true},
		{"development", "false", false},
	} {
		t.Setenv("APP_ENV", tc.env)
		t.Setenv("API_DOCS_ENABLED", tc.flag)
		if got := Load().APIDocs; got != tc.want {
			t.Errorf("APP_ENV=%s API_DOCS_ENABLED=%q: got %v, want %v", tc.env, tc.flag, got, tc.want)
		}
	}
}
