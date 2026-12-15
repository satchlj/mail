// Package syncstate manages mail-sync status and human-readable logs.
package syncstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/satchlj/mail/internal/atomicfile"
)

// Result is merged into one account's status object.
type Result struct {
	LastAttempt  int64
	LastExit     int
	LastDuration float64
	LastSuccess  *int64
}

// Update atomically merges a result into status.json, preserving other accounts
// and a previous last_success on failed attempts.
func Update(path, account string, result Result) error {
	status := make(map[string]map[string]any)
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &status); err != nil {
			status = make(map[string]map[string]any)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		// The Python implementation treats unreadable status as empty.
		status = make(map[string]map[string]any)
	}
	entry := status[account]
	if entry == nil {
		entry = make(map[string]any)
	}
	entry["last_attempt"] = result.LastAttempt
	entry["last_exit"] = result.LastExit
	entry["last_duration"] = result.LastDuration
	if result.LastSuccess != nil {
		entry["last_success"] = *result.LastSuccess
	}
	status[account] = entry
	if err := atomicfile.WriteJSON(path, status, 0o600); err != nil {
		return fmt.Errorf("update sync status: %w", err)
	}
	return nil
}

// maxSyncLogBytes caps sync.log before rotating to sync.log.1 so long-running
// self-hosted installations do not accumulate an unbounded log file.
var maxSyncLogBytes int64 = 2 << 20

// AppendLog writes one timestamped line to sync.log, rotating to sync.log.1
// once the active file exceeds maxSyncLogBytes.
func AppendLog(stateDir, line string, now time.Time) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	path := filepath.Join(stateDir, "sync.log")
	if maxSyncLogBytes > 0 {
		if st, err := os.Stat(path); err == nil && st.Size() >= maxSyncLogBytes {
			_ = os.Rename(path, path+".1")
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open sync log: %w", err)
	}
	defer file.Close()
	if _, err := fmt.Fprintf(file, "%s %s\n", now.Format("2006-01-02T15:04:05-0700"), line); err != nil {
		return fmt.Errorf("write sync log: %w", err)
	}
	return nil
}

// OpenAccountLog truncates and opens last-<account>.log.
func OpenAccountLog(stateDir, account string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	path := filepath.Join(stateDir, "last-"+account+".log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open account log: %w", err)
	}
	return file, nil
}
