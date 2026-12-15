package mailapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/satchlj/mail/internal/snooze"
)

// maxSnoozeYears bounds how far ahead a snooze may wake. Anything further is
// far more likely a unit mistake (milliseconds for seconds) than a wish.
const maxSnoozeYears = 5

// snoozeMail is POST /api/snooze: exactly /api/archive, plus a record in the
// snooze state file from which mail-sync unarchives the same messages once
// until has passed. The body is the archive selection with "until", a Unix
// time in seconds.
func (s *Server) snoozeMail(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	req, ok := decodeMutationFields(w, raw, false)
	if !ok {
		return
	}
	until, ok := s.decodeSnoozeUntil(w, raw)
	if !ok {
		return
	}
	changed, err := s.mailboxMutationContext(r.Context(), func(changed map[string]bool) error {
		ids, err := s.resolveIDs(r.Context(), req.IDs, req.Threads)
		if err != nil {
			return err
		}
		recorded, err := s.snoozeEntries(r.Context(), ids, until)
		if err != nil {
			return err
		}
		// A snooze replaces any earlier one on the same messages, which the
		// archive below would otherwise have cancelled as an explicit action.
		path := s.Config.SnoozeFile()
		entries, _ := snooze.Cancel(snooze.Load(path), ids)
		if err := s.applyMailboxAction(r.Context(), ids, actionArchive, changed); err != nil {
			return err
		}
		if err := snooze.Save(path, snooze.Add(entries, recorded...)); err != nil {
			return err
		}
		s.invalidateSnoozeCache()
		return nil
	})
	if err != nil {
		writeMutationError(w, err)
		return
	}
	response := s.mailboxResponse(changed)
	response["until"] = until
	jsonResponse(w, 200, response)
}

// decodeSnoozeUntil validates the body's "until": a whole number of Unix
// seconds in the future and at most maxSnoozeYears ahead.
func (s *Server) decodeSnoozeUntil(w http.ResponseWriter, raw map[string]json.RawMessage) (int64, bool) {
	value, present := raw["until"]
	if !present {
		validationError(w, "body", "until", "missing", "Field required", nil)
		return 0, false
	}
	var until int64
	if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &until) != nil {
		var input any
		_ = json.Unmarshal(value, &input)
		validationError(w, "body", "until", "int_type", "Input should be a valid integer", input)
		return 0, false
	}
	now := s.now()
	if earliest := now.Unix(); until <= earliest {
		validationError(w, "body", "until", "greater_than", fmt.Sprintf("Input should be greater than %d", earliest), until, map[string]any{"gt": earliest})
		return 0, false
	}
	if latest := now.AddDate(maxSnoozeYears, 0, 0).Unix(); until > latest {
		validationError(w, "body", "until", "less_than_equal", fmt.Sprintf("Input should be less than or equal to %d", latest), until, map[string]any{"le": latest})
		return 0, false
	}
	return until, true
}

// snoozeEntries groups ids by notmuch thread, one entry per thread. A thread
// selection resolves to whole threads, so each entry is that thread's
// messages; bare ids are grouped under whichever threads hold them.
func (s *Server) snoozeEntries(ctx context.Context, ids []string, until int64) ([]snooze.Entry, error) {
	var entries []snooze.Entry
	for start := 0; start < len(ids); start += idChunk {
		idor, err := idOR(ids[start:min(start+idChunk, len(ids))])
		if err != nil {
			return nil, err
		}
		threads, err := s.searchStrings(ctx, idor, "threads")
		if err != nil {
			return nil, err
		}
		for _, thread := range threads {
			if !threadIDRE.MatchString(thread) {
				return nil, fmt.Errorf("bad thread id %s", pythonRepr(thread))
			}
			found, err := s.searchStrings(ctx, "thread:"+thread+" and "+idor, "messages")
			if err != nil {
				return nil, err
			}
			// Chunks can name the same thread twice; snooze.Add merges them.
			entries = append(entries, snooze.Entry{Thread: thread, IDs: found, Until: until})
		}
	}
	return entries, nil
}

// searchStrings runs a targeted, unexcluded search whose output is a list of
// ids, messages or threads.
func (s *Server) searchStrings(ctx context.Context, query, output string) ([]string, error) {
	raw, err := s.Notmuch.Search(ctx, query, 10000, 0, output, false)
	if err != nil {
		return nil, err
	}
	var found []string
	if err := json.Unmarshal(raw, &found); err != nil {
		return nil, fmt.Errorf("decode notmuch search JSON: %w", err)
	}
	return found, nil
}

// markSnoozed adds snoozed_until to every row whose thread is snoozed. The
// state file is small and written atomically, so it is read without the lock.
func (s *Server) markSnoozed(rows []map[string]any) {
	if len(rows) == 0 {
		return
	}
	until := s.snoozeByThread()
	if len(until) == 0 {
		return
	}
	for _, row := range rows {
		id, _ := row["thread"].(string)
		if value, ok := until[id]; ok {
			row["snoozed_until"] = value
		}
	}
}
