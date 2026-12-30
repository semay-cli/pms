package engine

import (
	"net/http"
	"testing"

	"pms/internal/executor"
	"pms/internal/seed"
)

// Every seeded demo must pass the same validation as a publish from the UI.
func TestSeededDemosValidate(t *testing.T) {
	e := New(nil, nil, &executor.Runner{Registry: executor.NewDefaultRegistry(&executor.Deps{HTTP: http.DefaultClient})})
	for _, d := range seed.Demos() {
		for _, is := range e.Validate(d.Def()) {
			if is.Level == "error" {
				t.Errorf("%s: %s %s", d.Key, is.StageKey, is.Message)
			}
		}
	}
}
