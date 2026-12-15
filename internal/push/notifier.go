package push

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/queries"
)

const (
	maxChangedMessages         = 50
	maxSeenIDs                 = 1000
	maxPendingIDs              = 1000
	maxPendingTokensPerMessage = 100
)

// HTTPClient is implemented by http.Client and test fakes.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Notmuch supplies the three queries needed to build notifications.
type Notmuch interface {
	SearchSorted(context.Context, string, int, int, string, string, bool) (json.RawMessage, error)
	ShowMessage(context.Context, string, bool) (json.RawMessage, error)
}

type pendingDelivery struct {
	MessageID string   `json:"message_id"`
	Tokens    []string `json:"tokens"`
}

type pushState struct {
	SeenMessageIDs         []string          `json:"seen_message_ids"`
	WebPushSeenIDs         []string          `json:"web_push_seen_ids,omitempty"`
	PendingMessageIDs      []string          `json:"pending_message_ids,omitempty"`
	PendingDeliveries      []pendingDelivery `json:"pending_deliveries,omitempty"`
	RetrySinceRevision     *int              `json:"retry_since_revision,omitempty"`
	LastSuccessfulRevision *int              `json:"last_successful_revision,omitempty"`
	UpdatedAt              int64             `json:"updated_at,omitempty"`
}

type messageMetadata struct {
	MessageID string
	ThreadID  string
	Sender    string
	Subject   string
}

// Notifier is the production best-effort mail-sync notification hook.
type Notifier struct {
	HTTP    HTTPClient
	Clock   func() time.Time
	Notmuch Notmuch
	Logger  *log.Logger
}

// NewNotifier constructs a production notifier using the notmuch CLI and HTTP.
func NewNotifier(cfg *config.Config, env []string) *Notifier {
	notifier := &Notifier{
		Clock: time.Now,
	}
	if cfg != nil {
		notifier.Notmuch = notmuch.NewClient(cfg.NotmuchConfig, env)
	}
	return notifier
}

func (n *Notifier) now() time.Time {
	if n.Clock != nil {
		return n.Clock()
	}
	return time.Now()
}

func (n *Notifier) warnf(format string, args ...any) {
	if n.Logger != nil {
		n.Logger.Printf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (n *Notifier) http() HTTPClient {
	if n.HTTP != nil {
		return n.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func readState(path string) pushState {
	var state pushState
	if found, err := atomicfile.ReadJSON(path, &state); err != nil || !found {
		return pushState{SeenMessageIDs: []string{}}
	}
	return state
}

func findMessage(value any) map[string]any {
	switch value := value.(type) {
	case map[string]any:
		if value["id"] != nil && value["headers"] != nil {
			return value
		}
		for _, child := range value {
			if found := findMessage(child); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range value {
			if found := findMessage(child); found != nil {
				return found
			}
		}
	}
	return nil
}

func senderName(raw string) string {
	if address, err := mail.ParseAddress(raw); err == nil {
		if address.Name != "" {
			return address.Name
		}
		if address.Address != "" {
			return address.Address
		}
	}
	if raw = strings.TrimSpace(raw); raw != "" {
		return raw
	}
	return "New mail"
}

func (n *Notifier) changedMessageIDs(ctx context.Context, cfg *config.Config, since int) ([]string, error) {
	inbox := queries.InboxPredicate(cfg)
	if inbox == "" {
		return nil, nil
	}
	query := fmt.Sprintf("lastmod:%d.. and tag:unread and (%s)", since+1, inbox)
	ids := []string{}
	queued := map[string]bool{}
	for offset := 0; ; {
		// The discovery scan runs a preset inbox query, so it excludes like one.
		raw, err := n.Notmuch.SearchSorted(ctx, query, maxChangedMessages, offset, "messages", "oldest-first", true)
		if err != nil {
			return nil, err
		}
		var page []string
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		// Xapian 2.0.0 through 2.1.0 can match a message that an AND_NOT in the
		// predicate excludes when a value range is ANDed alongside it: an
		// AND_NOT whose first skip_to lands on or before its left side's first
		// document skips checking the right side. That announced mail the
		// screener had just reported as spam. The bug only adds matches, so the
		// page is confirmed by an id-scoped query without the range, which costs
		// a query only when there is something to announce.
		eligible, err := n.eligibleAmong(ctx, inbox, page)
		if err != nil {
			return nil, err
		}
		for _, id := range page {
			if eligible[id] && !queued[id] {
				queued[id] = true
				ids = append(ids, id)
			}
		}
		if len(page) < maxChangedMessages {
			break
		}
		offset += len(page)
	}
	return ids, nil
}

// eligibleAmong reports which of ids are unread inbox mail. It runs a preset
// inbox query, so it excludes like one.
func (n *Notifier) eligibleAmong(ctx context.Context, inbox string, ids []string) (map[string]bool, error) {
	terms := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			terms = append(terms, `id:"`+quoteNotmuch(id)+`"`)
		}
	}
	eligible := make(map[string]bool, len(terms))
	if len(terms) == 0 {
		return eligible, nil
	}
	query := fmt.Sprintf("(%s) and tag:unread and (%s)", strings.Join(terms, " or "), inbox)
	raw, err := n.Notmuch.SearchSorted(ctx, query, len(terms), 0, "messages", "oldest-first", true)
	if err != nil {
		return nil, err
	}
	var matched []string
	if err := json.Unmarshal(raw, &matched); err != nil {
		return nil, err
	}
	for _, id := range matched {
		eligible[id] = true
	}
	return eligible, nil
}

func quoteNotmuch(value string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value)
}

func (n *Notifier) messageEligible(ctx context.Context, cfg *config.Config, id string) (bool, error) {
	inbox := queries.InboxPredicate(cfg)
	if inbox == "" {
		return false, nil
	}
	query := fmt.Sprintf(`id:"%s" and tag:unread and (%s)`, quoteNotmuch(id), inbox)
	// Match eligibleAmong: exclude spam/deleted/excluded tags on retry checks too.
	raw, err := n.Notmuch.SearchSorted(ctx, query, 1, 0, "messages", "oldest-first", true)
	if err != nil {
		return false, err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return false, err
	}
	for _, candidate := range ids {
		if candidate == id {
			return true, nil
		}
	}
	return false, nil
}

func (n *Notifier) metadataForMessage(ctx context.Context, id string) (messageMetadata, bool, error) {
	forest, err := n.Notmuch.ShowMessage(ctx, id, false)
	if err != nil {
		return messageMetadata{}, false, err
	}
	var value any
	if err := json.Unmarshal(forest, &value); err != nil {
		return messageMetadata{}, false, err
	}
	msg := findMessage(value)
	if msg == nil {
		return messageMetadata{}, false, nil
	}
	threadsRaw, err := n.Notmuch.SearchSorted(ctx, `id:"`+quoteNotmuch(id)+`"`, 1, 0, "threads", "newest-first", false)
	if err != nil {
		return messageMetadata{}, false, err
	}
	var threads []string
	if err := json.Unmarshal(threadsRaw, &threads); err != nil {
		return messageMetadata{}, false, err
	}
	headers, _ := msg["headers"].(map[string]any)
	from, _ := headers["From"].(string)
	subject, _ := headers["Subject"].(string)
	if subject == "" {
		subject = "(no subject)"
	}
	threadID := ""
	if len(threads) > 0 {
		threadID = threads[0]
	}
	return messageMetadata{MessageID: id, ThreadID: threadID, Sender: senderName(from), Subject: subject}, true, nil
}

func (n *Notifier) newMessageMetadata(ctx context.Context, cfg *config.Config, since int, seen map[string]bool) ([]messageMetadata, error) {
	ids, err := n.changedMessageIDs(ctx, cfg, since)
	if err != nil {
		return nil, err
	}
	messages := make([]messageMetadata, 0, len(ids))
	queued := make(map[string]bool, len(seen)+len(ids))
	for id := range seen {
		queued[id] = true
	}
	for _, id := range ids {
		if queued[id] {
			continue
		}
		queued[id] = true
		message, found, err := n.metadataForMessage(ctx, id)
		if err != nil {
			return nil, err
		}
		if found {
			messages = append(messages, message)
		}
	}
	return messages, nil
}

func compactIDs(ids []string, limit int, excluded map[string]bool) []string {
	unique := make([]string, 0, len(ids))
	positions := map[string]int{}
	for _, id := range ids {
		if id == "" || excluded[id] {
			continue
		}
		if pos, exists := positions[id]; exists {
			unique[pos] = ""
		}
		positions[id] = len(unique)
		unique = append(unique, id)
	}
	compacted := unique[:0]
	for _, id := range unique {
		if id != "" {
			compacted = append(compacted, id)
		}
	}
	if len(compacted) > limit {
		compacted = compacted[len(compacted)-limit:]
	}
	return compacted
}

func compactTokens(tokens []string) []string {
	seen := map[string]bool{}
	compacted := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		compacted = append(compacted, token)
	}
	if len(compacted) > maxPendingTokensPerMessage {
		compacted = compacted[len(compacted)-maxPendingTokensPerMessage:]
	}
	return compacted
}

func compactDeliveries(deliveries []pendingDelivery, seenIDs map[string]bool) []pendingDelivery {
	positions := map[string]int{}
	compacted := make([]pendingDelivery, 0, len(deliveries))
	for _, delivery := range deliveries {
		if delivery.MessageID == "" || seenIDs[delivery.MessageID] {
			continue
		}
		delivery.Tokens = compactTokens(delivery.Tokens)
		if len(delivery.Tokens) == 0 {
			continue
		}
		if pos, exists := positions[delivery.MessageID]; exists {
			compacted[pos].Tokens = compactTokens(append(compacted[pos].Tokens, delivery.Tokens...))
			continue
		}
		positions[delivery.MessageID] = len(compacted)
		compacted = append(compacted, delivery)
	}
	if len(compacted) > maxPendingIDs {
		compacted = compacted[len(compacted)-maxPendingIDs:]
	}
	return compacted
}

// NotifyNewMessages performs best-effort fanout and never returns an error into sync.
func (n *Notifier) NotifyNewMessages(ctx context.Context, cfg *config.Config, env []string, sinceRevision, currentRevision *int) error {
	if cfg == nil {
		return nil
	}
	worker := n
	if n.Notmuch == nil {
		cp := *n
		cp.Notmuch = notmuch.NewClient(cfg.NotmuchConfig, env)
		worker = &cp
	}
	n = worker
	registry := Registry{Config: cfg, Now: n.Clock}
	tokens := registry.tokens()
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil
	}
	err := withFileLockContext(ctx, filepath.Join(cfg.StateDir, "push-state.lock"), func() error {
		n.notifyLocked(ctx, cfg, env, registry, tokens, sinceRevision, currentRevision)
		return nil
	})
	if err != nil {
		n.warnf("lock push state: %v", err)
	}
	return nil
}

func (n *Notifier) notifyLocked(ctx context.Context, cfg *config.Config, env []string, registry Registry, tokens []string, sinceRevision, currentRevision *int) {
	state := readState(cfg.PushStateFile())
	seen := make(map[string]bool, len(state.SeenMessageIDs))
	for _, id := range state.SeenMessageIDs {
		seen[id] = true
	}
	state.SeenMessageIDs = compactIDs(state.SeenMessageIDs, maxSeenIDs, map[string]bool{})

	webSeen := make(map[string]bool, len(state.WebPushSeenIDs)+len(state.SeenMessageIDs))
	for _, id := range state.SeenMessageIDs {
		webSeen[id] = true
	}
	for _, id := range state.WebPushSeenIDs {
		webSeen[id] = true
	}
	state.WebPushSeenIDs = compactIDs(state.WebPushSeenIDs, maxSeenIDs, map[string]bool{})

	// Migrate the legacy message-only queue by snapshotting the currently registered
	// tokens. Existing per-token records remain authoritative on later retries.
	for _, id := range compactIDs(state.PendingMessageIDs, maxPendingIDs, seen) {
		state.PendingDeliveries = append(state.PendingDeliveries, pendingDelivery{MessageID: id, Tokens: tokens})
	}
	state.PendingMessageIDs = nil
	state.PendingDeliveries = compactDeliveries(state.PendingDeliveries, seen)

	scanSince := sinceRevision
	if scanSince == nil {
		scanSince = state.LastSuccessfulRevision
	}
	if state.RetrySinceRevision != nil && (scanSince == nil || *state.RetrySinceRevision < *scanSince) {
		scanSince = state.RetrySinceRevision
	}
	if scanSince == nil {
		// A first run with no pre-sync revision cannot distinguish newly indexed mail
		// from old unread mail. Bootstrap at the post-index revision without fanout;
		// future failed probes can safely resume from this baseline.
		if currentRevision != nil {
			baseline := *currentRevision
			state.LastSuccessfulRevision = &baseline
		}
		state.UpdatedAt = n.now().Unix()
		if err := atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600); err != nil {
			n.warnf("write push bootstrap state: %v", err)
		}
		return
	}

	scanValue := *scanSince
	state.RetrySinceRevision = &scanValue
	state.UpdatedAt = n.now().Unix()
	if err := atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600); err != nil {
		n.warnf("write push retry state: %v", err)
		return
	}

	discovered, err := n.changedMessageIDs(ctx, cfg, scanValue)
	if err != nil {
		n.warnf("push preparation failed: %v", err)
		return
	}
	discoveredSet := make(map[string]bool, len(discovered))
	pendingSet := make(map[string]bool, len(state.PendingDeliveries))
	for _, delivery := range state.PendingDeliveries {
		pendingSet[delivery.MessageID] = true
	}
	newForWebPush := make([]string, 0, len(discovered))
	for _, id := range discovered {
		discoveredSet[id] = true
		if id != "" && !webSeen[id] {
			newForWebPush = append(newForWebPush, id)
			webSeen[id] = true
		}
		if id != "" && !seen[id] && !pendingSet[id] && len(tokens) > 0 {
			state.PendingDeliveries = append(state.PendingDeliveries, pendingDelivery{MessageID: id, Tokens: tokens})
			pendingSet[id] = true
		}
	}
	state.PendingDeliveries = compactDeliveries(state.PendingDeliveries, seen)
	state.RetrySinceRevision = nil
	advancedRevision := scanValue
	if currentRevision != nil && *currentRevision > advancedRevision {
		advancedRevision = *currentRevision
	}
	state.LastSuccessfulRevision = &advancedRevision
	state.UpdatedAt = n.now().Unix()
	if err := atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600); err != nil {
		n.warnf("write push pending state: %v", err)
		return
	}

	// Helper to deliver Web Push once per message ID and record it in
	// WebPushSeenIDs independently of FCM retry/failure paths.
	dispatchWebPush := func(preloaded map[string]messageMetadata) {
		if len(newForWebPush) == 0 {
			return
		}
		if len(WebRegistry{Config: cfg, Now: n.Clock}.List()) == 0 {
			return
		}
		n.notifyWebPush(ctx, cfg, newForWebPush, preloaded)
		state.WebPushSeenIDs = compactIDs(append(state.WebPushSeenIDs, newForWebPush...), maxSeenIDs, map[string]bool{})
		newForWebPush = nil
	}

	if len(state.PendingDeliveries) == 0 {
		if len(newForWebPush) > 0 && len(WebRegistry{Config: cfg, Now: n.Clock}.List()) > 0 {
			dispatchWebPush(nil)
			state.UpdatedAt = n.now().Unix()
			if err := atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600); err != nil {
				n.warnf("write web push state: %v", err)
			}
		}
		return
	}

	account, accountErr := resolveServiceAccount(cfg, env)
	if accountErr != nil {
		n.warnf("push preparation failed: %v", accountErr)
		dispatchWebPush(nil)
		state.UpdatedAt = n.now().Unix()
		_ = atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600)
		return
	}
	useRelay := account == nil && cfg.PushRelayURL != ""
	if account == nil && !useRelay {
		dispatchWebPush(nil)
		state.UpdatedAt = n.now().Unix()
		_ = atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600)
		return
	}

	messages := make(map[string]messageMetadata, len(state.PendingDeliveries))
	candidates := make([]pendingDelivery, 0, len(state.PendingDeliveries))
	remaining := make([]pendingDelivery, 0, len(state.PendingDeliveries))
	processedIDs := make([]string, 0, len(state.PendingDeliveries))
	for _, delivery := range state.PendingDeliveries {
		id := delivery.MessageID
		if !discoveredSet[id] {
			eligible, err := n.messageEligible(ctx, cfg, id)
			if err != nil {
				n.warnf("push eligibility failed for %s: %v", id, err)
				remaining = append(remaining, delivery)
				continue
			}
			if !eligible {
				continue
			}
		}
		message, found, err := n.metadataForMessage(ctx, id)
		if err != nil {
			n.warnf("push metadata failed for %s: %v", id, err)
			remaining = append(remaining, delivery)
			continue
		}
		if !found {
			continue
		}
		messages[id] = message
		candidates = append(candidates, delivery)
	}
	state.PendingDeliveries = remaining
	if len(candidates) == 0 {
		dispatchWebPush(messages)
		state.SeenMessageIDs = compactIDs(append(state.SeenMessageIDs, processedIDs...), maxSeenIDs, map[string]bool{})
		state.UpdatedAt = n.now().Unix()
		if err := atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600); err != nil {
			n.warnf("write push state: %v", err)
		}
		return
	}

	var accessToken string
	if !useRelay {
		var err error
		accessToken, err = n.accessToken(ctx, account)
		if err != nil {
			dispatchWebPush(messages)
			state.PendingDeliveries = compactDeliveries(append(state.PendingDeliveries, candidates...), seen)
			state.UpdatedAt = n.now().Unix()
			if writeErr := atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600); writeErr != nil {
				n.warnf("write push state: %v", writeErr)
			}
			n.warnf("push preparation failed: %v", err)
			return
		}
	}

	dispatchWebPush(messages)

	stale := map[string]bool{}
	for _, delivery := range candidates {
		retryTokens := make([]string, 0, len(delivery.Tokens))
		for _, token := range delivery.Tokens {
			var tokenStale, tokenRetryable bool
			var err error
			if useRelay {
				_, tokenStale, tokenRetryable, err = n.sendViaRelay(ctx, cfg.PushRelayURL, token, messages[delivery.MessageID])
			} else {
				_, tokenStale, tokenRetryable, err = n.send(ctx, account, accessToken, token, messages[delivery.MessageID])
			}
			if err != nil {
				n.warnf("%v", err)
			}
			if tokenStale {
				stale[token] = true
			}
			if tokenRetryable {
				retryTokens = append(retryTokens, token)
			}
		}
		if len(retryTokens) > 0 {
			state.PendingDeliveries = append(state.PendingDeliveries, pendingDelivery{MessageID: delivery.MessageID, Tokens: retryTokens})
		} else {
			processedIDs = append(processedIDs, delivery.MessageID)
		}
	}
	if err := registry.removeTokens(stale); err != nil {
		n.warnf("remove stale push tokens: %v", err)
	}
	state.SeenMessageIDs = compactIDs(append(state.SeenMessageIDs, processedIDs...), maxSeenIDs, map[string]bool{})
	seen = make(map[string]bool, len(state.SeenMessageIDs))
	for _, id := range state.SeenMessageIDs {
		seen[id] = true
	}
	state.PendingDeliveries = compactDeliveries(state.PendingDeliveries, seen)
	state.UpdatedAt = n.now().Unix()
	if err := atomicfile.WriteJSON(cfg.PushStateFile(), state, 0o600); err != nil {
		n.warnf("write push state: %v", err)
	}
}
