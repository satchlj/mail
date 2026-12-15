package mailsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/maildirmove"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/snooze"
)

// Wake unarchives the snoozed mail due at now, exactly as the API's
// /api/unarchive would, and reports which accounts it changed. The caller holds
// the mutation lock, which serializes the state file with the API's writes.
//
// An mbsync message gains pending inbox only if it is still in Archive, which
// leaves alone whatever the user trashed or reported elsewhere in the meantime;
// a Gmail message has no folder to go by, so trash, spam, and deleted mail is
// left out explicitly. Woken entries leave the state file. An account that
// fails keeps every entry with a message in it for the next pass, which
// re-marks the rest harmlessly, since unarchive is idempotent.
func Wake(ctx context.Context, nm *notmuch.Client, cfg *config.Config, now time.Time) (map[string]bool, error) {
	path := cfg.SnoozeFile()
	due, pending := snooze.Due(snooze.Load(path), now.Unix())
	if len(due) == 0 {
		return nil, nil
	}
	var ids []string
	for _, entry := range due {
		ids = append(ids, entry.IDs...)
	}
	byAccount, err := maildirmove.Partition(ctx, nm, cfg.Accounts, ids)
	if err != nil {
		return nil, err
	}
	changed := make(map[string]bool, len(cfg.Accounts))
	failed := map[string]bool{}
	var errs []error
	for _, account := range cfg.Accounts {
		accountChanged, err := wakeAccount(ctx, nm, account, byAccount[account.Name])
		changed[account.Name] = accountChanged
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", account.Name, err))
			for _, id := range byAccount[account.Name] {
				failed[id] = true
			}
		}
	}
	for _, entry := range due {
		for _, id := range entry.IDs {
			if failed[id] {
				pending = append(pending, entry)
				break
			}
		}
	}
	if err := snooze.Save(path, pending); err != nil {
		errs = append(errs, err)
	}
	return changed, errors.Join(errs...)
}

func wakeAccount(ctx context.Context, nm *notmuch.Client, account *config.Account, ids []string) (bool, error) {
	if len(ids) == 0 {
		return false, nil
	}
	if account.Kind == config.KindLieer {
		var err error
		if ids, err = liveGmailMessages(ctx, nm, ids); err != nil {
			return false, err
		}
	} else if err := maildirmove.ValidateAction(account, maildirmove.ActionUnarchive); err != nil {
		return false, err
	}
	return maildirmove.Mark(ctx, nm, account, ids, maildirmove.ActionUnarchive)
}

// liveGmailMessages keeps the ids that are not trash, spam, or deleted.
func liveGmailMessages(ctx context.Context, nm *notmuch.Client, ids []string) ([]string, error) {
	var live []string
	for start := 0; start < len(ids); start += maildirmove.IDChunk {
		idor, err := maildirmove.IDQuery(ids[start:min(start+maildirmove.IDChunk, len(ids))])
		if err != nil {
			return nil, err
		}
		raw, err := nm.Search(ctx, idor+" and not tag:trash and not tag:spam and not tag:deleted", 10000, 0, "messages", false)
		if err != nil {
			return nil, err
		}
		var found []string
		if err := json.Unmarshal(raw, &found); err != nil {
			return nil, fmt.Errorf("decode notmuch search JSON: %w", err)
		}
		live = append(live, found...)
	}
	return live, nil
}
