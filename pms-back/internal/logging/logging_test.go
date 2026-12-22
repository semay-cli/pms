package logging

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestFileOutputWritesJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "pms.log")
	log, flush, err := New(Config{Level: "debug", Outputs: []string{"file"}, File: path, Service: "test"})
	if err != nil {
		t.Fatal(err)
	}
	log.Info("hello", zap.String("order_id", "o1"))
	log.Debug("details")
	flush()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d: %s", len(lines), b)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("file output is not JSON: %v", err)
	}
	if m["msg"] != "hello" || m["order_id"] != "o1" || m["service"] != "test" || m["level"] != "info" {
		t.Fatalf("unexpected line: %v", m)
	}
}

func TestLevelAndOutputValidation(t *testing.T) {
	if _, _, err := New(Config{Level: "loud"}); err == nil {
		t.Fatal("bad level accepted")
	}
	if _, _, err := New(Config{Outputs: []string{"kafka"}}); err == nil {
		t.Fatal("bad output accepted")
	}
	path := filepath.Join(t.TempDir(), "w.log")
	log, flush, err := New(Config{Level: "warn", Outputs: []string{"file"}, File: path})
	if err != nil {
		t.Fatal(err)
	}
	log.Info("dropped")
	log.Warn("kept")
	flush()
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "dropped") || !strings.Contains(string(b), "kept") {
		t.Fatalf("level filter not applied: %s", b)
	}
}

func TestContextLogger(t *testing.T) {
	base := zap.NewNop()
	scoped := zap.NewExample()
	if From(context.Background(), base) != base {
		t.Fatal("fallback not returned")
	}
	if From(WithLogger(context.Background(), scoped), base) != scoped {
		t.Fatal("scoped logger not returned")
	}
}
