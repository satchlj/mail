package syncstate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpdateMergesAndPreservesSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	success := int64(10)
	if err := Update(path, "a", Result{LastAttempt: 10, LastExit: 0, LastDuration: 1.2, LastSuccess: &success}); err != nil {
		t.Fatal(err)
	}
	if err := Update(path, "b", Result{LastAttempt: 11, LastExit: 0}); err != nil {
		t.Fatal(err)
	}
	if err := Update(path, "a", Result{LastAttempt: 12, LastExit: 9, LastDuration: 2.3}); err != nil {
		t.Fatal(err)
	}
	var status map[string]map[string]any
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status["a"]["last_success"] != float64(10) || status["a"]["last_exit"] != float64(9) || status["b"] == nil {
		t.Fatalf("status = %#v", status)
	}
}

func TestCorruptStatusIsReplacedAndLogsAreManaged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	if err := os.WriteFile(path, []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Update(path, "a", Result{LastExit: 1}); err != nil {
		t.Fatal(err)
	}
	accountLog, err := OpenAccountLog(dir, "a")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = accountLog.WriteString("old")
	_ = accountLog.Close()
	accountLog, _ = OpenAccountLog(dir, "a")
	_ = accountLog.Close()
	data, _ := os.ReadFile(filepath.Join(dir, "last-a.log"))
	if len(data) != 0 {
		t.Fatalf("account log not truncated: %q", data)
	}
	now := time.Date(2026, 7, 25, 12, 34, 56, 0, time.FixedZone("x", -7*3600))
	if err := AppendLog(dir, "a ok 1.0s", now); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "sync.log"))
	if !strings.Contains(string(data), "2026-07-25T12:34:56-0700 a ok 1.0s") {
		t.Fatalf("sync log = %q", data)
	}
}

func TestAppendLogRotatesAndRestrictsPermissions(t *testing.T) {
	oldMax := maxSyncLogBytes
	maxSyncLogBytes = 64
	t.Cleanup(func() { maxSyncLogBytes = oldMax })

	dir := filepath.Join(t.TempDir(), "state")
	statusPath := filepath.Join(dir, "status.json")
	if err := Update(statusPath, "a", Result{LastExit: 0}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(statusPath); err != nil {
		t.Fatal(err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("status.json perm = %o, want 600", perm)
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if err := AppendLog(dir, strings.Repeat("a", 50), now); err != nil {
		t.Fatal(err)
	}
	if err := AppendLog(dir, "rotated-entry", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	cur, err := os.ReadFile(filepath.Join(dir, "sync.log"))
	if err != nil {
		t.Fatal(err)
	}
	prev, err := os.ReadFile(filepath.Join(dir, "sync.log.1"))
	if err != nil {
		t.Fatalf("expected rotated sync.log.1: %v", err)
	}
	if !strings.Contains(string(cur), "rotated-entry") || strings.Contains(string(cur), strings.Repeat("a", 50)) {
		t.Fatalf("unexpected current sync.log: %q", cur)
	}
	if !strings.Contains(string(prev), strings.Repeat("a", 50)) {
		t.Fatalf("unexpected rotated sync.log.1: %q", prev)
	}
	if info, err := os.Stat(filepath.Join(dir, "sync.log")); err != nil {
		t.Fatal(err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("sync.log perm = %o, want 600", perm)
	}
}
