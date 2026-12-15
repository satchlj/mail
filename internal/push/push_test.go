package push

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/config"
)

func pushConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	return &config.Config{
		Instance: "test", StateDir: dir, NotmuchConfig: filepath.Join(dir, "notmuch"),
		Accounts: []*config.Account{{Name: "gmail", Kind: config.KindLieer, Tag: "gmail"}},
	}
}

func TestRegistryDeduplicatesRefreshesAndWritesAtomically(t *testing.T) {
	cfg := pushConfig(t)
	times := []time.Time{time.Unix(1, 0), time.Unix(2, 0), time.Unix(3, 0)}
	registry := Registry{Config: cfg, Now: func() time.Time {
		value := times[0]
		times = times[1:]
		return value
	}}
	if err := registry.Register(strings.Repeat("a", 32), "android"); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(strings.Repeat("b", 32), "android"); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(strings.Repeat("a", 32), "android"); err != nil {
		t.Fatal(err)
	}
	var data deviceFile
	if _, err := readJSON(cfg.PushDevicesFile(), &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Devices) != 2 || data.Devices[0].Token != strings.Repeat("b", 32) || data.Devices[1].UpdatedAt != 3 {
		t.Fatalf("devices = %#v", data.Devices)
	}
	matches, err := filepath.Glob(filepath.Join(cfg.StateDir, ".push-devices.json.*.tmp"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary files = %v err=%v", matches, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "push-devices.lock")); err != nil {
		t.Fatalf("registry lock missing: %v", err)
	}
}

func TestRegistryRegistrationPreservesUnknownEntryShapesAndFields(t *testing.T) {
	cfg := pushConfig(t)
	token := strings.Repeat("a", 32)
	seed := `{"devices":["legacy",[1,2],{"other":{"nested":true}},{"token":"` + token + `","platform":"android","updated_at":1,"extra":{"keep":"yes"}}]}`
	if err := os.WriteFile(cfg.PushDevicesFile(), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (Registry{Config: cfg, Now: func() time.Time { return time.Unix(9, 0) }}).Register(token, "android"); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Devices []json.RawMessage `json:"devices"`
	}
	if _, err := readJSON(cfg.PushDevicesFile(), &got); err != nil {
		t.Fatal(err)
	}
	var legacy string
	var legacyArray []int
	if len(got.Devices) != 4 || json.Unmarshal(got.Devices[0], &legacy) != nil || legacy != "legacy" || json.Unmarshal(got.Devices[1], &legacyArray) != nil || len(legacyArray) != 2 {
		t.Fatalf("entry shapes changed: %s", mustJSON(t, got))
	}
	var updated map[string]any
	if err := json.Unmarshal(got.Devices[3], &updated); err != nil {
		t.Fatal(err)
	}
	extra, _ := updated["extra"].(map[string]any)
	if extra["keep"] != "yes" || updated["updated_at"] != float64(9) || updated["token"] != token {
		t.Fatalf("matching fields not preserved: %#v", updated)
	}
}

func readJSON(path string, target any) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, target)
}

type fakeNotmuch struct {
	mu         sync.Mutex
	calls      []searchCall
	ids        []string
	threads    map[string]string
	headers    map[string]map[string]string
	ineligible map[string]bool
	missing    map[string]bool
	err        error
	showErr    error
}

type searchCall struct {
	query, output, sort string
	limit, offset       int
	exclude             bool
}

func (f *fakeNotmuch) SearchSorted(_ context.Context, query string, limit, offset int, output, sort string, exclude bool) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, searchCall{query: query, output: output, sort: sort, limit: limit, offset: offset, exclude: exclude})
	if f.err != nil {
		return nil, f.err
	}
	if output == "messages" {
		if strings.HasPrefix(query, `(id:"`) {
			// The discovery confirmation: an id-scoped inbox query over one page.
			matched := []string{}
			for _, part := range strings.Split(strings.SplitN(query, ") and ", 2)[0], `id:"`)[1:] {
				id := strings.SplitN(part, `"`, 2)[0]
				if f.headers[id] != nil && !f.ineligible[id] {
					matched = append(matched, id)
				}
			}
			return json.Marshal(matched)
		}
		if strings.HasPrefix(query, `id:"`) {
			id := strings.TrimSuffix(strings.TrimPrefix(strings.SplitN(query, " and ", 2)[0], `id:"`), `"`)
			if f.headers[id] != nil && !f.ineligible[id] {
				return json.Marshal([]string{id})
			}
			return []byte(`[]`), nil
		}
		if offset >= len(f.ids) {
			return []byte(`[]`), nil
		}
		end := min(offset+limit, len(f.ids))
		return json.Marshal(f.ids[offset:end])
	}
	id := strings.TrimSuffix(strings.TrimPrefix(query, `id:"`), `"`)
	thread := f.threads[id]
	if thread == "" {
		return []byte(`[]`), nil
	}
	return json.Marshal([]string{thread})
}

func (f *fakeNotmuch) ShowMessage(_ context.Context, id string, _ bool) (json.RawMessage, error) {
	if f.showErr != nil {
		return nil, f.showErr
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.missing[id] {
		return []byte(`[]`), nil
	}
	headers := f.headers[id]
	return json.Marshal([]any{[]any{[]any{map[string]any{"id": id, "headers": headers}, []any{}}}})
}

func TestDiscoveryDropsHitsTheIDScopedInboxQueryRejects(t *testing.T) {
	cfg := pushConfig(t)
	// The range query returns both, as Xapian 2.0-2.1 can for a message an
	// AND_NOT in the predicate excludes (here: one the screener junked).
	fake := &fakeNotmuch{
		ids:        []string{"screened", "kept"},
		headers:    map[string]map[string]string{"screened": {}, "kept": {}},
		ineligible: map[string]bool{"screened": true},
	}
	notifier := &Notifier{Notmuch: fake}
	ids, err := notifier.changedMessageIDs(context.Background(), cfg, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "kept" {
		t.Fatalf("discovered %q; a hit the id-scoped inbox query rejects must not be announced", ids)
	}
}

func TestDiscoveryWithNoHitsRunsOneQuery(t *testing.T) {
	cfg := pushConfig(t)
	fake := &fakeNotmuch{headers: map[string]map[string]string{}}
	notifier := &Notifier{Notmuch: fake}
	if _, err := notifier.changedMessageIDs(context.Background(), cfg, 10); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("calls = %#v; an idle pass must cost exactly the discovery query", fake.calls)
	}
}

func TestNewMessageMetadataPagesPastFifty(t *testing.T) {
	cfg := pushConfig(t)
	fake := &fakeNotmuch{threads: map[string]string{}, headers: map[string]map[string]string{}}
	for i := 0; i < 51; i++ {
		id := fmt.Sprintf("message-%02d", i)
		fake.ids = append(fake.ids, id)
		fake.threads[id] = fmt.Sprintf("thread-%02d", i)
		fake.headers[id] = map[string]string{"From": "Sender <sender@example.com>", "Subject": id}
	}
	fake.ids = append(fake.ids, "message-25")
	notifier := &Notifier{Notmuch: fake}
	messages, err := notifier.newMessageMetadata(context.Background(), cfg, 10, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 51 || messages[50].MessageID != "message-50" {
		t.Fatalf("messages=%d last=%#v", len(messages), messages[len(messages)-1])
	}
	var pages []searchCall
	for _, call := range fake.calls {
		if call.output == "messages" && strings.HasPrefix(call.query, "lastmod:") {
			pages = append(pages, call)
		}
	}
	if len(pages) != 2 || pages[0].offset != 0 || pages[1].offset != 50 || pages[0].limit != 50 || pages[1].limit != 50 {
		t.Fatalf("pages=%#v", pages)
	}
}

type rewriteClient struct {
	base   *url.URL
	client *http.Client
}

func (c rewriteClient) Do(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if req.URL.Host == "fcm.googleapis.com" {
		clone.URL.Scheme = c.base.Scheme
		clone.URL.Host = c.base.Host
	}
	return c.client.Do(clone)
}

func privateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func writeCredentials(t *testing.T, cfg *config.Config, tokenURI string) string {
	t.Helper()
	path := filepath.Join(cfg.StateDir, "firebase.json")
	data, err := json.Marshal(serviceAccount{
		ClientEmail: "push@test.invalid", PrivateKey: privateKeyPEM(t),
		TokenURI: tokenURI, ProjectID: "project-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStaleRemovalPreservesUnknownRegistryRecords(t *testing.T) {
	cfg := pushConfig(t)
	if err := os.WriteFile(cfg.PushDevicesFile(), []byte(`{"devices":["legacy",{"token":"stale","platform":"android"},{"other":1}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (Registry{Config: cfg}).removeTokens(map[string]bool{"stale": true}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Devices []json.RawMessage `json:"devices"`
	}
	if _, err := readJSON(cfg.PushDevicesFile(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Devices) != 2 || string(got.Devices[0]) != `"legacy"` {
		t.Fatalf("devices=%s", mustJSON(t, got))
	}
}

func TestNotifierOAuthFCMFanoutStateStaleRemovalAndPayload(t *testing.T) {
	cfg := pushConfig(t)
	clock := func() time.Time { return time.Unix(1_700_000_000, 0) }
	registry := Registry{Config: cfg, Now: clock}
	good, stale := strings.Repeat("g", 32), strings.Repeat("s", 32)
	if err := registry.Register(good, "android"); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(stale, "android"); err != nil {
		t.Fatal(err)
	}

	var assertions []string
	var fcmPayloads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			assertion := r.Form.Get("assertion")
			assertions = append(assertions, assertion)
			parts := strings.Split(assertion, ".")
			if len(parts) != 3 {
				t.Errorf("JWT parts = %d", len(parts))
			} else {
				claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
				if !strings.Contains(string(claims), `"scope":"`+fcmScope+`"`) || !strings.Contains(string(claims), `"exp":1700003600`) {
					t.Errorf("JWT claims = %s", claims)
				}
				var credentials serviceAccount
				credentialData, _ := os.ReadFile(cfg.FirebaseCredentials)
				_ = json.Unmarshal(credentialData, &credentials)
				key, keyErr := parsePrivateKey(credentials.PrivateKey)
				signature, signatureErr := base64.RawURLEncoding.DecodeString(parts[2])
				digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
				if keyErr != nil || signatureErr != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature) != nil {
					t.Errorf("JWT does not have a valid RSA PKCS#1 v1.5 signature")
				}
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"access_token":"oauth-token"}`)
		case strings.HasPrefix(r.URL.Path, "/v1/projects/project-test/messages:send"):
			if r.Header.Get("Authorization") != "Bearer oauth-token" {
				t.Errorf("authorization = %q", r.Header.Get("Authorization"))
			}
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			fcmPayloads = append(fcmPayloads, payload)
			message := payload["message"].(map[string]any)
			if message["token"] == stale {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"error":{"status":"NOT_FOUND","message":"gone","details":[{"errorCode":"UNREGISTERED"}]}}`)
				return
			}
			io.WriteString(w, `{"name":"sent"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg.FirebaseCredentials = writeCredentials(t, cfg, server.URL+"/token")

	seen := make([]string, 1000)
	for i := range seen {
		seen[i] = "old-" + strings.Repeat("x", 4) + string(rune('a'+i%26)) + strings.Repeat("z", i/26)
	}
	if err := os.WriteFile(cfg.PushStateFile(), mustJSON(t, pushState{SeenMessageIDs: seen}), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &fakeNotmuch{
		ids: []string{"message-1"}, threads: map[string]string{"message-1": "thread-1"},
		headers: map[string]map[string]string{"message-1": {"From": "Alice <alice@example.com>", "Subject": strings.Repeat("S", 300)}},
	}
	base, _ := url.Parse(server.URL)
	var logs strings.Builder
	notifier := &Notifier{HTTP: rewriteClient{base: base, client: server.Client()}, Clock: clock, Notmuch: fake, Logger: log.New(&logs, "", 0)}
	revision := 10
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &revision, nil); err != nil {
		t.Fatal(err)
	}
	if len(assertions) != 1 || len(fcmPayloads) != 2 {
		t.Fatalf("oauth=%d fcm=%d", len(assertions), len(fcmPayloads))
	}
	if len(fake.calls) < 2 || fake.calls[0].sort != "oldest-first" || fake.calls[0].limit != 50 || !fake.calls[0].exclude || !strings.Contains(fake.calls[0].query, "lastmod:11.. and tag:unread") {
		t.Fatalf("notmuch calls = %#v", fake.calls)
	}
	// Discovery hits are confirmed without the revision range, which Xapian
	// 2.0-2.1 can mismatch against the predicate's AND_NOTs.
	if confirm := fake.calls[1]; !confirm.exclude || !strings.HasPrefix(confirm.query, `(id:"message-1")`) || strings.Contains(confirm.query, "lastmod:") {
		t.Fatalf("discovery confirmation = %#v", confirm)
	}
	message := fcmPayloads[0]["message"].(map[string]any)
	notification := message["notification"].(map[string]any)
	if notification["title"] != "Alice" || len([]rune(notification["body"].(string))) != 240 {
		t.Fatalf("notification = %#v", notification)
	}
	data := message["data"].(map[string]any)
	android := message["android"].(map[string]any)
	androidNotification := android["notification"].(map[string]any)
	if data["thread_id"] != "thread-1" || data["message_id"] != "message-1" || android["priority"] != "high" || android["collapse_key"] != "thread-thread-1" || androidNotification["tag"] != "thread-thread-1" || androidNotification["channel_id"] != "mail" {
		t.Fatalf("message payload = %#v", message)
	}
	var devices deviceFile
	_, _ = readJSON(cfg.PushDevicesFile(), &devices)
	if len(devices.Devices) != 1 || devices.Devices[0].Token != good {
		t.Fatalf("devices = %#v", devices.Devices)
	}
	var state pushState
	_, _ = readJSON(cfg.PushStateFile(), &state)
	if len(state.SeenMessageIDs) != 1000 || state.SeenMessageIDs[len(state.SeenMessageIDs)-1] != "message-1" || state.UpdatedAt != clock().Unix() {
		t.Fatalf("state length=%d last=%q updated=%d", len(state.SeenMessageIDs), state.SeenMessageIDs[len(state.SeenMessageIDs)-1], state.UpdatedAt)
	}
	if !strings.Contains(logs.String(), "FCM send failed (404)") {
		t.Fatalf("logs = %q", logs.String())
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCredentialsEnvironmentWinsAndFailuresAreBestEffort(t *testing.T) {
	cfg := pushConfig(t)
	cfg.FirebaseCredentials = filepath.Join(cfg.StateDir, "missing-config.json")
	envPath := filepath.Join(cfg.StateDir, "env.json")
	if err := os.WriteFile(envPath, mustJSON(t, serviceAccount{ClientEmail: "x", PrivateKey: "bad", TokenURI: fcmAudience, ProjectID: "p"}), 0o600); err != nil {
		t.Fatal(err)
	}
	account, err := resolveServiceAccount(cfg, []string{"GOOGLE_APPLICATION_CREDENTIALS=" + envPath})
	if err != nil || account.ProjectID != "p" {
		t.Fatalf("account=%#v err=%v", account, err)
	}
	if err := (Registry{Config: cfg}).Register(strings.Repeat("t", 32), "android"); err != nil {
		t.Fatal(err)
	}
	fake := &fakeNotmuch{ids: []string{"m"}, threads: map[string]string{"m": "t"}, headers: map[string]map[string]string{"m": {"From": "a@example.com"}}}
	var logs strings.Builder
	notifier := &Notifier{Notmuch: fake, Logger: log.New(&logs, "", 0)}
	revision := 1
	if err := notifier.NotifyNewMessages(context.Background(), cfg, []string{"GOOGLE_APPLICATION_CREDENTIALS=" + envPath}, &revision, nil); err != nil {
		t.Fatalf("best-effort notify returned %v", err)
	}
	if !strings.Contains(logs.String(), "private key") {
		t.Fatalf("logs = %q", logs.String())
	}
	var state pushState
	if _, err := readJSON(cfg.PushStateFile(), &state); err != nil {
		t.Fatalf("retry state should be persisted: %v", err)
	}
	if state.RetrySinceRevision != nil || len(state.SeenMessageIDs) != 0 || len(state.PendingMessageIDs) != 0 || len(state.PendingDeliveries) != 1 || state.PendingDeliveries[0].MessageID != "m" {
		t.Fatalf("pending state = %#v", state)
	}
}

func TestPushStateBackwardCompatibleAndPendingQueueBounded(t *testing.T) {
	cfg := pushConfig(t)
	retry := 7
	if err := os.WriteFile(cfg.PushStateFile(), mustJSON(t, struct {
		SeenMessageIDs     []string `json:"seen_message_ids"`
		RetrySinceRevision *int     `json:"retry_since_revision,omitempty"`
	}{SeenMessageIDs: []string{"seen"}, RetrySinceRevision: &retry}), 0o644); err != nil {
		t.Fatal(err)
	}
	state := readState(cfg.PushStateFile())
	if len(state.SeenMessageIDs) != 1 || state.SeenMessageIDs[0] != "seen" || state.RetrySinceRevision == nil || *state.RetrySinceRevision != retry || state.PendingMessageIDs != nil {
		t.Fatalf("legacy state = %#v", state)
	}
	ids := make([]string, maxPendingIDs+5)
	for i := range ids {
		ids[i] = fmt.Sprintf("message-%04d", i)
	}
	ids = append(ids, "message-0005", "message-1004")
	bounded := compactIDs(ids, maxPendingIDs, map[string]bool{"message-0006": true})
	if len(bounded) != maxPendingIDs || bounded[len(bounded)-1] != "message-1004" {
		t.Fatalf("bounded queue length=%d last=%q", len(bounded), bounded[len(bounded)-1])
	}
	seen := map[string]bool{}
	for _, id := range bounded {
		if seen[id] || id == "message-0006" {
			t.Fatalf("bounded queue contains duplicate/excluded ID %q", id)
		}
		seen[id] = true
	}
	deliveries := make([]pendingDelivery, maxPendingIDs+1)
	manyTokens := make([]string, maxPendingTokensPerMessage+1)
	for i := range manyTokens {
		manyTokens[i] = fmt.Sprintf("token-%03d", i)
	}
	for i := range deliveries {
		deliveries[i] = pendingDelivery{MessageID: fmt.Sprintf("delivery-%04d", i), Tokens: manyTokens}
	}
	boundedDeliveries := compactDeliveries(deliveries, map[string]bool{})
	if len(boundedDeliveries) != maxPendingIDs || len(boundedDeliveries[0].Tokens) != maxPendingTokensPerMessage || boundedDeliveries[0].MessageID != "delivery-0001" {
		t.Fatalf("bounded deliveries first=%#v length=%d", boundedDeliveries[0], len(boundedDeliveries))
	}
}

func TestPendingPermanentIneligibleOrMissingIsRemoved(t *testing.T) {
	for _, test := range []struct {
		name       string
		ineligible bool
		missing    bool
	}{
		{name: "ineligible", ineligible: true},
		{name: "missing", missing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := pushConfig(t)
			if err := (Registry{Config: cfg}).Register(strings.Repeat("t", 32), "android"); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.NotFoundHandler())
			defer server.Close()
			cfg.FirebaseCredentials = writeCredentials(t, cfg, server.URL+"/token")
			if err := os.WriteFile(cfg.PushStateFile(), mustJSON(t, pushState{PendingMessageIDs: []string{"old-message"}}), 0o644); err != nil {
				t.Fatal(err)
			}
			fake := &fakeNotmuch{
				headers:    map[string]map[string]string{"old-message": {"From": "sender@example.com"}},
				threads:    map[string]string{"old-message": "thread-1"},
				ineligible: map[string]bool{"old-message": test.ineligible},
				missing:    map[string]bool{"old-message": test.missing},
			}
			revision := 20
			notifier := &Notifier{Notmuch: fake, Logger: log.New(io.Discard, "", 0)}
			if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &revision, nil); err != nil {
				t.Fatal(err)
			}
			state := readState(cfg.PushStateFile())
			if len(state.PendingMessageIDs) != 0 || len(state.SeenMessageIDs) != 0 {
				t.Fatalf("state = %#v", state)
			}
		})
	}
}

func TestTransientPushFailuresRetryFromEarlierRevision(t *testing.T) {
	for _, stage := range []string{"metadata", "oauth", "fcm"} {
		t.Run(stage, func(t *testing.T) {
			cfg := pushConfig(t)
			if err := (Registry{Config: cfg}).Register(strings.Repeat("t", 32), "android"); err != nil {
				t.Fatal(err)
			}
			failing := true
			var sentIDs []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/token":
					if stage == "oauth" && failing {
						http.Error(w, "temporary oauth failure", http.StatusServiceUnavailable)
						return
					}
					io.WriteString(w, `{"access_token":"oauth-token"}`)
				case strings.HasPrefix(r.URL.Path, "/v1/projects/project-test/messages:send"):
					var payload struct {
						Message struct {
							Data map[string]string `json:"data"`
						} `json:"message"`
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					if stage == "fcm" && failing {
						http.Error(w, "temporary FCM failure", http.StatusServiceUnavailable)
						return
					}
					sentIDs = append(sentIDs, payload.Message.Data["message_id"])
					io.WriteString(w, `{"name":"sent"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			cfg.FirebaseCredentials = writeCredentials(t, cfg, server.URL+"/token")
			fake := &fakeNotmuch{
				ids: []string{"old-message"}, threads: map[string]string{"old-message": "thread-1"},
				headers: map[string]map[string]string{"old-message": {"From": "sender@example.com", "Subject": "Retry me"}},
			}
			if stage == "metadata" {
				fake.showErr = errors.New("temporary metadata failure")
			}
			base, _ := url.Parse(server.URL)
			notifier := &Notifier{HTTP: rewriteClient{base: base, client: server.Client()}, Notmuch: fake, Logger: log.New(io.Discard, "", 0)}

			firstRevision := 10
			if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &firstRevision, nil); err != nil {
				t.Fatal(err)
			}
			var state pushState
			if _, err := readJSON(cfg.PushStateFile(), &state); err != nil {
				t.Fatal(err)
			}
			if state.RetrySinceRevision != nil || len(state.SeenMessageIDs) != 0 || len(state.PendingMessageIDs) != 0 || len(state.PendingDeliveries) != 1 || state.PendingDeliveries[0].MessageID != "old-message" {
				t.Fatalf("failed-run state = %#v", state)
			}

			failing = false
			fake.showErr = nil
			fake.ids = nil
			fake.calls = nil
			newerRevision := 20
			if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &newerRevision, nil); err != nil {
				t.Fatal(err)
			}
			if len(fake.calls) < 2 || !strings.Contains(fake.calls[0].query, "lastmod:21..") || !strings.Contains(fake.calls[1].query, `id:"old-message"`) {
				t.Fatalf("pending retry did not scan the new revision then retry the old ID: %#v", fake.calls)
			}
			// Both the preset scan and the retry eligibility check must apply
			// notmuch exclusions so messages later marked spam/deleted are not
			// announced on retry.
			if !fake.calls[0].exclude || !fake.calls[1].exclude {
				t.Fatalf("exclusion flags = %#v", fake.calls[:2])
			}
			state = pushState{}
			if _, err := readJSON(cfg.PushStateFile(), &state); err != nil {
				t.Fatal(err)
			}
			if state.RetrySinceRevision != nil || len(state.PendingMessageIDs) != 0 || len(state.PendingDeliveries) != 0 || len(state.SeenMessageIDs) != 1 || state.SeenMessageIDs[0] != "old-message" {
				t.Fatalf("successful retry state = %#v", state)
			}
			if len(sentIDs) != 1 || sentIDs[0] != "old-message" {
				t.Fatalf("sent IDs = %#v", sentIDs)
			}
		})
	}
}

func TestPartialFanoutRetriesOnlyFailedToken(t *testing.T) {
	cfg := pushConfig(t)
	tokenA, tokenB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	registry := Registry{Config: cfg}
	if err := registry.Register(tokenA, "android"); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(tokenB, "android"); err != nil {
		t.Fatal(err)
	}
	attempts := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			io.WriteString(w, `{"access_token":"oauth-token"}`)
		case strings.HasPrefix(r.URL.Path, "/v1/projects/project-test/messages:send"):
			var payload struct {
				Message struct {
					Token string `json:"token"`
				} `json:"message"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			attempts[payload.Message.Token]++
			if payload.Message.Token == tokenB && attempts[tokenB] == 1 {
				http.Error(w, "temporary", http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"name":"sent"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg.FirebaseCredentials = writeCredentials(t, cfg, server.URL+"/token")
	fake := &fakeNotmuch{
		ids: []string{"message-1"}, threads: map[string]string{"message-1": "thread-1"},
		headers: map[string]map[string]string{"message-1": {"From": "sender@example.com", "Subject": "hello"}},
	}
	base, _ := url.Parse(server.URL)
	notifier := &Notifier{HTTP: rewriteClient{base: base, client: server.Client()}, Notmuch: fake, Logger: log.New(io.Discard, "", 0)}
	firstRevision := 10
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &firstRevision, nil); err != nil {
		t.Fatal(err)
	}
	state := readState(cfg.PushStateFile())
	if len(state.PendingDeliveries) != 1 || state.PendingDeliveries[0].MessageID != "message-1" || !reflect.DeepEqual(state.PendingDeliveries[0].Tokens, []string{tokenB}) || len(state.SeenMessageIDs) != 0 {
		t.Fatalf("partial state = %#v", state)
	}

	fake.ids = nil
	fake.calls = nil
	newerRevision := 20
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &newerRevision, nil); err != nil {
		t.Fatal(err)
	}
	if attempts[tokenA] != 1 || attempts[tokenB] != 2 {
		t.Fatalf("attempts = %#v", attempts)
	}
	state = readState(cfg.PushStateFile())
	if len(state.PendingDeliveries) != 0 || len(state.SeenMessageIDs) != 1 || state.SeenMessageIDs[0] != "message-1" {
		t.Fatalf("completed state = %#v", state)
	}
}

func TestMissingPreSyncRevisionUsesPersistedBaselineAndBootstrapsSafely(t *testing.T) {
	cfg := pushConfig(t)
	token := strings.Repeat("t", 32)
	if err := (Registry{Config: cfg}).Register(token, "android"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"oauth-token"}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/projects/project-test/messages:send") {
			io.WriteString(w, `{"name":"sent"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	cfg.FirebaseCredentials = writeCredentials(t, cfg, server.URL+"/token")
	fake := &fakeNotmuch{threads: map[string]string{}, headers: map[string]map[string]string{}}
	base, _ := url.Parse(server.URL)
	notifier := &Notifier{HTTP: rewriteClient{base: base, client: server.Client()}, Notmuch: fake, Logger: log.New(io.Discard, "", 0)}

	bootstrapRevision := 10
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, nil, &bootstrapRevision); err != nil {
		t.Fatal(err)
	}
	state := readState(cfg.PushStateFile())
	if state.LastSuccessfulRevision == nil || *state.LastSuccessfulRevision != 10 || len(fake.calls) != 0 {
		t.Fatalf("bootstrap state=%#v calls=%#v", state, fake.calls)
	}

	fake.ids = []string{"new-message"}
	fake.threads["new-message"] = "thread-new"
	fake.headers["new-message"] = map[string]string{"From": "sender@example.com", "Subject": "new"}
	newerRevision := 20
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, nil, &newerRevision); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) == 0 || !strings.Contains(fake.calls[0].query, "lastmod:11..") {
		t.Fatalf("calls = %#v", fake.calls)
	}
	state = readState(cfg.PushStateFile())
	if state.LastSuccessfulRevision == nil || *state.LastSuccessfulRevision != 20 || len(state.SeenMessageIDs) != 1 || state.SeenMessageIDs[0] != "new-message" {
		t.Fatalf("resumed state = %#v", state)
	}
}

func TestFCMErrorClassificationAndTokenRemovalEvidence(t *testing.T) {
	tests := []struct {
		name      string
		code      int
		body      string
		stale     bool
		retryable bool
	}{
		{name: "unauthorized", code: http.StatusUnauthorized, body: `{"error":{"status":"UNAUTHENTICATED","message":"expired auth"}}`, retryable: true},
		{name: "forbidden", code: http.StatusForbidden, body: `{"error":{"status":"PERMISSION_DENIED","message":"auth denied"}}`, retryable: true},
		{name: "project not found", code: http.StatusNotFound, body: `{"error":{"status":"NOT_FOUND","message":"project missing"}}`, retryable: true},
		{name: "unregistered detail", code: http.StatusNotFound, body: `{"error":{"status":"NOT_FOUND","message":"gone","details":[{"errorCode":"UNREGISTERED"}]}}`, stale: true},
		{name: "legacy unregistered text", code: http.StatusBadRequest, body: `{"error":{"message":"registration-token-not-registered"}}`, stale: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.code)
				io.WriteString(w, test.body)
			}))
			defer server.Close()
			base, _ := url.Parse(server.URL)
			notifier := &Notifier{HTTP: rewriteClient{base: base, client: server.Client()}}
			_, stale, retryable, err := notifier.send(context.Background(), &serviceAccount{ProjectID: "project-test"}, "access", "valid-token", messageMetadata{MessageID: "m"})
			if err == nil || stale != test.stale || retryable != test.retryable {
				t.Fatalf("stale=%v retryable=%v err=%v", stale, retryable, err)
			}
		})
	}
}

func TestArbitraryFCMNotFoundKeepsTokenAndPendingDelivery(t *testing.T) {
	cfg := pushConfig(t)
	token := strings.Repeat("v", 32)
	if err := (Registry{Config: cfg}).Register(token, "android"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"oauth-token"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":{"status":"NOT_FOUND","message":"project endpoint missing"}}`)
	}))
	defer server.Close()
	cfg.FirebaseCredentials = writeCredentials(t, cfg, server.URL+"/token")
	fake := &fakeNotmuch{
		ids: []string{"message-404"}, threads: map[string]string{"message-404": "thread-404"},
		headers: map[string]map[string]string{"message-404": {"From": "sender@example.com"}},
	}
	base, _ := url.Parse(server.URL)
	notifier := &Notifier{HTTP: rewriteClient{base: base, client: server.Client()}, Notmuch: fake, Logger: log.New(io.Discard, "", 0)}
	revision := 10
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &revision, nil); err != nil {
		t.Fatal(err)
	}
	devices := readDevices(cfg.PushDevicesFile())
	state := readState(cfg.PushStateFile())
	if len(devices.Devices) != 1 || devices.Devices[0].Token != token {
		t.Fatalf("valid token was removed: %#v", devices.Devices)
	}
	if len(state.PendingDeliveries) != 1 || !reflect.DeepEqual(state.PendingDeliveries[0].Tokens, []string{token}) {
		t.Fatalf("404 delivery was not retained: %#v", state)
	}
}
