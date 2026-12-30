package store

import (
	"strings"
	"testing"
)

func TestSecretSealOpen(t *testing.T) {
	s := &Store{}
	if v, _ := s.seal("plain"); v != "plain" {
		t.Fatal("without a key values stay plain")
	}
	if err := s.SetSecretsKey("c2hvcnQ="); err == nil {
		t.Fatal("short key must be rejected")
	}
	if err := s.SetSecretsKey("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="); err != nil {
		t.Fatal(err)
	}
	enc, err := s.seal("hunter2-password")
	if err != nil || !strings.HasPrefix(enc, encPrefix) || strings.Contains(enc, "hunter2") {
		t.Fatalf("seal: %q %v", enc, err)
	}
	enc2, _ := s.seal("hunter2-password")
	if enc == enc2 {
		t.Fatal("nonces must differ")
	}
	if again, _ := s.seal(enc); again != enc {
		t.Fatal("sealing twice must be a no-op")
	}
	if pt, err := s.open(enc); err != nil || pt != "hunter2-password" {
		t.Fatalf("open: %q %v", pt, err)
	}
	if pt, _ := s.open("legacy plain"); pt != "legacy plain" {
		t.Fatal("plain values pass through")
	}
	other := &Store{}
	if _, err := other.open(enc); err == nil {
		t.Fatal("reading encrypted data without a key must fail")
	}
	_ = other.SetSecretsKey("ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=")
	if _, err := other.open(enc); err == nil {
		t.Fatal("wrong key must fail")
	}
}
