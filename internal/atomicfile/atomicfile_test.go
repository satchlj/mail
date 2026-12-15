package atomicfile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileCreatesAndReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "value.txt")
	if err := WriteFile(path, []byte("first"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second" {
		t.Fatalf("got %q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
}

func TestJSONRoundTripAndMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	var missing map[string]int
	found, err := ReadJSON(path, &missing)
	if err != nil || found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	want := map[string]int{"answer": 42}
	if err := WriteJSON(path, want, 0o644); err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	found, err = ReadJSON(path, &got)
	if err != nil || !found || got["answer"] != 42 {
		t.Fatalf("found=%v got=%v err=%v", found, got, err)
	}
	data, _ := os.ReadFile(path)
	if !json.Valid(data) || data[len(data)-1] != '\n' {
		t.Fatalf("invalid JSON file %q", data)
	}
}
