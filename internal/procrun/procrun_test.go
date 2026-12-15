package procrun

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunResolvesExecutableFromChildEnvironment(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "only-in-child-path")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nprintf child-path"), 0o755); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	result := (Runner{Timeout: time.Second}).Run(context.Background(),
		[]string{"only-in-child-path"}, "", []string{"PATH=" + dir}, &output)
	if result.Code != 0 || output.String() != "child-path" {
		t.Fatalf("result=%+v output=%q", result, output.String())
	}
}

func TestRunCapturesCombinedOutputAndExit(t *testing.T) {
	var output bytes.Buffer
	result := (Runner{Timeout: time.Second}).Run(context.Background(),
		[]string{"/bin/sh", "-c", "printf out; printf err >&2; exit 7"},
		"", nil, &output)
	if result.Code != 7 || result.TimedOut {
		t.Fatalf("result = %+v", result)
	}
	got := output.String()
	if !strings.Contains(got, "out") || !strings.Contains(got, "err") {
		t.Fatalf("output = %q", got)
	}
}

func TestRunTimeoutTerminatesProcessGroup(t *testing.T) {
	started := time.Now()
	result := (Runner{Timeout: 100 * time.Millisecond, Grace: 100 * time.Millisecond}).Run(
		context.Background(), []string{"/bin/sh", "-c", "trap '' TERM; sleep 30 & wait"},
		"", nil, nil)
	if result.Code != -1 || !result.TimedOut {
		t.Fatalf("result = %+v", result)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
}

func TestRunTimeoutKillsDescendantsAfterLeaderExitsOnTERM(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	command := "(trap '' TERM; sleep 30) & echo $! > " + pidFile + "; wait"
	result := (Runner{Timeout: 100 * time.Millisecond, Grace: 500 * time.Millisecond}).Run(
		context.Background(), []string{"/bin/sh", "-c", command}, "", nil, nil)
	if result.Code != -1 || !result.TimedOut {
		t.Fatalf("result = %+v", result)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	// On macOS the group can disappear before an orphaned child's PID is
	// reaped. A successful signal-0 probe in that interval does not mean the
	// child survived SIGKILL. Wait for reaping, bounded so a live child still
	// fails (the command above would otherwise sleep for 30 seconds).
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if err != nil {
			t.Fatalf("probe descendant %d: %v", pid, err)
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("descendant %d survived timeout", pid)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRunContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := (Runner{Timeout: time.Minute, Grace: 50 * time.Millisecond}).Run(
		ctx, []string{"/bin/sh", "-c", "sleep 30"}, "", nil, nil)
	if result.Code != -1 || result.TimedOut || result.Err != context.Canceled {
		t.Fatalf("result = %+v", result)
	}
}
