// Package mailapi implements the production unified-mail HTTP API.
package mailapi

import (
	"bytes"
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	htmlstd "html"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/contacts"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/push"
	"github.com/satchlj/mail/internal/queries"
)

type Mode string

const (
	ModeNormal         Mode = "normal"
	ModeShadowReadonly Mode = "shadow-readonly"
)

type DeviceRegistry interface {
	Register(token, platform string) error
}

type Options struct {
	SyncBinary       string
	SyncConfigPath   string
	SyncTimeout      time.Duration
	SyncBusyTimeout  time.Duration
	MutationTimeout  time.Duration
	LockPollInterval time.Duration
	SendTimeout      time.Duration
	SyncDebounce     time.Duration
	SyncRetryDelay   time.Duration
	SyncRetryTimeout time.Duration
	Now              func() time.Time
	PushRegistry     DeviceRegistry
	ContactsHelper   string
	Contacts         *contacts.Service
	// PDFBrowser is the Chrome/Chromium executable for PDF exports. Empty
	// discovers one on each request (see findPDFBrowser).
	PDFBrowser string
}

type Server struct {
	revisions revisionHub // shared watcher behind GET /api/events

	Config         *config.Config
	Notmuch        *notmuch.Client
	WebRoot        string
	Mode           Mode
	SyncBinary     string
	SyncConfigPath string
	presets        queries.Presets
	inboxPredicate string

	revCacheMu      sync.Mutex
	revCacheMtime   time.Time
	revCacheSize    int64
	revCacheIno     uint64
	revCacheVal     notmuch.Revision
	revCacheChecked time.Time
	revCacheValid   bool

	countMu          sync.Mutex
	countRevision    int
	countRevisionSet bool
	counts           map[string]int

	snippetMu       sync.Mutex
	snippets        map[snippetKey]*list.Element
	snippetList     *list.List
	snippetInFlight map[snippetKey]chan struct{}

	reindexMu  sync.Mutex
	reindexGen uint64

	snoozeCacheMu    sync.Mutex
	snoozeCacheMtime time.Time
	snoozeCacheSize  int64
	snoozeCacheExist bool
	snoozeCacheValid bool
	snoozeCacheData  map[string]int64

	settingsMu       sync.RWMutex
	mutationMu       sync.Mutex
	syncTimeout      time.Duration
	syncBusyTimeout  time.Duration
	mutationTimeout  time.Duration
	lockPollInterval time.Duration
	sendTimeout      time.Duration
	syncDebounce     time.Duration
	syncRetryDelay   time.Duration
	syncRetryTimeout time.Duration
	now              func() time.Time
	pushRegistry     DeviceRegistry
	contacts         *contacts.Service
	// startDetached runs one mail-sync to completion and reports its exit code.
	// It is the test seam for every sync the API starts on its own behalf.
	startDetached func([]string) (int, error)
	// unsubscribeClient makes one-click unsubscribe requests. Nil builds the
	// guarded production client; tests substitute one that trusts their server.
	unsubscribeClient *http.Client
	// PDFBrowser is the browser PDF exports print with; empty discovers one.
	PDFBrowser string
	// exportDialControl replaces the public-address guard for export image
	// fetches. Only tests set it, to reach an httptest server on loopback.
	exportDialControl dialControl

	dirtyMu     sync.Mutex
	dirty       map[string]bool
	dirtyTimer  *time.Timer
	syncRunning bool
	syncing     sync.WaitGroup
	sseStopped  chan struct{}
	sseStopOnce sync.Once
	stopped     chan struct{}
	stopOnce    sync.Once
	gmailOAuth  *gmailOAuthManager
}

type snippetKey struct {
	ID    string
	Stamp int64
}

type snippetEntry struct {
	key   snippetKey
	value string
}

func New(cfg *config.Config, nm *notmuch.Client, webRoot string, mode Mode, option ...Options) (*Server, error) {
	if cfg == nil || nm == nil {
		return nil, fmt.Errorf("config and notmuch client are required")
	}
	if mode != "" && mode != ModeNormal && mode != ModeShadowReadonly {
		return nil, fmt.Errorf("invalid mode %q", mode)
	}
	if mode == "" {
		mode = ModeNormal
	}
	var opts Options
	if len(option) > 1 {
		return nil, fmt.Errorf("at most one mailapi.Options value is allowed")
	}
	if len(option) == 1 {
		opts = option[0]
	}
	if opts.SyncBinary == "" {
		opts.SyncBinary = defaultSyncBinary()
	}
	if opts.SyncConfigPath == "" {
		opts.SyncConfigPath = os.Getenv(config.EnvConfig)
	}
	if opts.SyncTimeout <= 0 {
		opts.SyncTimeout = 150 * time.Second
	}
	if opts.SyncBusyTimeout <= 0 {
		opts.SyncBusyTimeout = 60 * time.Second
	}
	if opts.MutationTimeout <= 0 {
		// Ordinary all-account syncs can exceed ten seconds. Mutations are
		// optimistic in the client, so wait through the normal sync-busy window
		// rather than rejecting a safe action and asking the user to repeat it.
		opts.MutationTimeout = 60 * time.Second
	}
	if opts.LockPollInterval <= 0 {
		opts.LockPollInterval = 50 * time.Millisecond
	}
	if opts.SendTimeout <= 0 {
		opts.SendTimeout = 120 * time.Second
	}
	if opts.SyncDebounce <= 0 {
		// Long enough to collapse a burst of swipes into one run, short enough
		// that a single action still reaches the server while the user waits.
		opts.SyncDebounce = 5 * time.Second
	}
	if opts.SyncRetryDelay <= 0 {
		opts.SyncRetryDelay = 2 * time.Second
	}
	if opts.SyncRetryTimeout <= 0 {
		// A periodic run is seconds, so a minute and a half of contention means
		// something is wedged and the next mutation's sync can carry the work.
		opts.SyncRetryTimeout = 90 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.PushRegistry == nil {
		opts.PushRegistry = push.Registry{Config: cfg, Now: opts.Now}
	}
	if opts.Contacts == nil {
		opts.Contacts = contacts.New(cfg, nm, opts.ContactsHelper)
	}
	cfg.ApplyOverlay(cfg.LoadOverlay())
	return &Server{
		Config: cfg, Notmuch: nm, WebRoot: webRoot, Mode: mode,
		SyncBinary: opts.SyncBinary, SyncConfigPath: opts.SyncConfigPath,
		presets: queries.Build(cfg), inboxPredicate: queries.InboxPredicate(cfg),
		counts: map[string]int{},
		snippets:        map[snippetKey]*list.Element{},
		snippetList:     list.New(),
		snippetInFlight: map[snippetKey]chan struct{}{},
		syncTimeout:     opts.SyncTimeout, syncBusyTimeout: opts.SyncBusyTimeout,
		mutationTimeout: opts.MutationTimeout, lockPollInterval: opts.LockPollInterval,
		sendTimeout: opts.SendTimeout, now: opts.Now, pushRegistry: opts.PushRegistry, contacts: opts.Contacts,
		syncDebounce: opts.SyncDebounce, syncRetryDelay: opts.SyncRetryDelay, syncRetryTimeout: opts.SyncRetryTimeout,
		dirty: map[string]bool{}, sseStopped: make(chan struct{}), stopped: make(chan struct{}), PDFBrowser: opts.PDFBrowser,
		gmailOAuth: newGmailOAuthManager(),
	}, nil
}

func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	// Do not trust client-supplied forwarding headers or overwrite RemoteAddr.
	r.Use(chimw.RequestID, chimw.ClientIPFromRemoteAddr, chimw.Recoverer)
	// Inside Recoverer so a panic unwinds through the timing record first, and
	// outside the response-rewriting middleware so it sees the final status.
	r.Use(requestTiming, s.shadowGuard, s.cors, defaultBodyLimit(1<<20), gzipAtLeast(500))
	r.Post("/android/oauth/callback", s.oauthCallback)
	r.Get("/android/oauth/complete", s.oauthComplete)
	r.Route("/api", func(r chi.Router) {
		r.Get("/health", s.health)
		r.Get("/config", s.getConfig)
		r.Get("/settings", s.getSettings)
		r.Put("/settings", s.putSettings)
		r.Put("/push/devices", s.putPushDevice)
		r.Get("/push/web/vapid-key", s.getVAPIDKey)
		r.Put("/push/web/subscriptions", s.putWebPushSubscription)
		r.Delete("/push/web/subscriptions", s.deleteWebPushSubscription)
		r.Get("/oauth/gmail/status", s.gmailOAuthStatus)
		r.Put("/oauth/gmail/client", s.putGmailOAuthClient)
		r.Post("/oauth/gmail/start", s.gmailOAuthStart)
		r.Get("/oauth/gmail/callback", s.gmailOAuthCallback)
		r.Get("/contacts/status", s.contactsStatus)
		r.Get("/contacts/suggest", s.contactsSuggest)
		r.Get("/contacts/is-saved", s.contactsIsSaved)
		r.Post("/contacts", s.contactsAdd)
		r.Get("/queries", s.getQueries)
		r.Get("/revision", s.revision)
		r.Get("/events", s.events)
		r.Get("/changes", s.changes)
		r.Get("/search", s.search)
		r.Get("/count", s.count)
		r.Get("/snippets", s.snippetBatch)
		r.Get("/thread/{threadID}", s.thread)
		r.Get("/thread/{threadID}/export", s.exportThread)
		r.Get("/message/{messageID}", s.message)
		r.Get("/message/{messageID}/export", s.exportMessage)
		r.Get("/message/{messageID}/part/{part}", s.part)
		r.Post("/tag", s.tag)
		r.Post("/sync", s.forceSync)
		r.Post("/archive", s.archive)
		r.Post("/unarchive", s.unarchive)
		r.Post("/trash", s.trash)
		r.Post("/spam", s.spam)
		r.Post("/notspam", s.notSpam)
		r.Post("/snooze", s.snoozeMail)
		r.Get("/blocklist", s.getBlocklist)
		r.Post("/blocklist", s.addBlocklist)
		r.Delete("/blocklist", s.removeBlocklist)
		r.Post("/unsubscribe", s.unsubscribe)
		r.Post("/send", s.send)
		r.Post("/draft", s.saveDraft)
		r.Delete("/draft/*", s.deleteDraft)
	})
	r.NotFound(s.notFound)
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		jsonError(w, http.StatusMethodNotAllowed, "Method Not Allowed")
	})
	return r
}

func jsonResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, status int, detail string) {
	jsonResponse(w, status, map[string]any{"detail": detail})
}

func validationError(w http.ResponseWriter, loc, key, typ, msg string, input any, contexts ...map[string]any) {
	detail := map[string]any{"type": typ, "loc": []string{loc, key}, "msg": msg, "input": input}
	if len(contexts) > 0 && contexts[0] != nil {
		detail["ctx"] = contexts[0]
	}
	jsonResponse(w, 422, map[string]any{"detail": []any{detail}})
}

func requiredQuery(w http.ResponseWriter, r *http.Request, key string) (string, bool) {
	v, ok := r.URL.Query()[key]
	if !ok || len(v) == 0 {
		validationError(w, "query", key, "missing", "Field required", nil)
		return "", false
	}
	return v[0], true
}

func intQuery(w http.ResponseWriter, r *http.Request, key string, def *int, min, max *int) (int, bool) {
	raw, ok := r.URL.Query()[key]
	if !ok {
		if def != nil {
			return *def, true
		}
		validationError(w, "query", key, "missing", "Field required", nil)
		return 0, false
	}
	v, err := strconv.Atoi(raw[0])
	if err != nil {
		validationError(w, "query", key, "int_parsing", "Input should be a valid integer, unable to parse string as an integer", raw[0])
		return 0, false
	}
	if min != nil && v < *min {
		validationError(w, "query", key, "greater_than_equal", fmt.Sprintf("Input should be greater than or equal to %d", *min), raw[0], map[string]any{"ge": *min})
		return 0, false
	}
	if max != nil && v > *max {
		validationError(w, "query", key, "less_than_equal", fmt.Sprintf("Input should be less than or equal to %d", *max), raw[0], map[string]any{"le": *max})
		return 0, false
	}
	return v, true
}

func ptr(v int) *int { return &v }

func decodeBodyObject(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(r.Body)
	var raw map[string]json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			jsonError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return nil, false
		}
		if errors.Is(err, io.EOF) {
			jsonResponse(w, 422, map[string]any{"detail": []any{map[string]any{"type": "missing", "loc": []string{"body"}, "msg": "Field required", "input": nil}}})
		} else {
			jsonResponse(w, 422, map[string]any{"detail": []any{map[string]any{"type": "json_invalid", "loc": []string{"body"}, "msg": "JSON decode error"}}})
		}
		return nil, false
	}
	if raw == nil {
		jsonResponse(w, 422, map[string]any{"detail": []any{map[string]any{"type": "model_attributes_type", "loc": []string{"body"}, "msg": "Input should be a valid dictionary or object to extract fields from", "input": nil}}})
		return nil, false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		jsonResponse(w, 422, map[string]any{"detail": []any{map[string]any{"type": "json_invalid", "loc": []string{"body"}, "msg": "JSON decode error"}}})
		return nil, false
	}
	return raw, true
}

func rawOptionalString(raw json.RawMessage) (*string, bool) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	return &value, true
}

// pathParam is chi.URLParam, decoded. chi routes on URL.RawPath whenever the
// request path carries an escape that is not Go's canonical form (a Message-ID
// with %2B or %2F, say) and then hands the parameter back still escaped.
func pathParam(r *http.Request, name string) string {
	value := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return value
	}
	if decoded, err := url.PathUnescape(value); err == nil {
		return decoded
	}
	return value
}

func defaultSyncBinary() string {
	if home, err := os.UserHomeDir(); err == nil {
		local := filepath.Join(home, ".local", "bin", "mail-sync")
		if isExecutableFile(local) {
			return local
		}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for _, name := range []string{"mail-sync-go", "mail-sync"} {
			candidate := filepath.Join(dir, name)
			if isExecutableFile(candidate) {
				return candidate
			}
		}
	}
	for _, name := range []string{"mail-sync", "mail-sync-go"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return "mail-sync"
}

func (s *Server) publicOrigin() string {
	if s.Config != nil && s.Config.PublicOrigin != "" {
		return s.Config.PublicOrigin
	}
	return ""
}

func (s *Server) androidPackage() string {
	if s.Config != nil && s.Config.AndroidPackage != "" {
		return s.Config.AndroidPackage
	}
	return "com.satchlj.mail"
}

func (s *Server) oauthCallback(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		jsonError(w, 400, "There was an error parsing the body")
		return
	}
	q := url.Values{}
	for _, k := range []string{"code", "state", "error", "error_description"} {
		if v, ok := r.PostForm[k]; ok && len(v) > 0 {
			q.Set(k, v[0])
		}
	}
	target := s.publicOrigin() + "/android/oauth/complete"
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target, 303)
}

func oauthParams(r *http.Request) url.Values {
	q := url.Values{}
	for _, k := range []string{"code", "state", "error", "error_description"} {
		if v, ok := r.URL.Query()[k]; ok && len(v) > 0 {
			q.Set(k, v[0])
		}
	}
	return q
}

func (s *Server) oauthComplete(w http.ResponseWriter, r *http.Request) {
	q := oauthParams(r)
	origin := s.publicOrigin()
	scheme := "https"
	hostPath := strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://")
	if u, err := url.Parse(origin); err == nil && u.Host != "" {
		if u.Scheme != "" {
			scheme = u.Scheme
		}
		hostPath = u.Host + strings.TrimRight(u.Path, "/")
	}
	if hostPath == "" {
		hostPath = r.Host
	}
	intent := "intent://" + hostPath + "/android/oauth/complete"
	if len(q) > 0 {
		intent += "?" + q.Encode()
	}
	intent += "#Intent;scheme=" + scheme + ";package=" + s.androidPackage() + ";end"
	script, _ := json.Marshal(intent)
	body := fmt.Sprintf(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Return to Mail</title><style>:root { color-scheme: light dark; font-family: system-ui, sans-serif; } body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: Canvas; color: CanvasText; } main { max-width: 28rem; padding: 2rem; text-align: center; } a { display: inline-block; margin-top: 1rem; padding: .9rem 1.25rem; border-radius: 999px; background: #2563eb; color: white; font-weight: 700; text-decoration: none; }</style></head><body><main><h1>Return to Mail</h1><p>Sign-in is complete. If the app does not open automatically, tap below.</p><a href="%s">Open Mail</a></main><script>window.location.replace(%s);</script></body></html>`, htmlstd.EscapeString(intent), script)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	_, _ = io.WriteString(w, body)
}

func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func pythonRepr(v string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), "'", `\'`) + "'"
}

func readJSONFile(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var v map[string]any
	if json.Unmarshal(data, &v) != nil {
		return map[string]any{}
	}
	return v
}
