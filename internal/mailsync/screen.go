package mailsync

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/satchlj/mail/internal/blocklist"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/maildirmove"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/queries"
)

// Screen reports newly indexed mail from blocked senders as spam, exactly as
// the API's /api/spam would, and reports whether it changed the account. The
// caller holds the mutation lock and runs it after notmuch new and before the
// push notifier, so blocked mail is never announced: a lieer message loses
// tag:inbox and an mbsync one gains pending junk, and both leave the inbox
// predicate the notifier selects with.
//
// The candidates are the account's live, not-yet-spam messages whose notmuch
// revision moved since the last screen. That covers new mail, and also old mail
// whose tags changed, so the state file's skip list is what keeps a message the
// user restored, or chose not to move when blocking, from being junked again.
func Screen(ctx context.Context, nm *notmuch.Client, cfg *config.Config, account *config.Account) (bool, error) {
	revision, err := nm.Revision(ctx)
	if err != nil {
		return false, err
	}
	path := cfg.ScreenerFile()
	state := blocklist.LoadScreenerState(path)
	if state.UUID != revision.UUID {
		// A rebuilt database renumbers revisions, so the old cursors mean
		// nothing; message ids survive a rebuild, so the skip list stays.
		state.UUID = revision.UUID
		state.Revisions = map[string]int{}
	}
	since, screened := state.Revisions[account.Name]
	patterns := blockedPatterns(cfg)
	// An mbsync account without a junk folder has nowhere to report spam to.
	reportable := account.Kind == config.KindLieer || maildirmove.ValidateAction(account, maildirmove.ActionSpam) == nil
	// A first run cannot tell new mail from old, and must not junk a sender's
	// whole history behind the user's back: it only records where it starts.
	if !screened || len(patterns) == 0 || !reportable {
		state.Revisions[account.Name] = revision.Revision
		return false, state.Save(path)
	}

	scope := fmt.Sprintf("(%s) and %s", queries.Build(cfg)[account.Name]["all"], maildirmove.SpamSourceTerm(account))
	matched, err := blocklist.MatchingMessages(ctx, nm, fmt.Sprintf("lastmod:%d.. and %s", since+1, scope), patterns)
	if err != nil {
		return false, err
	}
	if matched, err = confirmInScope(ctx, nm, matched, scope); err != nil {
		return false, err
	}
	skipped := state.SkippedSet()
	var ids []string
	for _, id := range matched {
		if !skipped[id] {
			ids = append(ids, id)
		}
	}
	changed := false
	if len(ids) > 0 {
		if changed, err = maildirmove.Mark(ctx, nm, account, ids, maildirmove.ActionSpam); err != nil {
			return changed, err
		}
		state.Skip(ids...)
	}
	// Read the revision after tagging, so the screener's own changes are not
	// the next screen's candidates.
	if revision, err = nm.Revision(ctx); err != nil {
		return changed, err
	}
	state.Revisions[account.Name] = revision.Revision
	return changed, state.Save(path)
}

// confirmInScope keeps the ids that scope matches without a revision range.
// Xapian 2.0.0 through 2.1.0 can match a message that an AND_NOT in scope
// excludes when a value range is ANDed alongside it (an AND_NOT whose first
// skip_to lands on or before its left side's first document never checks its
// right side), which here could junk a message the user already trashed. The
// bug only adds matches, so confirming the few hits is enough, and an empty
// screen costs nothing extra.
func confirmInScope(ctx context.Context, nm *notmuch.Client, ids []string, scope string) ([]string, error) {
	var confirmed []string
	for start := 0; start < len(ids); start += maildirmove.IDChunk {
		chunk := ids[start:min(start+maildirmove.IDChunk, len(ids))]
		idor, err := maildirmove.IDQuery(chunk)
		if err != nil {
			return nil, err
		}
		raw, err := nm.SearchSorted(ctx, idor+" and "+scope, len(chunk), 0, "messages", "oldest-first", false)
		if err != nil {
			return nil, err
		}
		var inScope []string
		if err := json.Unmarshal(raw, &inScope); err != nil {
			return nil, fmt.Errorf("decode notmuch search JSON: %w", err)
		}
		keep := make(map[string]bool, len(inScope))
		for _, id := range inScope {
			keep[id] = true
		}
		for _, id := range chunk {
			if keep[id] {
				confirmed = append(confirmed, id)
			}
		}
	}
	return confirmed, nil
}

// blockedPatterns reads the blocklist fresh from the settings overlay, which
// the API rewrites while the daemon runs.
func blockedPatterns(cfg *config.Config) []string {
	blocked := cfg.LoadOverlay().BlockedSenders
	patterns := make([]string, 0, len(blocked))
	for _, entry := range blocked {
		if entry.Pattern != "" {
			patterns = append(patterns, entry.Pattern)
		}
	}
	return patterns
}
