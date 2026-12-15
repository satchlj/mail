package mailapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/satchlj/mail/internal/blocklist"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/flock"
	"github.com/satchlj/mail/internal/maildirmove"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/snooze"
)

type mutationRequest struct {
	IDs     []string
	Threads []string
}

type tagRequest struct {
	mutationRequest
	Add    []string
	Remove []string
}

func decodeStringListField(w http.ResponseWriter, raw map[string]json.RawMessage, key string) ([]string, bool) {
	value, present := raw[key]
	if !present {
		return []string{}, true
	}
	var result []string
	if err := json.Unmarshal(value, &result); err != nil || result == nil {
		validationError(w, "body", key, "list_type", "Input should be a valid list", nil)
		return nil, false
	}
	return result, true
}

func decodeMutationRequest(w http.ResponseWriter, r *http.Request, withTags bool) (tagRequest, bool) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return tagRequest{}, false
	}
	return decodeMutationFields(w, raw, withTags)
}

// decodeMutationFields reads the selection, and the tag lists when withTags,
// from a decoded body, for handlers whose body carries fields of their own.
func decodeMutationFields(w http.ResponseWriter, raw map[string]json.RawMessage, withTags bool) (tagRequest, bool) {
	ids, ok := decodeStringListField(w, raw, "ids")
	if !ok {
		return tagRequest{}, false
	}
	threads, ok := decodeStringListField(w, raw, "threads")
	if !ok {
		return tagRequest{}, false
	}
	result := tagRequest{mutationRequest: mutationRequest{IDs: ids, Threads: threads}}
	if withTags {
		result.Add, ok = decodeStringListField(w, raw, "add")
		if !ok {
			return tagRequest{}, false
		}
		result.Remove, ok = decodeStringListField(w, raw, "remove")
		if !ok {
			return tagRequest{}, false
		}
	}
	return result, true
}

func (s *Server) resolveIDs(ctx context.Context, ids, threads []string) ([]string, error) {
	resolved := append([]string(nil), ids...)
	if len(threads) > 0 {
		parts := make([]string, len(threads))
		for i, thread := range threads {
			if !threadIDRE.MatchString(thread) {
				return nil, fmt.Errorf("bad thread id %s", pythonRepr(thread))
			}
			parts[i] = "thread:" + thread
		}
		raw, err := s.Notmuch.Search(ctx, strings.Join(parts, " or "), 10000, 0, "messages", false)
		if err != nil {
			return nil, err
		}
		var found []string
		if err := json.Unmarshal(raw, &found); err != nil {
			return nil, fmt.Errorf("decode notmuch search JSON: %w", err)
		}
		resolved = append(resolved, found...)
	}
	seen := make(map[string]struct{}, len(resolved))
	deduped := make([]string, 0, len(resolved))
	for _, id := range resolved {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		deduped = append(deduped, id)
	}
	return deduped, nil
}

var errMutationBusy = errors.New("mail mutation lock timed out")

func (s *Server) sleepUntilContext(ctx context.Context, deadline time.Time) bool {
	if ctx.Err() != nil {
		return false
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	delay := s.lockPollInterval
	if delay > remaining {
		delay = remaining
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Server) acquireMutationLock(ctx context.Context) (*flock.Lock, error) {
	deadline := time.Now().Add(s.mutationTimeout)
	for !s.mutationMu.TryLock() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !s.sleepUntilContext(ctx, deadline) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, errMutationBusy
		}
	}
	remaining := time.Until(deadline)
	if remaining < 0 {
		remaining = 0
	}
	lock, acquired, err := flock.WaitExclusiveContext(ctx, filepath.Join(s.Config.StateDir, "lock"), remaining, s.lockPollInterval)
	if err != nil {
		s.mutationMu.Unlock()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, errMutationBusy
	}
	if !acquired {
		s.mutationMu.Unlock()
		return nil, errMutationBusy
	}
	return lock, nil
}

func (s *Server) withMutationLock(fn func() error) error {
	return s.withMutationLockContext(context.Background(), fn)
}

func (s *Server) withMutationLockContext(ctx context.Context, fn func() error) (err error) {
	lock, err := s.acquireMutationLock(ctx)
	if err != nil {
		return err
	}
	defer func() {
		s.invalidateRevisionCache()
		closeErr := lock.Close()
		s.mutationMu.Unlock()
		if err == nil {
			err = closeErr
		}
	}()
	return fn()
}

func writeMutationError(w http.ResponseWriter, err error) {
	if errors.Is(err, errMutationBusy) {
		jsonError(w, 503, "mail sync is still running; try the action again")
		return
	}
	var configErr maildirmove.ConfigError
	if errors.As(err, &configErr) {
		jsonError(w, 400, err.Error())
		return
	}
	var notmuchErr *notmuch.Error
	if errors.As(err, &notmuchErr) || strings.Contains(err.Error(), "invalid message id") || strings.HasPrefix(err.Error(), "bad thread id") {
		jsonError(w, 400, err.Error())
		return
	}
	jsonError(w, 500, err.Error())
}

func (s *Server) tag(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeMutationRequest(w, r, true)
	if !ok {
		return
	}
	var ids []string
	err := s.withMutationLockContext(r.Context(), func() error {
		var err error
		if ids, err = s.resolveIDs(r.Context(), req.IDs, req.Threads); err != nil {
			return err
		}
		return s.Notmuch.Tag(r.Context(), ids, req.Add, req.Remove)
	})
	if err != nil {
		writeMutationError(w, err)
		return
	}
	s.logStalePathTags(r, ids, req.Add, req.Remove)
	jsonResponse(w, 200, map[string]any{"ok": true})
}

// maildirFlagTags are the tags notmuch keeps in the maildir filename when
// maildir.synchronize_flags is set. Changing one renames the file, which is the
// only tag change that can collide with mbsync renaming the same file.
var maildirFlagTags = map[string]bool{
	"unread": true, "flagged": true, "replied": true, "draft": true, "passed": true,
}

// stalePathScan bounds the detection below to one cheap notmuch call.
const stalePathScan = 50

// logStalePathTags detects the race the sync design knowingly accepts: the
// mutation lock is free while mbsync runs, so a maildir-flag tag written in
// that window can land on a filename mbsync is renaming and silently revert at
// the next index.
func (s *Server) logStalePathTags(r *http.Request, ids, add, remove []string) {
	if len(ids) == 0 {
		return
	}
	flagged := false
	for _, tag := range append(append([]string(nil), add...), remove...) {
		if maildirFlagTags[tag] {
			flagged = true
			break
		}
	}
	segments := make([]string, 0, len(s.Config.Accounts))
	for _, account := range s.Config.Accounts {
		if account.Kind == config.KindMBSync {
			segments = append(segments, "/"+account.PathSegment+"/")
		}
	}
	if !flagged || len(segments) == 0 {
		return
	}
	if len(ids) > stalePathScan {
		ids = ids[:stalePathScan]
	}
	query, err := idOR(ids)
	if err != nil {
		return
	}
	files, err := s.Notmuch.MessageFiles(r.Context(), query)
	if err != nil {
		return
	}
	missing := 0
	for _, path := range files {
		slashed := filepath.ToSlash(path)
		under := false
		for _, segment := range segments {
			if strings.Contains(slashed, segment) {
				under = true
				break
			}
		}
		if !under {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			missing++
		}
	}
	if missing > 0 {
		log.Printf("stale_path_tag id=%s missing=%d", safeRequestID(chimw.GetReqID(r.Context())), missing)
	}
}

const idChunk = maildirmove.IDChunk

func quoteMessageID(id string) (string, error) {
	if strings.Contains(id, `"`) {
		return "", fmt.Errorf("invalid message id: %q", id)
	}
	return `id:"` + id + `"`, nil
}

func idOR(ids []string) (string, error) { return maildirmove.IDQuery(ids) }

func (s *Server) partitionByAccount(ctx context.Context, ids []string) (map[string][]string, error) {
	return maildirmove.Partition(ctx, s.Notmuch, s.Config.Accounts, ids)
}

const (
	actionArchive   = maildirmove.ActionArchive
	actionUnarchive = maildirmove.ActionUnarchive
	actionTrash     = maildirmove.ActionTrash
	actionSpam      = maildirmove.ActionSpam
	actionNotSpam   = maildirmove.ActionNotSpam
)

// applyMailboxAction partitions ids by account and records action on each,
// reporting which accounts changed. Callers hold the mutation lock.
func (s *Server) applyMailboxAction(ctx context.Context, ids []string, action maildirmove.Action, changed map[string]bool) error {
	byAccount, err := s.partitionByAccount(ctx, ids)
	if err != nil {
		return err
	}
	for _, account := range s.Config.Accounts {
		if account.Kind == config.KindMBSync && len(byAccount[account.Name]) > 0 {
			if err := maildirmove.ValidateAction(account, action); err != nil {
				return err
			}
		}
	}
	for _, account := range s.Config.Accounts {
		accountChanged, err := maildirmove.Mark(ctx, s.Notmuch, account, byAccount[account.Name], action)
		changed[account.Name] = changed[account.Name] || accountChanged
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) mutateMailbox(w http.ResponseWriter, r *http.Request, action maildirmove.Action) {
	req, ok := decodeMutationRequest(w, r, false)
	if !ok {
		return
	}
	changed, err := s.mailboxMutationContext(r.Context(), func(changed map[string]bool) error {
		ids, err := s.resolveIDs(r.Context(), req.IDs, req.Threads)
		if err != nil {
			return err
		}
		if err := snooze.CancelMessages(s.Config.SnoozeFile(), ids); err != nil {
			return err
		}
		s.invalidateSnoozeCache()
		if err := s.applyMailboxAction(r.Context(), ids, action, changed); err != nil {
			return err
		}
		if action == actionNotSpam {
			return blocklist.SkipMessages(s.Config.ScreenerFile(), ids)
		}
		return nil
	})
	if err != nil {
		writeMutationError(w, err)
		return
	}
	jsonResponse(w, 200, s.mailboxResponse(changed))
}

func (s *Server) mailboxMutation(fn func(changed map[string]bool) error) (map[string]bool, error) {
	return s.mailboxMutationContext(context.Background(), fn)
}

// mailboxMutationContext runs fn under the mutation lock with a per-account
// changed map, then queues a sync for every account fn changed, even when it
// failed part way: whatever it recorded is in notmuch and has to be pushed.
func (s *Server) mailboxMutationContext(ctx context.Context, fn func(changed map[string]bool) error) (map[string]bool, error) {
	changed := make(map[string]bool, len(s.Config.Accounts))
	for _, account := range s.Config.Accounts {
		changed[account.Name] = false
	}
	err := s.withMutationLockContext(ctx, func() error { return fn(changed) })
	for _, account := range s.Config.Accounts {
		if changed[account.Name] {
			s.triggerSync(account.Name)
		}
	}
	return changed, err
}

func (s *Server) mailboxResponse(changed map[string]bool) map[string]any {
	response := map[string]any{"ok": true}
	for _, account := range s.Config.Accounts {
		response[account.Name] = changed[account.Name]
	}
	return response
}

func (s *Server) archive(w http.ResponseWriter, r *http.Request) {
	s.mutateMailbox(w, r, actionArchive)
}

func (s *Server) unarchive(w http.ResponseWriter, r *http.Request) {
	s.mutateMailbox(w, r, actionUnarchive)
}

func (s *Server) trash(w http.ResponseWriter, r *http.Request) {
	s.mutateMailbox(w, r, actionTrash)
}

func (s *Server) spam(w http.ResponseWriter, r *http.Request) {
	s.mutateMailbox(w, r, actionSpam)
}

func (s *Server) notSpam(w http.ResponseWriter, r *http.Request) {
	s.mutateMailbox(w, r, actionNotSpam)
}
