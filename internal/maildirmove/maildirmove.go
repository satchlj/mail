// Package maildirmove moves mbsync maildir files between folders.
//
// The API only records intent, as the per-account pending tags built by
// config.PendingTag; mail-sync is the only process that moves files, so a
// mutation never waits behind a sync holding the maildir. Run applies that
// intent and then clears the tags whose intent the maildir already satisfies,
// which makes the whole pass derivable from current state: a crash between the
// move and the clear, a move performed on the server, and a duplicate file all
// converge on the next run.
package maildirmove

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/notmuch"
)

// IDChunk bounds how many message IDs go into one notmuch query.
const IDChunk = 500

// Action is one mailbox move the API can request.
type Action int

const (
	ActionArchive Action = iota
	ActionUnarchive
	ActionTrash
	// ActionSpam reports spam: Gmail's spam label, or a move into Junk, which
	// is what Migadu trains on.
	ActionSpam
	// ActionNotSpam returns reported spam to the inbox.
	ActionNotSpam
)

// ConfigError reports an account whose folder configuration cannot express an
// action. Callers turn it into a client error rather than a server error.
type ConfigError struct{ Detail string }

func (e ConfigError) Error() string { return e.Detail }

// uidMarkerRE matches the mbsync UID marker, which belongs to the source folder
// and must not follow a file into another one.
var uidMarkerRE = regexp.MustCompile(`,U=\d+`)

// ValidateAction reports whether account configures the folders an action needs.
func ValidateAction(account *config.Account, action Action) error {
	required := []string{"trash"}
	actionName := "trash"
	switch action {
	case ActionArchive:
		required, actionName = []string{"inbox", "archive"}, "archive"
	case ActionUnarchive:
		required, actionName = []string{"archive", "inbox"}, "unarchive"
	case ActionSpam:
		required, actionName = []string{"junk"}, "spam"
	case ActionNotSpam:
		required, actionName = []string{"junk", "inbox"}, "not spam"
	}
	for _, folder := range required {
		if strings.TrimSpace(account.Folders[folder]) == "" {
			return ConfigError{fmt.Sprintf("account %q: folders.%s is required for %s", account.Name, folder, actionName)}
		}
	}
	return nil
}

// IDQuery renders message IDs as one parenthesized notmuch disjunction.
func IDQuery(ids []string) (string, error) {
	parts := make([]string, len(ids))
	for i, id := range ids {
		if strings.Contains(id, `"`) {
			return "", fmt.Errorf("invalid message id: %q", id)
		}
		parts[i] = `id:"` + id + `"`
	}
	return "(" + strings.Join(parts, " or ") + ")", nil
}

// MoveFile hard-links path into account's folderKey folder and unlinks the
// source, stripping the UID marker. It reports false when path is already gone
// or is not a regular file. suffix names the collision copy.
func MoveFile(mailRoot string, account *config.Account, path, folderKey, suffix string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	destDir := filepath.Join(mailRoot, account.PathSegment, account.Folders[folderKey], "cur")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return false, err
	}
	cleanName := uidMarkerRE.ReplaceAllString(filepath.Base(path), "")
	collisionName := fmt.Sprintf("%s.%s-%d", cleanName, suffix, os.Getpid())
	for attempt := 0; ; attempt++ {
		name := cleanName
		if attempt == 1 {
			name = collisionName
		} else if attempt > 1 {
			name = fmt.Sprintf("%s-%d", collisionName, attempt)
		}
		dest := filepath.Join(destDir, name)
		if dest == path {
			// Already at its destination under the name it would be given, so
			// there is nothing to unlink: the file is the only copy.
			return false, nil
		}
		if err := os.Link(path, dest); errors.Is(err, os.ErrExist) {
			// A crash between the link and the unlink leaves the destination
			// already linked to this exact file. Finishing that move must not
			// also leave a second, suffixed copy behind.
			if destInfo, statErr := os.Stat(dest); statErr == nil && os.SameFile(info, destInfo) {
				if err := os.Remove(path); err != nil {
					return false, err
				}
				return true, nil
			}
			continue
		} else if err != nil {
			return false, err
		}
		if err := os.Remove(path); err != nil {
			_ = os.Remove(dest)
			return false, err
		}
		return true, nil
	}
}

// MoveBatch moves every file notmuch lists for the given IDs under query. It
// reports whether reconciliation is needed.
func MoveBatch(ctx context.Context, nm *notmuch.Client, mailRoot string, account *config.Account,
	ids []string, query func(string) string, folderKey, suffix string) (bool, error) {
	needsReconcile := false
	for start := 0; start < len(ids); start += IDChunk {
		end := min(start+IDChunk, len(ids))
		idQuery, err := IDQuery(ids[start:end])
		if err != nil {
			return needsReconcile, err
		}
		files, err := nm.MessageFiles(ctx, query(idQuery))
		if err != nil {
			return needsReconcile, err
		}
		// Indexed paths can be stale after a previous move whose notmuch new failed.
		// Finding any source path means reconciliation must run, even if the file is
		// already gone when this retry reaches the filesystem.
		needsReconcile = needsReconcile || len(files) > 0
		for _, path := range files {
			if _, err := MoveFile(mailRoot, account, path, folderKey, suffix); err != nil {
				return needsReconcile, err
			}
		}
	}
	return needsReconcile, nil
}

// step is one pending-intent kind, applied in the declared order. Trash runs
// first so it wins a conflict, and it empties INBOX and Archive of anything
// destined for the trash before the other steps look there. Junk runs next for
// the same reason: a message reported as spam leaves INBOX before the archive
// step would have moved it.
type step struct {
	kind      config.PendingKind
	folderKey string
	suffix    string
	required  []string
}

// The inbox step needs only an inbox: its sources are Archive and Junk, and
// inboxSources skips whichever of them the account does not configure.
var steps = []step{
	{config.PendingTrash, "trash", "trashed", []string{"trash"}},
	{config.PendingJunk, "junk", "junked", []string{"junk"}},
	{config.PendingArchive, "archive", "archived", []string{"inbox", "archive"}},
	{config.PendingInbox, "inbox", "inboxed", []string{"inbox"}},
}

// inboxSources lists the folders the inbox step moves from: unarchive brings
// mail back from Archive and "not spam" brings it back from Junk.
func inboxSources(account *config.Account) []string {
	var sources []string
	for _, name := range []string{"archive", "junk"} {
		if folder := account.FolderPath(name); folder != "" {
			sources = append(sources, folder)
		}
	}
	return sources
}

// JunkSourceTerm matches the messages a spam report can move into Junk: any of
// the account's mail not already there, except our own sent mail and drafts,
// which reporting a conversation as spam must leave alone. notmuch path terms
// match a message by any of its files, so a message with a copy in Sent is not
// a source at all; the API and the mover share this term so they agree.
func JunkSourceTerm(account *config.Account) string {
	term := pathTerm(account.PathSegment) + " and not " + pathTerm(account.FolderPath("junk"))
	for _, name := range []string{"sent", "drafts"} {
		if folder := account.FolderPath(name); folder != "" {
			term += " and not " + pathTerm(folder)
		}
	}
	return term
}

// moveQuery lists the files whose location still contradicts the intent.
func moveQuery(account *config.Account, kind config.PendingKind) string {
	tag := "tag:" + config.PendingTag(kind, account)
	switch kind {
	case config.PendingTrash:
		return tag + " and " + pathTerm(account.PathSegment) + " and not " + pathTerm(account.FolderPath("trash"))
	case config.PendingJunk:
		return tag + " and " + JunkSourceTerm(account)
	case config.PendingArchive:
		// The trash step has already emptied INBOX of anything also marked for
		// the trash, unless it was skipped for missing folder configuration.
		return tag + " and not tag:" + config.PendingTag(config.PendingTrash, account) +
			" and " + pathTerm(account.FolderPath("inbox"))
	default:
		return tag + " and " + pathAny(inboxSources(account))
	}
}

// residualQuery matches the messages the maildir already agrees with, so the
// clear is driven by state rather than by what this run happened to move.
func residualQuery(account *config.Account, kind config.PendingKind) string {
	tag := "tag:" + config.PendingTag(kind, account)
	switch kind {
	case config.PendingTrash:
		return tag + " and not (" + pathTerm(account.PathSegment) +
			" and not " + pathTerm(account.FolderPath("trash")) + ")"
	case config.PendingJunk:
		return tag + " and not (" + JunkSourceTerm(account) + ")"
	case config.PendingArchive:
		return tag + " and not " + pathTerm(account.FolderPath("inbox"))
	default:
		return tag + " and not " + pathAny(inboxSources(account))
	}
}

func pathTerm(folder string) string {
	return notmuch.QueryTerm("path", folder+"/**")
}

// pathAny matches a message with a file in any of folders, which stepMissing
// guarantees is at least one. A single folder keeps the bare term, so an
// account without Junk keeps its historical query.
func pathAny(folders []string) string {
	if len(folders) == 1 {
		return pathTerm(folders[0])
	}
	terms := make([]string, len(folders))
	for i, folder := range folders {
		terms[i] = pathTerm(folder)
	}
	return "(" + strings.Join(terms, " or ") + ")"
}

// isSource reports whether a listed file is one this step may move. notmuch
// search --output=files lists every file of a matching message, including this
// account's other folders and another account's copy of the same mail, so the
// path restriction in the query selects messages and this selects files.
// Folders are matched as path components rather than against mail_root, which
// notmuch reports as its database was configured, symlinks and all.
func isSource(account *config.Account, kind config.PendingKind, path string) bool {
	directory := filepath.ToSlash(filepath.Dir(path)) + "/"
	under := func(folder string) bool {
		return folder != "" && strings.Contains(directory, "/"+folder+"/")
	}
	switch kind {
	case config.PendingTrash:
		return under(account.PathSegment) && !under(account.FolderPath("trash"))
	case config.PendingJunk:
		return under(account.PathSegment) && !under(account.FolderPath("junk")) &&
			!under(account.FolderPath("sent")) && !under(account.FolderPath("drafts"))
	case config.PendingArchive:
		return under(account.FolderPath("inbox"))
	default:
		return under(account.FolderPath("archive")) || under(account.FolderPath("junk"))
	}
}

func missingFolder(account *config.Account, required []string) string {
	for _, folder := range required {
		if strings.TrimSpace(account.Folders[folder]) == "" {
			return folder
		}
	}
	return ""
}

// stepMissing names a folder whose absence keeps current from running on
// account. The inbox step also needs at least one source to move from.
func stepMissing(account *config.Account, current step) string {
	if missing := missingFolder(account, current.required); missing != "" {
		return missing
	}
	if current.kind == config.PendingInbox && len(inboxSources(account)) == 0 {
		return "archive"
	}
	return ""
}

// Run applies and then clears every mbsync account's pending mailbox intent. It
// reports the accounts whose maildir it changed, which the caller must push to
// the server even when they were not the account it was asked to sync.
func Run(ctx context.Context, nm *notmuch.Client, cfg *config.Config) (map[string]bool, error) {
	moved := make(map[string]bool, len(cfg.Accounts))
	// notmuch new is expensive, so one stale index entry reconciles the whole
	// run rather than every query that trips over it.
	reindexed := false
	changed := false
	for _, account := range cfg.Accounts {
		if account.Kind != config.KindMBSync {
			continue
		}
		if err := resolveJunkConflicts(ctx, nm, account); err != nil {
			return moved, err
		}
		for _, current := range steps {
			if !applicable(ctx, nm, account, current) {
				continue
			}
			accountMoved, err := runStep(ctx, nm, cfg.MailRoot, account, current, &reindexed)
			if accountMoved {
				moved[account.Name] = true
				changed = true
			}
			if err != nil {
				return moved, err
			}
		}
	}
	if changed {
		if err := nm.New(ctx); err != nil {
			return moved, err
		}
	}
	for _, account := range cfg.Accounts {
		if account.Kind != config.KindMBSync {
			continue
		}
		for _, current := range steps {
			if stepMissing(account, current) != "" {
				continue
			}
			if err := nm.TagQuery(ctx, residualQuery(account, current.kind), nil,
				[]string{config.PendingTag(current.kind, account)}); err != nil {
				return moved, err
			}
		}
	}
	return moved, nil
}

// resolveJunkConflicts withdraws whichever of two contradicting intents loses
// before any file moves. The API never records both, but a raw tag request can,
// and junk's sources are "everywhere but Junk", so the two moves would otherwise
// undo each other on alternate runs instead of converging. Trash outranks junk,
// as it outranks every move; junk outranks a return to the inbox.
func resolveJunkConflicts(ctx context.Context, nm *notmuch.Client, account *config.Account) error {
	if missingFolder(account, []string{"junk"}) != "" {
		return nil
	}
	pendingJunk := config.PendingTag(config.PendingJunk, account)
	pendingTrash := config.PendingTag(config.PendingTrash, account)
	pendingInbox := config.PendingTag(config.PendingInbox, account)
	if err := nm.TagQuery(ctx, "tag:"+pendingJunk+" and tag:"+pendingTrash, nil, []string{pendingJunk}); err != nil {
		return err
	}
	return nm.TagQuery(ctx, "tag:"+pendingInbox+" and tag:"+pendingJunk, nil, []string{pendingInbox})
}

// applicable reports whether a step can run, logging the pending work an
// account's folder configuration cannot express. The count keeps a permanently
// unconfigurable account from logging on every run when nothing is pending.
func applicable(ctx context.Context, nm *notmuch.Client, account *config.Account, current step) bool {
	missing := stepMissing(account, current)
	if missing == "" {
		return true
	}
	tag := config.PendingTag(current.kind, account)
	if pending, err := nm.Count(ctx, "tag:"+tag); err == nil && pending > 0 {
		log.Printf("maildirmove: account %q has no folders.%s; leaving %d message(s) tagged %s",
			account.Name, missing, pending, tag)
	}
	return false
}

func runStep(ctx context.Context, nm *notmuch.Client, mailRoot string, account *config.Account,
	current step, reindexed *bool) (bool, error) {
	query := moveQuery(account, current.kind)
	files, err := nm.MessageFiles(ctx, query)
	if err != nil {
		return false, err
	}
	moved := false
	for {
		stale := false
		for _, path := range files {
			if !isSource(account, current.kind, path) {
				continue
			}
			didMove, err := MoveFile(mailRoot, account, path, current.folderKey, current.suffix)
			if err != nil {
				return moved, err
			}
			if didMove {
				moved = true
			} else {
				stale = true
			}
		}
		// A listed file that is not on disk means the index predates an earlier
		// move, so the query can also be hiding files it should have listed.
		if !stale || *reindexed {
			return moved, nil
		}
		*reindexed = true
		if err := nm.New(ctx); err != nil {
			return moved, err
		}
		if files, err = nm.MessageFiles(ctx, query); err != nil {
			return moved, err
		}
	}
}
