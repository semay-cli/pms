package api

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"sort"

	"pms/internal/domain"
	"pms/internal/executor"
)

// ImportPlan is the dry-run answer of POST /workflows/import?dry_run=true:
// what would change compared with the version currently published here,
// and what this environment is missing for the workflow to run.
type ImportPlan struct {
	WorkflowKey        string           `json:"workflow_key"`
	WorkflowExists     bool             `json:"workflow_exists"`
	ComparedTo         int              `json:"compared_to_version,omitempty"` // published version number (0 = none)
	StagesAdded        []string         `json:"stages_added"`
	StagesRemoved      []string         `json:"stages_removed"`
	StagesChanged      []string         `json:"stages_changed"`
	TransitionsAdded   []string         `json:"transitions_added"`
	TransitionsRemoved []string         `json:"transitions_removed"`
	MissingVariables   []string         `json:"missing_variables"`   // vars.* referenced but not defined here
	MissingConnections []string         `json:"missing_connections"` // database stages' connections not defined here
	Issues             []map[string]any `json:"issues"`
}

var varRefRe = regexp.MustCompile(`vars\.([A-Za-z_][A-Za-z0-9_]*)`)

func (s *Server) planImport(ctx context.Context, doc *exportDoc) (*ImportPlan, error) {
	p := &ImportPlan{WorkflowKey: doc.Workflow.Key, StagesAdded: []string{}, StagesRemoved: []string{}, StagesChanged: []string{},
		TransitionsAdded: []string{}, TransitionsRemoved: []string{}, MissingVariables: []string{}, MissingConnections: []string{}}
	var current *domain.WorkflowVersion
	if w, err := s.Store.GetWorkflow(ctx, doc.Workflow.Key); err == nil {
		p.WorkflowExists = true
		if vs, err := s.Store.ListVersions(ctx, w.ID); err == nil {
			for _, v := range vs {
				if v.Status == domain.VersionPublished {
					if full, err := s.Store.GetVersion(ctx, nil, v.ID); err == nil {
						current = full
						p.ComparedTo = full.Version
					}
				}
			}
		}
	}
	newStages := map[string]domain.Stage{}
	for _, st := range doc.Version.Stages {
		newStages[st.Key] = st
	}
	if current != nil {
		old := map[string]domain.Stage{}
		for _, st := range current.Stages {
			old[st.Key] = st
		}
		for k, st := range newStages {
			o, ok := old[k]
			switch {
			case !ok:
				p.StagesAdded = append(p.StagesAdded, k)
			case !sameStage(o, st):
				p.StagesChanged = append(p.StagesChanged, k)
			}
		}
		for k := range old {
			if _, ok := newStages[k]; !ok {
				p.StagesRemoved = append(p.StagesRemoved, k)
			}
		}
		tk := func(t domain.Transition) string { return t.FromStageKey + " -[" + t.Trigger + "]-> " + t.ToStageKey }
		oldT, newT := map[string]bool{}, map[string]bool{}
		for _, t := range current.Transitions {
			oldT[tk(t)] = true
		}
		for _, t := range doc.Version.Transitions {
			newT[tk(t)] = true
			if !oldT[tk(t)] {
				p.TransitionsAdded = append(p.TransitionsAdded, tk(t))
			}
		}
		for t := range oldT {
			if !newT[t] {
				p.TransitionsRemoved = append(p.TransitionsRemoved, t)
			}
		}
	} else {
		for k := range newStages {
			p.StagesAdded = append(p.StagesAdded, k)
		}
	}

	// what the definition needs from this environment
	raw, _ := json.Marshal(doc.Version)
	have := map[string]bool{}
	if vars, err := s.Store.ListVariables(ctx); err == nil {
		for _, v := range vars {
			have[v.Key] = true
		}
	}
	seen := map[string]bool{}
	for _, m := range varRefRe.FindAllSubmatch(raw, -1) {
		k := string(m[1])
		if !have[k] && !seen[k] {
			seen[k] = true
			p.MissingVariables = append(p.MissingVariables, k)
		}
	}
	for _, st := range doc.Version.Stages {
		if st.Type != domain.StageDatabase {
			continue
		}
		var c executor.DatabaseConfig
		if json.Unmarshal(st.Config, &c) == nil && c.Connection != "" {
			if _, err := s.Store.GetConnection(ctx, c.Connection); err != nil && !slices.Contains(p.MissingConnections, c.Connection) {
				p.MissingConnections = append(p.MissingConnections, c.Connection)
			}
		}
	}
	for _, is := range s.Engine.Validate(&doc.Version) {
		b, _ := json.Marshal(is)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		p.Issues = append(p.Issues, m)
	}
	for _, l := range [][]string{p.StagesAdded, p.StagesRemoved, p.StagesChanged, p.TransitionsAdded, p.TransitionsRemoved, p.MissingVariables, p.MissingConnections} {
		sort.Strings(l)
	}
	return p, nil
}

// sameStage compares what affects behaviour (not the canvas position).
func sameStage(a, b domain.Stage) bool {
	a.ID, b.ID = "", ""
	a.Position, b.Position = domain.Position{}, domain.Position{}
	a.SampleResponse, b.SampleResponse = nil, nil
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(canonical(x), canonical(y))
}

func canonical(b []byte) []byte {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return b
	}
	out, _ := json.Marshal(v) // maps marshal with sorted keys
	return out
}
