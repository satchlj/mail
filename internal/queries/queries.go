// Package queries generates the notmuch folder presets shared by the API.
package queries

import (
	"fmt"
	"strings"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/notmuch"
)

// Presets maps scope ("unified" or account name) to folder query strings.
type Presets map[string]map[string]string

// Build reproduces the Python query generator exactly, preserving account order
// in every unified OR expression.
func Build(cfg *config.Config) Presets {
	perAccount := make(map[string]map[string]string, len(cfg.Accounts))
	for _, account := range cfg.Accounts {
		if account.Kind == config.KindLieer {
			perAccount[account.Name] = lieerMap(account.Tag)
		} else {
			perAccount[account.Name] = mbsyncMap(account)
		}
	}

	result := Presets{"unified": unified(cfg.Accounts, perAccount)}
	for _, account := range cfg.Accounts {
		result[account.Name] = perAccount[account.Name]
	}
	return result
}

func lieerMap(tag string) map[string]string {
	live := "not tag:trash and not tag:spam"
	return map[string]string{
		"inbox":   fmt.Sprintf("tag:%s and tag:inbox and %s", tag, live),
		"unread":  fmt.Sprintf("tag:%s and tag:unread and %s", tag, live),
		"flagged": fmt.Sprintf("tag:%s and tag:flagged and not tag:trash", tag),
		"sent":    fmt.Sprintf("tag:%s and tag:sent", tag),
		"drafts":  fmt.Sprintf("tag:%s and tag:draft and not tag:trash", tag),
		"trash":   fmt.Sprintf("tag:%s and tag:trash", tag),
		"spam":    fmt.Sprintf("tag:%s and tag:spam", tag),
		"all":     fmt.Sprintf("tag:%s and %s", tag, live),
	}
}

func mbsyncMap(account *config.Account) map[string]string {
	inbox := account.FolderPath("inbox")
	archive := account.FolderPath("archive")
	trash := account.FolderPath("trash")
	junk := account.FolderPath("junk")
	pendingTrash := config.PendingTag(config.PendingTrash, account)
	pendingJunk := config.PendingTag(config.PendingJunk, account)
	// An mbsync message's mailbox is its folder until the API records a pending
	// move on it; the tag then wins, so a view flips before mail-sync moves the
	// file. Trash and Junk outrank the mailbox moves, exactly as mail-sync
	// applies them, so either one hides a message from every live view at once.
	live := "not tag:deleted"
	if trash != "" {
		live += " and not " + notmuch.QueryTerm("folder", trash)
	}
	if junk != "" {
		live += " and not " + notmuch.QueryTerm("folder", junk)
	}
	live += " and not tag:" + pendingTrash
	if junk != "" {
		// Without a junk folder the API refuses to record pending junk, so the
		// term would only lengthen every query.
		live += " and not tag:" + pendingJunk
	}

	result := map[string]string{
		"inbox":   fmt.Sprintf("tag:%s and %s and not tag:deleted", account.Tag, mailboxTerm(account, inbox, config.PendingInbox)),
		"unread":  fmt.Sprintf("tag:%s and tag:unread and %s", account.Tag, live),
		"flagged": fmt.Sprintf("tag:%s and tag:flagged and %s", account.Tag, live),
		"all":     fmt.Sprintf("tag:%s and %s", account.Tag, live),
	}
	optional := []struct{ key, folder string }{
		{"sent", account.FolderPath("sent")},
		{"drafts", account.FolderPath("drafts")},
	}
	for _, item := range optional {
		if item.folder != "" {
			// A trashed message stays in this folder until the next sync moves
			// it, so pending trash has to hide it here too or its count lingers.
			// Pending junk never applies here: reporting spam leaves our own
			// sent mail and drafts where they are.
			result[item.key] = fmt.Sprintf("tag:%s and %s and not tag:%s", account.Tag, notmuch.QueryTerm("folder", item.folder), pendingTrash)
		}
	}
	if archive != "" {
		result["archive"] = fmt.Sprintf("tag:%s and %s", account.Tag, mailboxTerm(account, archive, config.PendingArchive))
	}
	if trash != "" && junk != "" {
		// Spam can be reported from the trash, and the message has to leave
		// this view at once rather than show in Trash and Spam until a sync.
		result["trash"] = fmt.Sprintf("tag:%s and (((%s or tag:deleted) and not tag:%s) or tag:%s)", account.Tag, notmuch.QueryTerm("folder", trash), pendingJunk, pendingTrash)
	} else if trash != "" {
		result["trash"] = fmt.Sprintf("tag:%s and (%s or tag:deleted or tag:%s)", account.Tag, notmuch.QueryTerm("folder", trash), pendingTrash)
	}
	if junk != "" {
		// "junk" is the raw folder and predates pending intent; "spam" is the
		// mailbox the UI shows, which a pending move flips like any other.
		result["junk"] = fmt.Sprintf("tag:%s and %s", account.Tag, notmuch.QueryTerm("folder", junk))
		result["spam"] = fmt.Sprintf("tag:%s and %s", account.Tag, mailboxTerm(account, junk, config.PendingJunk))
	}
	return result
}

// pendingKinds lists the pending moves an account can carry. Junk is only
// possible with a junk folder configured.
func pendingKinds(account *config.Account) []config.PendingKind {
	kinds := []config.PendingKind{config.PendingArchive, config.PendingInbox, config.PendingTrash}
	if account.FolderPath("junk") != "" {
		kinds = append(kinds, config.PendingJunk)
	}
	return kinds
}

// mailboxTerm matches the messages an mbsync mailbox holds: the ones whose
// folder places them there and no pending move takes them away, plus the ones a
// pending move brings in.
func mailboxTerm(account *config.Account, folder string, kind config.PendingKind) string {
	var displaced []string
	for _, other := range pendingKinds(account) {
		if other != kind {
			displaced = append(displaced, " and not tag:"+config.PendingTag(other, account))
		}
	}
	return fmt.Sprintf("((%s%s) or tag:%s)", notmuch.QueryTerm("folder", folder),
		strings.Join(displaced, ""), config.PendingTag(kind, account))
}

func unified(accounts []*config.Account, perAccount map[string]map[string]string) map[string]string {
	result := make(map[string]string)
	join := func(folder string, wrap bool) []string {
		var parts []string
		for _, account := range accounts {
			fragment := perAccount[account.Name][folder]
			if fragment == "" {
				continue
			}
			if wrap {
				fragment = "(" + fragment + ")"
			}
			parts = append(parts, fragment)
		}
		return parts
	}
	if parts := join("inbox", true); len(parts) > 0 {
		result["inbox"] = strings.Join(parts, " or ")
	}
	// Unified unread intentionally matches the raw search query. Account-scoping
	// here drops historical unread mail whose account tag is missing.
	result["unread"] = "tag:unread"
	if len(accounts) > 0 {
		tags := make([]string, 0, len(accounts))
		for _, account := range accounts {
			tags = append(tags, "tag:"+account.Tag)
		}
		result["flagged"] = "(" + strings.Join(tags, " or ") + ") and tag:flagged and not tag:deleted and not tag:trash"
	}
	for _, folder := range []string{"sent", "drafts"} {
		parts := join(folder, false)
		for i := range parts {
			parts[i] = "(" + parts[i] + ")"
		}
		if len(parts) > 0 {
			result[folder] = strings.Join(parts, " or ")
		}
	}
	if parts := join("all", true); len(parts) > 0 {
		result["all"] = strings.Join(parts, " or ")
	}
	if parts := join("spam", true); len(parts) > 0 {
		result["spam"] = strings.Join(parts, " or ")
	}
	return result
}

// InboxPredicate matches any account's inbox location without live-message
// exclusions. Lieer inboxes share tag:inbox; mbsync inboxes are folder-driven
// with the same pending-move override the presets use.
func InboxPredicate(cfg *config.Config) string {
	var parts []string
	haveLieer := false
	for _, account := range cfg.Accounts {
		if account.Kind == config.KindLieer {
			haveLieer = true
			continue
		}
		if inbox := account.FolderPath("inbox"); inbox != "" {
			parts = append(parts, fmt.Sprintf("(tag:%s and %s)", account.Tag, mailboxTerm(account, inbox, config.PendingInbox)))
		}
	}
	if haveLieer {
		parts = append([]string{"tag:inbox"}, parts...)
	}
	return strings.Join(parts, " or ")
}
