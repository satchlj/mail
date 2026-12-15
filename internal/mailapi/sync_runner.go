package mailapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/flock"
)

// syncBusyExit is mail-sync's exit code for "another run holds the run lock".
const syncBusyExit = 75

func (s *Server) syncArgv(account string) []string {
	argv := []string{s.SyncBinary}
	if s.SyncConfigPath != "" {
		argv = append(argv, "--config", s.SyncConfigPath)
	}
	return append(argv, account)
}

// triggerSync marks an account as needing a push and arms the debounce timer.
// Mutations arrive in bursts — a swipe through a thread list is one request per
// thread — and every run costs seconds of network, so the run is deferred until
// the burst stops instead of being started per request.
func (s *Server) triggerSync(account string) {
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	if s.closing() {
		return
	}
	s.dirty[account] = true
	if s.dirtyTimer == nil {
		s.dirtyTimer = time.AfterFunc(s.syncDebounce, s.flushDirtyAccounts)
		return
	}
	s.dirtyTimer.Reset(s.syncDebounce)
}

// takeDirtyTargetLocked computes the next sync target and clears s.dirty.
// Caller must hold s.dirtyMu.
func (s *Server) takeDirtyTargetLocked() string {
	target := ""
	for _, account := range s.Config.Accounts {
		if !s.dirty[account.Name] {
			continue
		}
		if target != "" {
			target = "all"
			break
		}
		target = account.Name
	}
	s.dirty = map[string]bool{}
	return target
}

// flushDirtyAccounts ensures a single coordinator goroutine drains the dirty
// accounts set without spawning overlapping retry loops.
func (s *Server) flushDirtyAccounts() {
	s.dirtyMu.Lock()
	if s.closing() || s.syncRunning {
		// If a coordinator is already running, it will pick up s.dirty when the
		// current sync pass completes.
		s.dirtyMu.Unlock()
		return
	}
	target := s.takeDirtyTargetLocked()
	if target == "" {
		s.dirtyMu.Unlock()
		return
	}
	s.syncRunning = true
	s.syncing.Add(1)
	s.dirtyMu.Unlock()

	go func(initial string) {
		defer s.syncing.Done()
		target := initial
		for target != "" {
			s.runDebouncedSync(target)
			s.dirtyMu.Lock()
			if s.closing() {
				s.syncRunning = false
				s.dirtyMu.Unlock()
				return
			}
			target = s.takeDirtyTargetLocked()
			if target == "" {
				s.syncRunning = false
			}
			s.dirtyMu.Unlock()
		}
	}(target)
}

// runDebouncedSync runs one sync, waiting out a run already in progress. Exit
// 75 means mail-sync found its run lock held, not that anything failed: this
// mutation is still unpushed, so it queues behind the running sync rather than
// dropping the work until the next mutation.
func (s *Server) runDebouncedSync(target string) {
	argv := s.syncArgv(target)
	deadline := time.Now().Add(s.syncRetryTimeout)
	for {
		code, stderrTail, err := s.startSync(argv)
		if err != nil {
			log.Printf("post-mutation sync for %q failed to start: %v", target, err)
			return
		}
		if code != syncBusyExit {
			if code != 0 {
				if stderrTail != "" {
					log.Printf("post-mutation sync for %q exited %d: %s", target, code, stderrTail)
				} else {
					log.Printf("post-mutation sync for %q exited %d", target, code)
				}
			}
			return
		}
		if !time.Now().Before(deadline) {
			log.Printf("post-mutation sync for %q gave up: another sync held the run lock for %s", target, s.syncRetryTimeout)
			return
		}
		timer := time.NewTimer(s.syncRetryDelay)
		select {
		case <-timer.C:
		case <-s.stopped:
			timer.Stop()
			return
		}
	}
}

// startSync runs one mail-sync to completion and reports its exit code and
// bounded tail stderr. The child gets its own session so restarting the API
// cannot kill a sync in progress.
func (s *Server) startSync(argv []string) (int, string, error) {
	if s.startDetached != nil {
		code, err := s.startDetached(argv)
		return code, "", err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	var stderr tailBuffer
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return -1, "", fmt.Errorf("start detached mail sync: %w", err)
	}
	err := cmd.Wait()
	tail := stderr.String()
	if code := exitCode(err); code != -1 {
		return code, tail, nil
	}
	return -1, tail, err
}

// closing reports whether Close has run. Callers hold dirtyMu or are the
// shutdown path itself.
func (s *Server) closing() bool {
	select {
	case <-s.stopped:
		return true
	default:
		return false
	}
}

// StopEvents terminates all active SSE (/api/events) streams so http.Server.Shutdown
// can close the listener and drain in-flight HTTP requests immediately without
// blocking behind a running detached mail-sync subprocess.
func (s *Server) StopEvents() {
	s.sseStopOnce.Do(func() { close(s.sseStopped) })
}

// Close stops SSE streams and the debounced sync scheduler, and waits for a
// sync already in flight.
func (s *Server) Close() {
	s.StopEvents()
	s.stopOnce.Do(func() { close(s.stopped) })
	s.dirtyMu.Lock()
	if s.dirtyTimer != nil {
		s.dirtyTimer.Stop()
	}
	s.dirtyMu.Unlock()
	s.syncing.Wait()
}

func (s *Server) readStatus() map[string]map[string]any {
	data, err := os.ReadFile(s.Config.StatusFile())
	if err != nil {
		return map[string]map[string]any{}
	}
	var status map[string]map[string]any
	if json.Unmarshal(data, &status) != nil || status == nil {
		return map[string]map[string]any{}
	}
	return status
}

func numericInt(value any) int64 {
	switch value := value.(type) {
	case float64:
		return int64(value)
	case json.Number:
		n, _ := value.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(value, 10, 64)
		return n
	default:
		return 0
	}
}

func (s *Server) syncResults(started int64) map[string]any {
	status := s.readStatus()
	results := make(map[string]any, len(s.Config.Accounts))
	for _, account := range s.Config.Accounts {
		entry := status[account.Name]
		results[account.Name] = map[string]any{
			"exit": entry["last_exit"], "duration": entry["last_duration"],
			"attempted": numericInt(entry["last_attempt"]) >= started-1,
		}
	}
	return results
}

// waitForSyncLock waits for the run lock, respecting ctx cancellation.
func (s *Server) waitForSyncLock(ctx context.Context, timeout time.Duration) bool {
	lock, acquired, err := flock.WaitExclusiveContext(ctx, filepath.Join(s.Config.StateDir, "sync.lock"), timeout, s.lockPollInterval)
	if err != nil || !acquired {
		return false
	}
	_ = lock.Close()
	return true
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

func (s *Server) syncResponse(w http.ResponseWriter, r *http.Request, started int64, ran, busy, ok, timedOut bool) {
	revision, err := s.Notmuch.Revision(r.Context())
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	jsonResponse(w, 200, map[string]any{
		"ran": ran, "busy": busy, "ok": ok, "timeout": timedOut,
		"results": s.syncResults(started), "revision": revision.Revision,
	})
}

func (s *Server) runForegroundSync(w http.ResponseWriter, r *http.Request, started int64) (code int, ok bool) {
	argv := s.syncArgv("all")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		jsonError(w, 500, err.Error())
		return 0, false
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(s.syncTimeout)
	defer timer.Stop()

	var err error
	select {
	case err = <-done:
	case <-timer.C:
		s.syncResponse(w, r, started, true, false, false, true)
		return 0, false
	case <-r.Context().Done():
		return 0, false
	}
	if code = exitCode(err); code == -1 {
		jsonError(w, 500, err.Error())
		return 0, false
	}
	return code, true
}

func (s *Server) forceSync(w http.ResponseWriter, r *http.Request) {
	started := s.now().Unix()
	code, ok := s.runForegroundSync(w, r, started)
	if !ok {
		return
	}
	if code == syncBusyExit {
		if !s.waitForSyncLock(r.Context(), s.syncBusyTimeout) {
			if r.Context().Err() != nil {
				return
			}
			s.syncResponse(w, r, started, false, true, false, true)
			return
		}
		if code, ok = s.runForegroundSync(w, r, started); !ok {
			return
		}
		if code == syncBusyExit {
			s.syncResponse(w, r, started, false, true, false, false)
			return
		}
	}
	s.syncResponse(w, r, started, true, false, code == 0, false)
}
