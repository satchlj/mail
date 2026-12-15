package execenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLookPathUsesProvidedEnvironment(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := LookPath("tool", []string{"PATH=" + dir})
	if err != nil || got != tool {
		t.Fatalf("got=%q err=%v", got, err)
	}
	if _, err := LookPath("missing", []string{"PATH=" + dir}); err == nil {
		t.Fatal("expected missing executable error")
	}
}
