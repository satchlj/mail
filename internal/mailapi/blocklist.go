package mailapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sort"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/blocklist"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/maildirmove"
)

// blockedView lists the blocklist newest first. Entries added together share a
// timestamp, so ties fall back to the later insertion.
func blockedView(entries []config.BlockedSender) []map[string]any {
	order := make([]int, len(entries))
	for i := range order {
		order[i] = len(entries) - 1 - i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return entries[order[i]].CreatedAt > entries[order[j]].CreatedAt
	})
	view := make([]map[string]any, 0, len(entries))
	for _, i := range order {
		view = append(view, map[string]any{"pattern": entries[i].Pattern, "created_at": entries[i].CreatedAt})
	}
	return view
}

func (s *Server) getBlocklist(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	jsonResponse(w, 200, map[string]any{"blocked": blockedView(s.Config.LoadOverlay().BlockedSenders)})
}

// decodePatterns reads the required "patterns" list and normalizes it, so the
// stored list and every match use one spelling of each pattern.
func decodePatterns(w http.ResponseWriter, raw map[string]json.RawMessage, strict bool) ([]string, bool) {
	if _, present := raw["patterns"]; !present {
		validationError(w, "body", "patterns", "missing", "Field required", nil)
		return nil, false
	}
	values, ok := decodeStringListField(w, raw, "patterns")
	if !ok {
		return nil, false
	}
	patterns := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		pattern, err := blocklist.Normalize(value)
		if err != nil {
			if strict {
				jsonError(w, 400, err.Error()+": "+pythonRepr(value))
				return nil, false
			}
			// Removal accepts whatever the list holds, normalizable or not, so
			// an entry written by hand can still be deleted.
			pattern = value
		}
		if !seen[pattern] {
			seen[pattern] = true
			patterns = append(patterns, pattern)
		}
	}
	return patterns, true
}

// updateBlocklist rewrites the overlay's blocklist under the settings lock and
// returns the result. Every other overlay field passes through untouched.
func (s *Server) updateBlocklist(edit func([]config.BlockedSender) []config.BlockedSender) ([]config.BlockedSender, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	overlay := s.Config.LoadOverlay()
	overlay.BlockedSenders = edit(overlay.BlockedSenders)
	if err := atomicfile.WriteJSON(s.Config.SettingsFile(), overlay, 0o644); err != nil {
		return nil, err
	}
	return overlay.BlockedSenders, nil
}

func (s *Server) addBlocklist(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	patterns, ok := decodePatterns(w, raw, true)
	if !ok {
		return
	}
	applyExisting := false
	if value, present := raw["apply_existing"]; present && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		if json.Unmarshal(value, &applyExisting) != nil {
			validationError(w, "body", "apply_existing", "bool_type", "Input should be a valid boolean", nil)
			return
		}
	}
	created := s.now().Unix()
	blocked, err := s.updateBlocklist(func(entries []config.BlockedSender) []config.BlockedSender {
		present := make(map[string]bool, len(entries))
		for _, entry := range entries {
			present[entry.Pattern] = true
		}
		for _, pattern := range patterns {
			if !present[pattern] {
				present[pattern] = true
				entries = append(entries, config.BlockedSender{Pattern: pattern, CreatedAt: created})
			}
		}
		return entries
	})
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}

	changed := make(map[string]bool, len(s.Config.Accounts))
	moved := 0
	if len(patterns) == 0 {
		jsonResponse(w, 200, map[string]any{"blocked": blockedView(blocked), "moved": moved})
		return
	}
	err = s.withMutationLockContext(r.Context(), func() error {
		var err error
		moved, err = s.applyBlockToExisting(r.Context(), patterns, applyExisting, changed)
		return err
	})
	for _, account := range s.Config.Accounts {
		if changed[account.Name] {
			s.triggerSync(account.Name)
		}
	}
	if err != nil {
		// The patterns are saved either way, and adding them again is a no-op,
		// so a retry after a busy lock only redoes this half.
		writeMutationError(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"blocked": blockedView(blocked), "moved": moved})
}

// applyBlockToExisting settles the mail already in the index from newly
// blocked senders: with apply, their live mail is reported as spam exactly as
// /api/spam would; without, it is put on the screener's skip list, so mail-sync
// does not junk it later merely because its tags changed. Either way only new
// mail is the screener's to decide. Callers hold the mutation lock.
func (s *Server) applyBlockToExisting(ctx context.Context, patterns []string, apply bool, changed map[string]bool) (int, error) {
	moved := 0
	var keep []string
	for _, account := range s.Config.Accounts {
		live := s.presets[account.Name]["all"]
		if live == "" {
			continue
		}
		if account.Kind == config.KindMBSync && maildirmove.ValidateAction(account, actionSpam) != nil {
			// An account with no junk folder cannot report spam; its mail stays
			// put rather than failing the block for every other account.
			continue
		}
		ids, err := blocklist.MatchingMessages(ctx, s.Notmuch, "("+live+") and "+maildirmove.SpamSourceTerm(account), patterns)
		if err != nil {
			return moved, err
		}
		if !apply {
			keep = append(keep, ids...)
			continue
		}
		accountChanged, err := maildirmove.Mark(ctx, s.Notmuch, account, ids, actionSpam)
		changed[account.Name] = changed[account.Name] || accountChanged
		if err != nil {
			return moved, err
		}
		moved += len(ids)
	}
	return moved, blocklist.SkipMessages(s.Config.ScreenerFile(), keep)
}

func (s *Server) removeBlocklist(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	patterns, ok := decodePatterns(w, raw, false)
	if !ok {
		return
	}
	remove := make(map[string]bool, len(patterns))
	for _, pattern := range patterns {
		remove[pattern] = true
	}
	// Unblocking stops future screening only: mail already reported stays in
	// Spam until the user says otherwise.
	blocked, err := s.updateBlocklist(func(entries []config.BlockedSender) []config.BlockedSender {
		kept := entries[:0]
		for _, entry := range entries {
			if !remove[entry.Pattern] {
				kept = append(kept, entry)
			}
		}
		return kept
	})
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	jsonResponse(w, 200, map[string]any{"blocked": blockedView(blocked)})
}
