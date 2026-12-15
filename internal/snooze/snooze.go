// Package snooze records snoozed threads. A snooze is an archive that undoes
// itself: the API archives the thread and records an entry here, and mail-sync
// unarchives the entry's messages once its time has come.
//
// The record is a state file rather than a notmuch tag because a new tag on a
// Gmail message would become a Gmail label. Both writers, the API and
// mail-sync, hold the mutation lock (<state_dir>/lock) around each
// read-modify-write; readers need no lock, because every write is atomic.
package snooze

import (
	"encoding/json"
	"os"

	"github.com/satchlj/mail/internal/atomicfile"
)

// Entry is one snoozed thread. IDs are what wakes: a notmuch thread id can
// change when threads merge or the database is rebuilt, a message id cannot.
// Thread is what the API annotates search rows and thread views with.
type Entry struct {
	Thread string   `json:"thread"`
	IDs    []string `json:"ids"`
	// Until is the wake time, in Unix seconds.
	Until int64 `json:"until"`
}

// Load reads path. A missing, unreadable, or corrupt file is no snoozes, and an
// entry without messages is dropped, since it has nothing left to wake.
func Load(path string) []Entry {
	data, err := os.ReadFile(path)
	if err != nil {
		return []Entry{}
	}
	var entries []Entry
	if json.Unmarshal(data, &entries) != nil {
		return []Entry{}
	}
	kept := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		if len(entry.IDs) > 0 {
			kept = append(kept, entry)
		}
	}
	return kept
}

// Save writes entries atomically.
func Save(path string, entries []Entry) error {
	if entries == nil {
		entries = []Entry{}
	}
	return atomicfile.WriteJSON(path, entries, 0o600)
}

// Cancel removes ids from every entry, drops the entries left empty, and
// reports whether anything changed.
func Cancel(entries []Entry, ids []string) ([]Entry, bool) {
	if len(ids) == 0 || len(entries) == 0 {
		return entries, false
	}
	cancelled := make(map[string]bool, len(ids))
	for _, id := range ids {
		cancelled[id] = true
	}
	changed := false
	kept := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		remaining := make([]string, 0, len(entry.IDs))
		for _, id := range entry.IDs {
			if cancelled[id] {
				changed = true
				continue
			}
			remaining = append(remaining, id)
		}
		if len(remaining) > 0 {
			entry.IDs = remaining
			kept = append(kept, entry)
		}
	}
	return kept, changed
}

// Add records added, keeping one entry per thread. A message belongs to at
// most one snooze, so the new entries' ids are first withdrawn from any other;
// an entry for a thread already snoozed absorbs the new ids and takes the new
// wake time, since the latest snooze of a conversation is the one that counts.
func Add(entries []Entry, added ...Entry) []Entry {
	var ids []string
	for _, entry := range added {
		ids = append(ids, entry.IDs...)
	}
	entries, _ = Cancel(entries, ids)
	result := append([]Entry(nil), entries...)
	index := make(map[string]int, len(result))
	for i, entry := range result {
		index[entry.Thread] = i
	}
	for _, entry := range added {
		if len(entry.IDs) == 0 {
			continue
		}
		if i, ok := index[entry.Thread]; ok {
			merged := result[i]
			merged.IDs = dedupe(append(append([]string(nil), merged.IDs...), entry.IDs...))
			merged.Until = entry.Until
			result[i] = merged
			continue
		}
		entry.IDs = dedupe(entry.IDs)
		index[entry.Thread] = len(result)
		result = append(result, entry)
	}
	return result
}

// Due splits entries into those whose wake time is at or before now and the
// rest, preserving order in both.
func Due(entries []Entry, now int64) (due, pending []Entry) {
	for _, entry := range entries {
		if entry.Until <= now {
			due = append(due, entry)
		} else {
			pending = append(pending, entry)
		}
	}
	return due, pending
}

// ByThread maps each snoozed thread id to its wake time.
func ByThread(entries []Entry) map[string]int64 {
	result := make(map[string]int64, len(entries))
	for _, entry := range entries {
		if entry.Thread != "" {
			result[entry.Thread] = entry.Until
		}
	}
	return result
}

// CancelMessages removes ids from the state file at path, writing it only when
// something changed. Callers hold the mutation lock, which is what serializes
// this read-modify-write with mail-sync's wake.
func CancelMessages(path string, ids []string) error {
	entries, changed := Cancel(Load(path), ids)
	if !changed {
		return nil
	}
	return Save(path, entries)
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}
	return result
}
