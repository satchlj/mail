package blocklist

import (
	"encoding/json"
	"os"

	"github.com/satchlj/mail/internal/atomicfile"
)

// MaxSkipped bounds the screener's memory of messages it must leave alone. The
// oldest entries fall off first; by then the mail they name is long settled.
const MaxSkipped = 10000

// ScreenerState is mail-sync's screener bookkeeping, kept in a state file
// rather than in notmuch because a new tag on a Gmail message would become a
// Gmail label. Both writers, the screener and the API, hold the mutation lock.
type ScreenerState struct {
	// UUID is the notmuch database the revisions belong to. A rebuilt database
	// restarts its revision count, so a mismatch discards them.
	UUID string `json:"uuid"`
	// Revisions is the notmuch revision each account was last screened at.
	Revisions map[string]int `json:"revisions"`
	// Skipped holds message ids the screener must never junk: the ones it
	// already junked once, the ones the user restored with "Not spam", and the
	// ones a block deliberately left where they were. Without it, any later
	// tag change on such a message would make it a candidate again.
	Skipped []string `json:"skipped"`
}

// LoadScreenerState reads path. A missing or unreadable file is a first run,
// which the screener treats as "record the revision and screen nothing".
func LoadScreenerState(path string) ScreenerState {
	var state ScreenerState
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &state) != nil {
			state = ScreenerState{}
		}
	}
	if state.Revisions == nil {
		state.Revisions = map[string]int{}
	}
	return state
}

// Save writes the state atomically.
func (s ScreenerState) Save(path string) error {
	if s.Skipped == nil {
		s.Skipped = []string{}
	}
	return atomicfile.WriteJSON(path, s, 0o600)
}

// Skip remembers ids, keeping the newest MaxSkipped. An id already present
// moves to the end, so a message touched again is the last to be forgotten.
func (s *ScreenerState) Skip(ids ...string) {
	if len(ids) == 0 {
		return
	}
	adding := make(map[string]bool, len(ids))
	for _, id := range ids {
		adding[id] = true
	}
	kept := make([]string, 0, len(s.Skipped)+len(ids))
	for _, id := range s.Skipped {
		if !adding[id] {
			kept = append(kept, id)
		}
	}
	for _, id := range ids {
		if adding[id] {
			kept = append(kept, id)
			delete(adding, id)
		}
	}
	if len(kept) > MaxSkipped {
		kept = kept[len(kept)-MaxSkipped:]
	}
	s.Skipped = kept
}

// SkippedSet returns Skipped as a set.
func (s ScreenerState) SkippedSet() map[string]bool {
	set := make(map[string]bool, len(s.Skipped))
	for _, id := range s.Skipped {
		set[id] = true
	}
	return set
}

// SkipMessages adds ids to the state file at path. Callers hold the mutation
// lock, which is what serializes this read-modify-write with the screener.
func SkipMessages(path string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	state := LoadScreenerState(path)
	state.Skip(ids...)
	return state.Save(path)
}
