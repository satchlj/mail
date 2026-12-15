package maildirmove

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/notmuch"
)

// Mark records action on ids, all of which belong to account, and reports
// whether the account's mailbox state changed. Callers hold the mutation lock
// and have validated the action with ValidateAction. It lives here rather than
// in the API because mail-sync's sender screener reports spam exactly the way
// the API does.
func Mark(ctx context.Context, nm *notmuch.Client, account *config.Account, ids []string, action Action) (bool, error) {
	if len(ids) == 0 {
		return false, nil
	}
	if account.Kind == config.KindLieer {
		return true, markLieer(ctx, nm, account, ids, action)
	}
	return markMBSync(ctx, nm, account, ids, action)
}

// Partition splits ids by the accounts whose tag they carry. Every account gets
// a slice, empty when none of ids is its; a message delivered to two accounts
// appears under both. The lookups are targeted, so nothing is excluded.
func Partition(ctx context.Context, nm *notmuch.Client, accounts []*config.Account, ids []string) (map[string][]string, error) {
	result := make(map[string][]string, len(accounts))
	for _, account := range accounts {
		result[account.Name] = []string{}
		for start := 0; start < len(ids); start += IDChunk {
			idor, err := IDQuery(ids[start:min(start+IDChunk, len(ids))])
			if err != nil {
				return nil, err
			}
			raw, err := nm.Search(ctx, idor+" and tag:"+account.Tag, 10000, 0, "messages", false)
			if err != nil {
				return nil, err
			}
			var found []string
			if err := json.Unmarshal(raw, &found); err != nil {
				return nil, fmt.Errorf("decode notmuch search JSON: %w", err)
			}
			result[account.Name] = append(result[account.Name], found...)
		}
	}
	return result, nil
}

// SpamSourceTerm matches the account's messages a spam report applies to. It
// leaves out our own sent mail and drafts, so reporting a conversation does not
// report our replies in it: Gmail would file them as spam, and Migadu would
// train on them.
func SpamSourceTerm(account *config.Account) string {
	if account.Kind == config.KindLieer {
		return "not tag:sent and not tag:draft"
	}
	return JunkSourceTerm(account)
}

// markLieer applies an action as tags. lieer pushes them as Gmail labels on the
// next sync, so spam here is Gmail's own "Report spam": SPAM is added and
// INBOX dropped, which is also what trains Google's filter.
func markLieer(ctx context.Context, nm *notmuch.Client, account *config.Account, ids []string, action Action) error {
	for start := 0; start < len(ids); start += IDChunk {
		chunk := ids[start:min(start+IDChunk, len(ids))]
		var err error
		switch action {
		case ActionArchive:
			err = nm.Tag(ctx, chunk, nil, []string{"inbox", "unread"})
		case ActionUnarchive:
			err = nm.Tag(ctx, chunk, []string{"inbox"}, nil)
		case ActionTrash:
			err = nm.Tag(ctx, chunk, []string{"trash"}, []string{"inbox"})
		case ActionSpam, ActionNotSpam:
			var idor string
			if idor, err = IDQuery(chunk); err != nil {
				return err
			}
			if action == ActionSpam {
				err = nm.TagQuery(ctx, idor+" and "+SpamSourceTerm(account), []string{"spam"}, []string{"inbox"})
			} else {
				// Only messages that were spam come back, so "not spam" on a
				// conversation does not put our own sent replies in the inbox.
				err = nm.TagQuery(ctx, idor+" and tag:spam", []string{"inbox"}, []string{"spam"})
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// markMBSync records one action's pending intent on a single mbsync account.
//
// The tags come in two groups. The removals in clear apply to every id, so a
// contradicting intent is always withdrawn; everything else applies only to the
// messages the action can actually move, selected by folder. A no-op action
// therefore tags nothing: archiving a message already in Archive leaves no
// pending tag for mail-sync to reconcile.
//
// That path restriction is also what makes conflicting actions cancel before a
// sync runs. Archive then unarchive leaves the file in INBOX, so unarchive's
// "already in Archive" restriction adds nothing and its unconditional removal
// of pending-archive is all that remains — the message is back where it began,
// with no pending tag. changed still reports true in that case, because a
// pending tag the presets were honouring has gone: the UI has something new to
// show and the debounced sync still has an account whose tags moved. Spam and
// "not spam" cancel the same way.
func markMBSync(ctx context.Context, nm *notmuch.Client, account *config.Account, ids []string, action Action) (bool, error) {
	pendingArchive := config.PendingTag(config.PendingArchive, account)
	pendingInbox := config.PendingTag(config.PendingInbox, account)
	pendingTrash := config.PendingTag(config.PendingTrash, account)
	pendingJunk := config.PendingTag(config.PendingJunk, account)

	var restrict func(string) string
	var add, remove, clear []string
	// withdrawn is the pending tag this action revokes on every id. Revoking one
	// is a change in its own right, because a preset was honouring it.
	withdrawn := ""
	switch action {
	case ActionArchive:
		inbox := account.FolderPath("inbox")
		restrict = func(idor string) string {
			return idor + " and " + notmuch.QueryTerm("path", inbox+"/**")
		}
		// Archive is the one action that also changes read state, and it does so
		// for the whole selection rather than only the files it will move.
		clear, add, withdrawn = []string{"unread", pendingInbox}, []string{pendingArchive}, pendingInbox
	case ActionUnarchive:
		archive := account.FolderPath("archive")
		restrict = func(idor string) string {
			return idor + " and " + notmuch.QueryTerm("path", archive+"/**")
		}
		clear, add, withdrawn = []string{pendingArchive}, []string{pendingInbox}, pendingArchive
	case ActionSpam:
		source := SpamSourceTerm(account)
		restrict = func(idor string) string { return idor + " and " + source }
		// Spam outranks archive and trash on the messages it moves, as the
		// mover orders them, and withdraws a "not spam" that has not run yet.
		clear, add, remove, withdrawn = []string{pendingInbox}, []string{pendingJunk}, []string{pendingArchive, pendingTrash}, pendingInbox
	case ActionNotSpam:
		junk := account.FolderPath("junk")
		restrict = func(idor string) string {
			return idor + " and " + notmuch.QueryTerm("path", junk+"/**")
		}
		// A report that has not moved anything yet is simply withdrawn, which
		// leaves the message wherever it was reported from.
		clear, add, withdrawn = []string{pendingJunk}, []string{pendingInbox}, pendingJunk
	default:
		segment, trash := account.PathSegment, account.FolderPath("trash")
		restrict = func(idor string) string {
			return idor + " and " + notmuch.QueryTerm("path", segment+"/**") +
				" and not " + notmuch.QueryTerm("path", trash+"/**")
		}
		// Trash outranks every other move wherever it applies, exactly as
		// mail-sync orders the moves, so it withdraws them on the same messages.
		add, remove = []string{pendingTrash}, []string{pendingArchive, pendingInbox, pendingJunk}
	}
	changed := false
	for start := 0; start < len(ids); start += IDChunk {
		idor, err := IDQuery(ids[start:min(start+IDChunk, len(ids))])
		if err != nil {
			return changed, err
		}
		query := restrict(idor)
		// Count before tagging: afterwards the same query also matches the
		// messages this call just tagged. A targeted lookup never excludes.
		matched, err := nm.Count(ctx, query)
		if err != nil {
			return changed, err
		}
		if matched == 0 && withdrawn != "" {
			pending, err := nm.Count(ctx, idor+" and tag:"+withdrawn)
			if err != nil {
				return changed, err
			}
			matched = pending
		}
		if matched > 0 {
			changed = true
		}
		if err := nm.TagQuery(ctx, idor, nil, clear); err != nil {
			return changed, err
		}
		// Applied even when the count found nothing: the query, not the count,
		// decides what is tagged, and mbsync can move a file into range between
		// the two because the mutation lock is free while it runs. The count
		// only reports what changed; a genuine no-op tags nothing here.
		if err := nm.TagQuery(ctx, query, add, remove); err != nil {
			return changed, err
		}
	}
	return changed, nil
}
