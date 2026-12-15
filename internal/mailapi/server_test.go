package mailapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/config"
	contactsapi "github.com/satchlj/mail/internal/contacts"
	"github.com/satchlj/mail/internal/flock"
	"github.com/satchlj/mail/internal/notmuch"
)

func testServer(t *testing.T, mode Mode) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	web := filepath.Join(dir, "web")
	_ = os.MkdirAll(state, 0755)
	_ = os.MkdirAll(filepath.Join(web, "_app", "immutable"), 0755)
	_ = os.WriteFile(filepath.Join(web, "index.html"), []byte("<html>"+strings.Repeat("x", 600)+"</html>"), 0644)
	_ = os.WriteFile(filepath.Join(web, "robots.txt"), []byte("robots"), 0644)
	_ = os.WriteFile(filepath.Join(web, "_app", "immutable", "a.js"), []byte("asset"), 0644)
	cfgPath := filepath.Join(dir, "config.json")
	cfgJSON := map[string]any{"instance": "test", "mail_root": filepath.Join(dir, "mail"), "notmuch_config": filepath.Join(dir, "notmuch-config"), "state_dir": state, "port": 8377, "native_origins": []string{"https://localhost"}, "accounts": []any{map[string]any{"name": "gmail", "kind": "lieer", "tag": "gmail", "addresses": []string{"a@example.com"}, "label": "Gmail"}, map[string]any{"name": "work", "kind": "mbsync", "tag": "work", "addresses": []string{"w@example.com"}, "channel": "work", "folders": map[string]string{"inbox": "INBOX", "archive": "Archive", "trash": "Trash", "junk": "Junk"}}}}
	b, _ := json.Marshal(cfgJSON)
	_ = os.WriteFile(cfgPath, b, 0644)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "notmuch")
	body := `#!/bin/sh
if [ "$1" = count ] && [ "$2" = --lastmod ]; then printf '12\tuuid\t34\n'; exit 0; fi
if [ "$1" = count ]; then printf '1\n'; exit 0; fi
if [ "$1" = search ]; then
  case " $* " in
    *" --output=summary "*) printf '[{"thread":"abc","timestamp":2,"date_relative":"today","matched":1,"total":1,"authors":"A","subject":"Subject","query":["id:m1"],"tags":["inbox"]}]\n' ;;
    *" --output=threads "*) printf '["abc"]\n' ;;
    *" --output=messages "*) printf '["m1"]\n' ;;
    *) printf '[]\n' ;;
  esac
  exit 0
fi
if [ "$1" = show ]; then
  case " $* " in
    *" --part=3 "*) printf 'PNGDATA'; exit 0 ;;
  esac
  printf '[[[{"id":"m1","timestamp":2,"tags":["inbox"],"headers":{"From":"A <a@example.com>","To":"B","Subject":"Subject","Date":"Today"},"body":[{"id":1,"content-type":"multipart/related","content":[{"id":2,"content-type":"text/html","content":"<p>Hello</p>"},{"id":3,"content-type":"image/png","content-id":"<pic>","filename":"pic.png","content":null,"content-length":7},{"id":4,"content-type":"application/pdf","filename":"doc.pdf","content":null,"content-length":10}]}]},[]]]]\n'
  exit 0
fi
printf 'unexpected\n' >&2; exit 9
`
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	nm := notmuch.NewClient(cfg.NotmuchConfig, os.Environ())
	nm.Binary = script
	s, err := New(cfg, nm, web, mode)
	if err != nil {
		t.Fatal(err)
	}
	// No debounced sync may outlive its test.
	t.Cleanup(s.Close)
	return s, web
}

// fakeSync replaces the sync spawn seam and shrinks the debounce windows so a
// test observes in milliseconds what production spreads over seconds.
type fakeSync struct {
	t      *testing.T
	mu     sync.Mutex
	argv   [][]string
	spawns chan []string
	// run decides the exit code of spawn number n, counting from zero. A nil
	// run reports a clean sync.
	run func(argv []string, n int) (int, error)
}

func newFakeSync(t *testing.T, s *Server) *fakeSync {
	t.Helper()
	f := &fakeSync{t: t, spawns: make(chan []string, 32)}
	s.syncDebounce = 25 * time.Millisecond
	s.syncRetryDelay = 10 * time.Millisecond
	s.syncRetryTimeout = 2 * time.Second
	s.startDetached = func(argv []string) (int, error) {
		f.mu.Lock()
		n := len(f.argv)
		f.argv = append(f.argv, append([]string(nil), argv...))
		run := f.run
		f.mu.Unlock()
		f.spawns <- append([]string(nil), argv...)
		if run != nil {
			return run(argv, n)
		}
		return 0, nil
	}
	return f
}

// next waits for the next spawn and returns its argv.
func (f *fakeSync) next(timeout time.Duration) []string {
	f.t.Helper()
	select {
	case argv := <-f.spawns:
		return argv
	case <-time.After(timeout):
		f.t.Fatalf("no sync spawned within %s", timeout)
		return nil
	}
}

// quiet fails if any sync is spawned during the window.
func (f *fakeSync) quiet(window time.Duration) {
	f.t.Helper()
	select {
	case argv := <-f.spawns:
		f.t.Fatalf("unexpected sync spawn %v", argv)
	case <-time.After(window):
	}
}

func (f *fakeSync) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.argv)
}
func request(t *testing.T, h http.Handler, method, path string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, body)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func decodeMap(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var v map[string]any
	if json.Unmarshal(w.Body.Bytes(), &v) != nil {
		t.Fatalf("body=%s", w.Body.String())
	}
	return v
}

func TestReadOnlyRoutesAndShapes(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	for _, path := range []string{"/api/config", "/api/settings", "/api/queries", "/api/revision", "/api/changes?since=2", "/api/search?q=tag%3Ainbox", "/api/count?q=*", "/api/snippets?threads=abc:2", "/api/thread/abc", "/api/message/m1"} {
		w := request(t, h, "GET", path, nil, nil)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	search := request(t, h, "GET", "/api/search?q=*", nil, nil)
	var rows []map[string]any
	_ = json.Unmarshal(search.Body.Bytes(), &rows)
	if len(rows) != 1 || rows[0]["in_inbox"] != true {
		t.Fatalf("search=%s", search.Body.String())
	}
	thread := decodeMap(t, request(t, h, "GET", "/api/thread/abc", nil, nil))
	if thread["thread_id"] != "abc" || thread["in_inbox"] != true {
		t.Fatalf("thread=%v", thread)
	}
	part := request(t, h, "GET", "/api/message/m1/part/3", nil, nil)
	if part.Code != 200 || part.Body.String() != "PNGDATA" || part.Header().Get("Content-Disposition") != `inline; filename="pic.png"` || part.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("part %d %v %q", part.Code, part.Header(), part.Body.String())
	}
}
func TestHealthStatusCountsAndRevisionJSON(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	_ = os.WriteFile(s.Config.StatusFile(), []byte(`{"gmail":{"last_exit":0}}`), 0644)
	w := request(t, s.Handler(), "GET", "/api/health", nil, nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	m := decodeMap(t, w)
	db := m["db"].(map[string]any)
	if db["revision"] != float64(34) || db["uuid"] != "uuid" {
		t.Fatalf("health=%v", m)
	}
}
func TestFastAPIStyleValidationAndJSON404(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	cases := []struct {
		path   string
		code   int
		needle string
	}{{"/api/search", 422, `"type":"missing"`}, {"/api/search?q=x&limit=501", 422, "less_than_equal"}, {"/api/changes?since=no", 422, "int_parsing"}, {"/api/snippets?threads=BAD!", 400, "bad thread id"}, {"/api/nope", 404, `{"detail":"Not Found"}`}, {"/api/message/x/part/no", 404, "Not Found"}}
	for _, tc := range cases {
		w := request(t, h, "GET", tc.path, nil, nil)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.needle) {
			t.Fatalf("%s => %d %s", tc.path, w.Code, w.Body.String())
		}
	}
}
func TestOAuthEndpoints(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	form := url.Values{"code": {"auth code/+"}, "state": {"state&value"}}
	w := request(t, h, "POST", "/android/oauth/callback", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "code=auth+code%2F%2B") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("callback=%d %v", w.Code, w.Header())
	}
	w = request(t, h, "GET", "/android/oauth/complete?code=auth+code%2F%2B&state=state%26value", nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "package=com.satchlj.mail") || w.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("complete=%d %v %s", w.Code, w.Header(), w.Body.String())
	}
	s.Config.PublicOrigin = "https://mail.example.org"
	s.Config.AndroidPackage = "org.example.mail"
	w = request(t, h, "POST", "/android/oauth/callback", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if w.Code != 303 || !strings.HasPrefix(w.Header().Get("Location"), "https://mail.example.org/android/oauth/complete?") {
		t.Fatalf("custom callback=%d %v", w.Code, w.Header())
	}
	w = request(t, h, "GET", "/android/oauth/complete?code=ok", nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "intent://mail.example.org/android/oauth/complete?code=ok#Intent;scheme=https;package=org.example.mail;end") {
		t.Fatalf("custom complete=%d %s", w.Code, w.Body.String())
	}
}
func TestCORSGzipStaticSPAAndTraversal(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	w := request(t, h, "OPTIONS", "/api/search", nil, map[string]string{"Origin": "https://localhost", "Access-Control-Request-Method": "GET"})
	if w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "https://localhost" {
		t.Fatalf("cors=%d %v", w.Code, w.Header())
	}
	w = request(t, h, "GET", "/route", nil, map[string]string{"Accept-Encoding": "gzip"})
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip headers=%v", w.Header())
	}
	gz, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(gz)
	if !strings.HasPrefix(string(data), "<html>") {
		t.Fatalf("gzip body=%q", data)
	}
	asset := request(t, h, "GET", "/_app/immutable/a.js", nil, nil)
	if !strings.Contains(asset.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("asset headers=%v", asset.Header())
	}
	spa := request(t, h, "GET", "/mail/thread", nil, nil)
	if spa.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("spa=%v", spa.Header())
	}
	trav := request(t, h, "GET", "/../config.json", nil, nil)
	if strings.Contains(trav.Body.String(), `"instance":"test"`) {
		t.Fatal("path traversal served config")
	}
}
func TestCORSExplicitEmptyNativeOriginsAllowsNone(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	s.Config.NativeOrigins = []string{}
	h := s.Handler()
	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		w := request(t, h, method, "/api/search", nil, map[string]string{
			"Origin":                        "https://localhost",
			"Access-Control-Request-Method": http.MethodGet,
		})
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("%s Access-Control-Allow-Origin = %q", method, got)
		}
		if got := w.Header().Get("Access-Control-Allow-Methods"); got != "" {
			t.Fatalf("%s Access-Control-Allow-Methods = %q", method, got)
		}
	}
}

func TestShadowModeBlocksAllWriteMethodsBeforeRouting(t *testing.T) {
	s, _ := testServer(t, ModeShadowReadonly)
	h := s.Handler()
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		w := request(t, h, method, "/api/future-writer", strings.NewReader("{}"), nil)
		if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD, OPTIONS" {
			t.Fatalf("%s => %d %v", method, w.Code, w.Header())
		}
	}
	w := request(t, h, "POST", "/android/oauth/callback", nil, nil)
	if w.Code != 405 {
		t.Fatalf("callback write escaped shadow guard: %d", w.Code)
	}
}

func installNotmuchScript(t *testing.T, s *Server, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notmuch-fake")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	s.Notmuch.Binary = path
	return path
}

// Only the user/preset query endpoints may exclude: a message a preset lists
// because it names tag:spam must still open, snippet, and resolve for mutation.
func TestOnlyPresetQueryEndpointsExcludeTags(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = count ] && [ "$2" = --lastmod ]; then printf '12\tuuid\t34\n'; exit 0; fi
if [ "$1" = count ]; then printf '1\n'; exit 0; fi
if [ "$1" = search ]; then
  case " $* " in
    *" --output=summary "*) printf '[{"thread":"abc","timestamp":2,"matched":1,"total":1,"authors":"A","subject":"S","query":["id:m1"],"tags":["spam"]}]\n' ;;
    *" --output=threads "*) printf '["abc"]\n' ;;
    *" --output=files "*) printf '[]\n' ;;
    *) printf '["m1"]\n' ;;
  esac
  exit 0
fi
if [ "$1" = show ]; then
  case " $* " in
    *" --part=3 "*) printf 'PNGDATA'; exit 0 ;;
  esac
  printf '[[[{"id":"m1","timestamp":2,"tags":["spam"],"headers":{"From":"A <a@example.com>","To":"B","Subject":"S","Date":"Today"},"body":[{"id":1,"content-type":"text/plain","content":"Hello"}]},[]]]]\n'
  exit 0
fi
if [ "$1" = tag ] || [ "$1" = new ]; then exit 0; fi
exit 9
`, logPath))
	h := s.Handler()
	for _, path := range []string{"/api/search?q=tag%3Aspam", "/api/count?q=tag%3Aspam", "/api/thread/abc", "/api/message/m1", "/api/message/m1/part/3", "/api/snippets?threads=abc:2"} {
		if w := request(t, h, "GET", path, nil, nil); w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	newFakeSync(t, s)
	if w := request(t, h, "POST", "/api/archive", strings.NewReader(`{"threads":["abc"]}`), nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	log, _ := os.ReadFile(logPath)
	lines := strings.Split(strings.TrimSuffix(string(log), "\n"), "\n")
	excluded, unexcluded := []string{}, []string{}
	for _, line := range lines {
		switch {
		case strings.Contains(line, "--exclude=true"):
			excluded = append(excluded, line)
		case strings.Contains(line, "--exclude=false"):
			unexcluded = append(unexcluded, line)
		case strings.Contains(line, "--lastmod"), strings.HasPrefix(line, "tag "), strings.HasPrefix(line, "new"):
			// Revision, tagging, and reconciliation take no exclusion flag.
		default:
			t.Fatalf("notmuch call without an explicit exclusion flag: %q", line)
		}
	}
	// /api/search (summary rows) and /api/count (the cached count) only.
	if len(excluded) != 2 {
		t.Fatalf("excluded calls = %#v", excluded)
	}
	if !strings.Contains(excluded[0], "--output=summary") || !strings.HasPrefix(excluded[1], "count ") {
		t.Fatalf("unexpected excluded calls = %#v", excluded)
	}
	for _, want := range []string{
		"--output=threads",                        // in_inbox marking
		"--entire-thread=true",                    // thread open
		"--entire-thread=false",                   // message open and snippet
		"--part=3",                                // attachment part
		"count --exclude=false -- thread:\"abc\"", // thread in_inbox probe
		"search --format=json --output=messages",  // thread -> message id resolution
		`count --exclude=false -- (id:"m1") and path:account.work/INBOX/**`, // pending-intent scope
	} {
		found := false
		for _, line := range unexcluded {
			if strings.Contains(line, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("no unexcluded call matching %q in %#v", want, unexcluded)
		}
	}
}

func TestPutSettingsMergesClearsAndReplacesAtomically(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	first := request(t, h, "PUT", "/api/settings", strings.NewReader(`{"accounts":{"gmail":{"display_name":"Alice","label":"Personal"}},"default_from":"gmail"}`), nil)
	if first.Code != 200 {
		t.Fatal(first.Body.String())
	}
	second := request(t, h, "PUT", "/api/settings", strings.NewReader(`{"accounts":{"gmail":{"display_name":"","short_label":"me"},"work":{"label":"Work mail"}}}`), nil)
	if second.Code != 200 {
		t.Fatal(second.Body.String())
	}
	var overlay map[string]any
	data, err := os.ReadFile(s.Config.SettingsFile())
	if err != nil || json.Unmarshal(data, &overlay) != nil {
		t.Fatalf("settings file err=%v data=%q", err, data)
	}
	accounts := overlay["accounts"].(map[string]any)
	gmail := accounts["gmail"].(map[string]any)
	if gmail["label"] != "Personal" || gmail["short_label"] != "me" {
		t.Fatalf("merged overlay=%v", overlay)
	}
	if _, exists := gmail["display_name"]; exists || overlay["default_from"] != "gmail" {
		t.Fatalf("clear/preserve overlay=%v", overlay)
	}
	cleared := request(t, h, "PUT", "/api/settings", strings.NewReader(`{"default_from":null}`), nil)
	if cleared.Code != 200 || decodeMap(t, cleared)["default_from"] != nil {
		t.Fatalf("clear default=%d %s", cleared.Code, cleared.Body.String())
	}
	data, _ = os.ReadFile(s.Config.SettingsFile())
	if strings.Contains(string(data), "default_from") {
		t.Fatalf("cleared key persisted: %s", data)
	}
	matches, _ := filepath.Glob(filepath.Join(s.Config.StateDir, ".settings.json.*.tmp"))
	if len(matches) != 0 {
		t.Fatalf("temporary files remain: %v", matches)
	}

	before := string(data)
	bad := request(t, h, "PUT", "/api/settings", strings.NewReader(`{"accounts":{"ghost":{"label":"x"}}}`), nil)
	if bad.Code != 400 {
		t.Fatalf("unknown account=%d %s", bad.Code, bad.Body.String())
	}
	after, _ := os.ReadFile(s.Config.SettingsFile())
	if string(after) != before {
		t.Fatal("rejected settings request changed the overlay")
	}
}

func TestPutSettingsPreservesUnknownPersistedFields(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	seed := `{"future_top":{"enabled":true},"accounts":{"gmail":{"label":"Personal","future_account":{"version":2}},"stale":{"future_only":"keep"}}}`
	if err := os.WriteFile(s.Config.SettingsFile(), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	w := request(t, s.Handler(), http.MethodPut, "/api/settings", strings.NewReader(`{"accounts":{"gmail":{"display_name":"Alice","label":null}},"default_from":"gmail"}`), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d: %s", w.Code, w.Body.String())
	}
	data, err := os.ReadFile(s.Config.SettingsFile())
	if err != nil {
		t.Fatal(err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatal(err)
	}
	futureTop, ok := persisted["future_top"].(map[string]any)
	if !ok || futureTop["enabled"] != true {
		t.Fatalf("unknown top-level field lost: %v", persisted)
	}
	accounts, ok := persisted["accounts"].(map[string]any)
	if !ok {
		t.Fatalf("accounts = %T %v", persisted["accounts"], persisted["accounts"])
	}
	gmail, ok := accounts["gmail"].(map[string]any)
	if !ok || gmail["display_name"] != "Alice" {
		t.Fatalf("gmail overlay = %v", accounts["gmail"])
	}
	if _, exists := gmail["label"]; exists {
		t.Fatalf("known cleared label persisted: %v", gmail)
	}
	futureAccount, ok := gmail["future_account"].(map[string]any)
	if !ok || futureAccount["version"] != float64(2) {
		t.Fatalf("unknown account field lost: %v", gmail)
	}
	stale, ok := accounts["stale"].(map[string]any)
	if !ok || stale["future_only"] != "keep" {
		t.Fatalf("unknown persisted account lost: %v", accounts)
	}
}

func TestPutSettingsConcurrentReadersNeverSeePartialJSON(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 32; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"accounts":{"gmail":{"label":"label-%d"}}}`, i)
			w := request(t, h, "PUT", "/api/settings", strings.NewReader(body), nil)
			if w.Code != 200 {
				errs <- fmt.Errorf("PUT %d: %s", w.Code, w.Body.String())
				return
			}
			data, err := os.ReadFile(s.Config.SettingsFile())
			if err != nil {
				errs <- err
				return
			}
			var value map[string]any
			if err := json.Unmarshal(data, &value); err != nil {
				errs <- fmt.Errorf("partial settings JSON: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestTagResolvesThreadsDedupesOrderAndWaitsForSharedLock(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = search ]; then printf '["a","c","b"]\n'; exit 0; fi
if [ "$1" = tag ]; then exit 0; fi
exit 9
`, logPath))
	s.mutationTimeout = 2 * time.Second
	s.lockPollInterval = 20 * time.Millisecond
	lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "lock"))
	if err != nil || !acquired {
		t.Fatalf("lock acquired=%v err=%v", acquired, err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- request(t, s.Handler(), "POST", "/api/tag", strings.NewReader(`{"ids":["b","a","b"],"threads":["abc"],"add":["flagged"],"remove":["unread"]}`), nil)
	}()
	time.Sleep(80 * time.Millisecond)
	if data, _ := os.ReadFile(logPath); len(data) != 0 {
		t.Fatalf("notmuch ran under sync lock: %s", data)
	}
	_ = lock.Close()
	w := <-done
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	log, _ := os.ReadFile(logPath)
	if !strings.Contains(string(log), `tag +flagged -unread -- id:"b" or id:"a" or id:"c"`) {
		t.Fatalf("resolution/order log:\n%s", log)
	}
}

func TestMailboxMutationsSerializeWithinProcess(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf 'start %%s\n' "$*" >> %q
sleep 0.08
printf 'end %%s\n' "$*" >> %q
if [ "$1" = tag ]; then exit 0; fi
exit 9
`, logPath, logPath))
	s.mutationTimeout = time.Second
	s.lockPollInterval = 10 * time.Millisecond
	var wg sync.WaitGroup
	for _, id := range []string{"one", "two"} {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"ids":[%q],"add":["unread"]}`, id)
			w := request(t, s.Handler(), "POST", "/api/tag", strings.NewReader(body), nil)
			if w.Code != 200 {
				t.Errorf("tag %s: %d %s", id, w.Code, w.Body.String())
			}
		}()
	}
	wg.Wait()
	log, _ := os.ReadFile(logPath)
	// Only the tagging is serialized: the stale-path scan that follows a flag
	// tag deliberately runs after the lock is released and may interleave.
	lines := []string{}
	for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		if strings.Contains(line, " tag ") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "start ") || !strings.HasPrefix(lines[1], "end ") || !strings.HasPrefix(lines[2], "start ") || !strings.HasPrefix(lines[3], "end ") {
		t.Fatalf("mutations overlapped:\n%s", log)
	}
}

func TestMutationLockTimeoutReturns503WithoutNotmuch(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf("printf 'called\\n' >> %q\n", logPath))
	s.mutationTimeout = 90 * time.Millisecond
	s.lockPollInterval = 20 * time.Millisecond
	lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "lock"))
	if err != nil || !acquired {
		t.Fatal(err)
	}
	defer lock.Close()
	started := time.Now()
	w := request(t, s.Handler(), "POST", "/api/tag", strings.NewReader(`{"ids":["x"],"add":["unread"]}`), nil)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "mail sync is still running") {
		t.Fatalf("timeout=%d %s", w.Code, w.Body.String())
	}
	if elapsed := time.Since(started); elapsed < 80*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("unexpected lock wait %v", elapsed)
	}
	if data, _ := os.ReadFile(logPath); len(data) != 0 {
		t.Fatalf("notmuch unexpectedly called: %s", data)
	}
}

// mailboxFake installs a notmuch fake for the mailbox handlers. counts is a
// shell case body deciding what each notmuch count returns, which is how a test
// places the fixture's message in a folder or gives it a pending tag.
func mailboxFake(t *testing.T, s *Server, counts string) string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = count ] && [ "$2" = --lastmod ]; then printf '2\tuuid\t9\n'; exit 0; fi
if [ "$1" = count ]; then
  case "$*" in
    %s
    *) printf '0\n' ;;
  esac
  exit 0
fi
if [ "$1" = search ]; then
  case "$*" in
    *"--output=messages"*"thread:abc"*) printf '["dup","g1","dup","w1"]\n' ;;
    # Partitioning only claims an account when the request named one of its ids.
    *"--output=messages"*"tag:gmail"*)
      case "$*" in *'id:"dup"'*|*'id:"g1"'*) printf '["dup","g1"]\n' ;; *) printf '[]\n' ;; esac ;;
    *"--output=messages"*"tag:work"*)
      case "$*" in *'id:"dup"'*|*'id:"w1"'*) printf '["dup","w1"]\n' ;; *) printf '[]\n' ;; esac ;;
    *) printf '[]\n' ;;
  esac
  exit 0
fi
if [ "$1" = tag ]; then exit 0; fi
exit 9
`, logPath, counts))
	return logPath
}

// The API records intent and nothing else: no maildir file is touched and no
// index reconciliation runs, because mail-sync owns both.
func TestMailboxActionsTagPendingIntentWithoutMovingFilesOrIndexing(t *testing.T) {
	cases := []struct {
		endpoint, counted string
		wantTags          []string
	}{
		{"archive", `path:account.work/INBOX/**`, []string{
			`tag -unread -um-pending-inbox-work -- (id:"dup" or id:"w1")`,
			`tag +um-pending-archive-work -- (id:"dup" or id:"w1") and path:account.work/INBOX/**`,
			`tag -inbox -unread -- id:"dup" or id:"g1"`,
		}},
		{"unarchive", `path:account.work/Archive/**`, []string{
			`tag -um-pending-archive-work -- (id:"dup" or id:"w1")`,
			`tag +um-pending-inbox-work -- (id:"dup" or id:"w1") and path:account.work/Archive/**`,
			`tag +inbox -- id:"dup" or id:"g1"`,
		}},
		{"trash", `not path:account.work/Trash/**`, []string{
			`tag +um-pending-trash-work -um-pending-archive-work -um-pending-inbox-work -um-pending-junk-work -- (id:"dup" or id:"w1") and path:account.work/** and not path:account.work/Trash/**`,
			`tag +trash -inbox -- id:"dup" or id:"g1"`,
		}},
		// Spam reaches every folder but Junk, and never our own sent mail.
		{"spam", `not path:account.work/Junk/**`, []string{
			`tag -um-pending-inbox-work -- (id:"dup" or id:"w1")`,
			`tag +um-pending-junk-work -um-pending-archive-work -um-pending-trash-work -- (id:"dup" or id:"w1") and path:account.work/** and not path:account.work/Junk/**`,
			`tag +spam -inbox -- (id:"dup" or id:"g1") and not tag:sent and not tag:draft`,
		}},
		{"notspam", `path:account.work/Junk/**`, []string{
			`tag -um-pending-junk-work -- (id:"dup" or id:"w1")`,
			`tag +um-pending-inbox-work -- (id:"dup" or id:"w1") and path:account.work/Junk/**`,
			`tag +inbox -spam -- (id:"dup" or id:"g1") and tag:spam`,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.endpoint, func(t *testing.T) {
			s, _ := testServer(t, ModeNormal)
			logPath := mailboxFake(t, s, fmt.Sprintf(`*%q*) printf '1\n' ;;`, tc.counted))
			inbox := filepath.Join(s.Config.MailRoot, "account.work", "INBOX", "cur")
			if err := os.MkdirAll(inbox, 0o755); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(inbox, "message,U=4:2,S")
			if err := os.WriteFile(source, []byte("message"), 0o644); err != nil {
				t.Fatal(err)
			}
			sync := newFakeSync(t, s)

			w := request(t, s.Handler(), "POST", "/api/"+tc.endpoint, strings.NewReader(`{"threads":["abc"]}`), nil)
			if w.Code != 200 {
				t.Fatalf("%s: %d %s", tc.endpoint, w.Code, w.Body.String())
			}
			if response := decodeMap(t, w); response["gmail"] != true || response["work"] != true {
				t.Fatalf("%s response=%v", tc.endpoint, response)
			}
			text := readLog(t, logPath)
			for _, want := range tc.wantTags {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %q in log:\n%s", want, text)
				}
			}
			// The count that decides "changed" has to precede the tag it
			// describes, or it also counts the messages the tag just matched.
			counted := fmt.Sprintf("count --exclude=false -- (id:\"dup\" or id:\"w1\") and %s", strings.TrimPrefix(tc.counted, "not "))
			if !strings.Contains(text, counted[:strings.Index(counted, " and ")]) {
				t.Fatalf("no unexcluded count before tagging:\n%s", text)
			}
			if strings.Contains(text, "--output=files") || strings.Contains(text, "new\n") {
				t.Fatalf("API moved files or reindexed:\n%s", text)
			}
			if _, err := os.Stat(source); err != nil {
				t.Fatalf("source file was moved: %v", err)
			}
			if entries, err := os.ReadDir(filepath.Join(s.Config.MailRoot, "account.work")); err != nil || len(entries) != 1 {
				t.Fatalf("API created maildir folders: %v %v", entries, err)
			}
			if argv := sync.next(time.Second); argv[len(argv)-1] != "all" {
				t.Fatalf("mixed-account mutation sync argv=%v", argv)
			}
		})
	}
}

// A contradicting action taken before mail-sync runs cancels the first one: the
// file never moved, so the second action's folder restriction adds nothing and
// only its unconditional withdrawal applies. It still counts as a change, since
// a pending tag the presets were honouring has gone.
func TestMailboxActionsCancelBeforeSyncAndStillReportChanged(t *testing.T) {
	cases := []struct {
		name, endpoint, counts string
		wantTags               []string
	}{
		{
			name: "archive then unarchive", endpoint: "unarchive",
			counts: `*"tag:um-pending-archive-work"*) printf '1\n' ;;`,
			wantTags: []string{
				`tag -um-pending-archive-work -- (id:"dup" or id:"w1")`,
				`tag +um-pending-inbox-work -- (id:"dup" or id:"w1") and path:account.work/Archive/**`,
			},
		},
		{
			name: "unarchive then archive", endpoint: "archive",
			counts: `*"tag:um-pending-inbox-work"*) printf '1\n' ;;`,
			wantTags: []string{
				`tag -unread -um-pending-inbox-work -- (id:"dup" or id:"w1")`,
				`tag +um-pending-archive-work -- (id:"dup" or id:"w1") and path:account.work/INBOX/**`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testServer(t, ModeNormal)
			logPath := mailboxFake(t, s, tc.counts)
			sync := newFakeSync(t, s)
			w := request(t, s.Handler(), "POST", "/api/"+tc.endpoint, strings.NewReader(`{"ids":["w1"]}`), nil)
			if w.Code != 200 {
				t.Fatalf("%s: %d %s", tc.endpoint, w.Code, w.Body.String())
			}
			// The folder never matched, so only the withdrawal made a difference.
			if response := decodeMap(t, w); response["work"] != true {
				t.Fatalf("withdrawn pending tag did not report changed: %v", response)
			}
			text := readLog(t, logPath)
			for _, want := range tc.wantTags {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %q in log:\n%s", want, text)
				}
			}
			if argv := sync.next(time.Second); argv[len(argv)-1] != "work" {
				t.Fatalf("single-account sync argv=%v", argv)
			}
		})
	}
}

// An action with nothing to do leaves no pending tag for mail-sync to
// reconcile, and nothing to push.
func TestMailboxActionOnAlreadyArchivedMessageChangesNothing(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := mailboxFake(t, s, "")
	sync := newFakeSync(t, s)
	w := request(t, s.Handler(), "POST", "/api/archive", strings.NewReader(`{"ids":["w1"]}`), nil)
	if w.Code != 200 {
		t.Fatalf("archive=%d %s", w.Code, w.Body.String())
	}
	if response := decodeMap(t, w); response["work"] != false {
		t.Fatalf("no-op archive reported a change: %v", response)
	}
	// The unconditional removals still run; only the pending tag is withheld,
	// by a query that matches nothing rather than by skipping the call.
	if text := readLog(t, logPath); !strings.Contains(text, `tag +um-pending-archive-work -- (id:"dup" or id:"w1") and path:account.work/INBOX/**`) {
		t.Fatalf("pending tag was not path-restricted:\n%s", text)
	}
	sync.quiet(150 * time.Millisecond)
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestMBSyncMutationQuotesSpecialFolderPaths(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	s.Config.AccountByName("work").Folders["inbox"] = `Sent "Items"\Back`
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
		printf '%%s\n' "$*" >> %q
		if [ "$1" = count ]; then printf '0\n'; exit 0; fi
		if [ "$1" = search ]; then
		  case "$*" in
		    *"--output=messages"*"tag:work"*) printf '["w1"]\n' ;;
		    *) printf '[]\n' ;;
		  esac
		  exit 0
		fi
		if [ "$1" = tag ]; then exit 0; fi
		exit 9
	`, logPath))
	w := request(t, s.Handler(), "POST", "/api/archive", strings.NewReader(`{"ids":["w1"]}`), nil)
	if w.Code != 200 {
		t.Fatalf("archive=%d %s", w.Code, w.Body.String())
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), `path:"account.work/Sent ""Items""\Back/**"`) {
		t.Fatalf("special path was not quoted: %s", logData)
	}
}

func TestMBSyncMutationMissingFoldersFailsBeforeMutation(t *testing.T) {
	tests := []struct {
		name, endpoint, missing string
	}{
		{name: "archive destination", endpoint: "archive", missing: "archive"},
		{name: "unarchive destination", endpoint: "unarchive", missing: "inbox"},
		{name: "trash destination", endpoint: "trash", missing: "trash"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testServer(t, ModeNormal)
			delete(s.Config.AccountByName("work").Folders, tc.missing)
			logPath := filepath.Join(t.TempDir(), "notmuch.log")
			installNotmuchScript(t, s, fmt.Sprintf(`
				printf '%%s\n' "$*" >> %q
				if [ "$1" = search ] && echo "$*" | grep -q -- '--output=messages'; then
				  case "$*" in *"tag:work"*) printf '["w1"]\n' ;; *"tag:gmail"*) printf '["g1"]\n' ;; *) printf '[]\n' ;; esac
				  exit 0
				fi
				exit 9
			`, logPath))
			sync := newFakeSync(t, s)
			w := request(t, s.Handler(), "POST", "/api/"+tc.endpoint, strings.NewReader(`{"ids":["g1","w1"]}`), nil)
			if w.Code != 400 || !strings.Contains(w.Body.String(), "folders."+tc.missing) {
				t.Fatalf("response=%d %s", w.Code, w.Body.String())
			}
			// Validation covers every affected account, so the request applies
			// nothing at all: not the lieer tags, not a count, not a sync.
			logData, _ := os.ReadFile(logPath)
			if strings.Contains(string(logData), "tag ") || strings.Contains(string(logData), "count ") {
				t.Fatalf("mutation escaped validation: log=%q", logData)
			}
			sync.quiet(100 * time.Millisecond)
		})
	}
}

func TestMailboxPartitionUses500IDChunks(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = search ]; then printf '[]\n'; exit 0; fi
exit 9
`, logPath))
	ids := make([]string, 501)
	for i := range ids {
		ids[i] = fmt.Sprintf("m-%03d", i)
	}
	body, _ := json.Marshal(map[string]any{"ids": ids})
	w := request(t, s.Handler(), "POST", "/api/archive", strings.NewReader(string(body)), nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	log, _ := os.ReadFile(logPath)
	if got := strings.Count(string(log), "search --format=json --output=messages"); got != 4 {
		t.Fatalf("want 2 chunks x 2 accounts, got %d:\n%s", got, log)
	}
}

// A burst of mutations is one sync, not one per request, and the request never
// waits for it.
func TestPostMutationSyncIsDebouncedAndTargeted(t *testing.T) {
	t.Run("many mutations on one account coalesce", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		mailboxFake(t, s, `*"path:account.work/INBOX/**"*) printf '1\n' ;;`)
		sync := newFakeSync(t, s)
		// Wide enough that the whole burst of fake-notmuch requests finishes
		// inside one debounce window, as a real burst of swipes would.
		s.syncDebounce = 500 * time.Millisecond
		s.SyncBinary, s.SyncConfigPath = "/fake/mail-sync-go", "/fake/instance.json"
		h := s.Handler()
		for i := 0; i < 5; i++ {
			if w := request(t, h, "POST", "/api/archive", strings.NewReader(`{"ids":["w1"]}`), nil); w.Code != 200 {
				t.Fatalf("archive %d: %d %s", i, w.Code, w.Body.String())
			}
		}
		argv := sync.next(2 * time.Second)
		want := []string{"/fake/mail-sync-go", "--config", "/fake/instance.json", "work"}
		if strings.Join(argv, " ") != strings.Join(want, " ") {
			t.Fatalf("argv=%v want %v", argv, want)
		}
		sync.quiet(150 * time.Millisecond)
		if n := sync.count(); n != 1 {
			t.Fatalf("five mutations produced %d syncs", n)
		}
	})
	t.Run("several accounts become one all sync", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		mailboxFake(t, s, `*"path:account.work/INBOX/**"*) printf '1\n' ;;`)
		sync := newFakeSync(t, s)
		w := request(t, s.Handler(), "POST", "/api/archive", strings.NewReader(`{"threads":["abc"]}`), nil)
		if w.Code != 200 {
			t.Fatalf("archive=%d %s", w.Code, w.Body.String())
		}
		if argv := sync.next(time.Second); argv[len(argv)-1] != "all" {
			t.Fatalf("argv=%v", argv)
		}
	})
	t.Run("a busy run is retried until it gets a slot", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		mailboxFake(t, s, `*"path:account.work/INBOX/**"*) printf '1\n' ;;`)
		sync := newFakeSync(t, s)
		// Two runs find the run lock held, the third gets it.
		sync.run = func(_ []string, n int) (int, error) {
			if n < 2 {
				return syncBusyExit, nil
			}
			return 0, nil
		}
		if w := request(t, s.Handler(), "POST", "/api/archive", strings.NewReader(`{"ids":["w1"]}`), nil); w.Code != 200 {
			t.Fatalf("archive=%d %s", w.Code, w.Body.String())
		}
		for attempt := 0; attempt < 3; attempt++ {
			if argv := sync.next(2 * time.Second); argv[len(argv)-1] != "work" {
				t.Fatalf("retry %d argv=%v", attempt, argv)
			}
		}
		sync.quiet(150 * time.Millisecond)
	})
	t.Run("the request does not wait for the sync", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		mailboxFake(t, s, `*"path:account.work/INBOX/**"*) printf '1\n' ;;`)
		sync := newFakeSync(t, s)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		sync.run = func([]string, int) (int, error) {
			<-release
			return 0, nil
		}
		started := time.Now()
		if w := request(t, s.Handler(), "POST", "/api/archive", strings.NewReader(`{"ids":["w1"]}`), nil); w.Code != 200 {
			t.Fatalf("archive=%d %s", w.Code, w.Body.String())
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("mutation waited %v for its sync", elapsed)
		}
		sync.next(time.Second)
	})
}

// The mutation lock is free while mbsync runs, so a maildir-flag tag can be
// written against a filename mbsync is renaming. Detection is logged, cheaply,
// and carries no mail identifier.
func TestStalePathTagIsLoggedOnlyForMissingMBSyncFlagFiles(t *testing.T) {
	present := filepath.Join(t.TempDir(), "account.work", "INBOX", "cur")
	if err := os.MkdirAll(present, 0o755); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(present, "here:2,S")
	if err := os.WriteFile(live, []byte("here"), 0o644); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(present, "gone,U=3:2,S")
	lieerGone := filepath.Join(t.TempDir(), "account.gmail", "mail", "cur", "gone:2,S")

	tests := []struct {
		name, body string
		files      []string
		wantLog    bool
	}{
		{"flag tag on a renamed mbsync file", `{"ids":["w1"],"remove":["unread"]}`, []string{live, gone}, true},
		{"flag tag on files that are all present", `{"ids":["w1"],"add":["flagged"]}`, []string{live}, false},
		{"label-only tag never scans", `{"ids":["w1"],"add":["todo"]}`, []string{live, gone}, false},
		{"missing file outside an mbsync account", `{"ids":["w1"],"remove":["unread"]}`, []string{lieerGone}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testServer(t, ModeNormal)
			files, _ := json.Marshal(tc.files)
			logPath := filepath.Join(t.TempDir(), "notmuch.log")
			installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = search ]; then
  case "$*" in
    *"--output=files"*) printf '%%s\n' %q ;;
    *) printf '["w1"]\n' ;;
  esac
  exit 0
fi
if [ "$1" = tag ]; then exit 0; fi
exit 9
`, logPath, string(files)))
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)

			if w := request(t, s.Handler(), "POST", "/api/tag", strings.NewReader(tc.body), nil); w.Code != 200 {
				t.Fatalf("tag=%d %s", w.Code, w.Body.String())
			}
			logged := strings.Contains(logs.String(), "stale_path_tag")
			if logged != tc.wantLog {
				t.Fatalf("stale_path_tag logged=%v want %v: %q", logged, tc.wantLog, logs.String())
			}
			if tc.wantLog && !strings.Contains(logs.String(), "missing=1") {
				t.Fatalf("missing count wrong: %q", logs.String())
			}
			// The record names no message and no path.
			for _, secret := range []string{"w1", "gone", "INBOX"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("log leaked %q: %s", secret, logs.String())
				}
			}
			scanned := strings.Contains(readLog(t, logPath), "--output=files")
			if wantScan := strings.Contains(tc.body, "unread") || strings.Contains(tc.body, "flagged"); scanned != wantScan {
				t.Fatalf("file scan=%v want %v", scanned, wantScan)
			}
		})
	}
}

func makeSyncScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mail-sync-fake")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestForceSyncNestedHelper(t *testing.T) {
	mode := os.Getenv("MAILAPI_SYNC_HELPER_MODE")
	if mode == "" {
		return
	}
	if mode == "child" {
		if err := os.WriteFile(os.Getenv("MAILAPI_SYNC_CHILD_STARTED"), []byte("started"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if err := os.WriteFile(os.Getenv("MAILAPI_SYNC_CHILD_DONE"), []byte("done"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	lock, acquired, err := flock.TryExclusive(os.Getenv("MAILAPI_SYNC_LOCK"))
	if err != nil || !acquired {
		t.Fatalf("acquire helper lock: acquired=%v err=%v", acquired, err)
	}
	defer lock.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestForceSyncNestedHelper$", "--")
	child.Env = append(os.Environ(), "MAILAPI_SYNC_HELPER_MODE=child")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
}

func waitForPath(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestForceSyncNormalFailureBusyAndTimeoutShapes(t *testing.T) {
	t.Run("normal and failure use explicit argv", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			exit int
			ok   bool
		}{{"normal", 0, true}, {"failure", 7, false}} {
			t.Run(tc.name, func(t *testing.T) {
				s, _ := testServer(t, ModeNormal)
				argsLog := filepath.Join(t.TempDir(), "args")
				status := fmt.Sprintf(`{"gmail":{"last_attempt":100,"last_exit":%d,"last_duration":1.5},"work":{"last_attempt":1,"last_exit":0,"last_duration":2}}`, tc.exit)
				if err := os.WriteFile(s.Config.StatusFile(), []byte(status), 0o644); err != nil {
					t.Fatal(err)
				}
				s.SyncBinary = makeSyncScript(t, fmt.Sprintf("printf '%%s\\n' \"$*\" > %q\nexit %d\n", argsLog, tc.exit))
				s.SyncConfigPath = "/tmp/fake config.json"
				s.now = func() time.Time { return time.Unix(100, 0) }
				w := request(t, s.Handler(), "POST", "/api/sync", strings.NewReader(`{}`), nil)
				if w.Code != 200 {
					t.Fatal(w.Body.String())
				}
				response := decodeMap(t, w)
				if response["ran"] != true || response["busy"] != false || response["ok"] != tc.ok || response["timeout"] != false || response["revision"] != float64(34) {
					t.Fatalf("response=%v", response)
				}
				results := response["results"].(map[string]any)
				if results["gmail"].(map[string]any)["attempted"] != true || results["work"].(map[string]any)["attempted"] != false {
					t.Fatalf("results=%v", results)
				}
				args, _ := os.ReadFile(argsLog)
				if string(args) != "--config /tmp/fake config.json all\n" {
					t.Fatalf("argv log=%q", args)
				}
			})
		}
	})
	// A run already in flight cannot have seen this request's mutations, so a
	// busy answer is not good enough: the API waits for the run lock and syncs
	// again, and the response describes that second run.
	t.Run("busy waits for the run lock and syncs again", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		runLog := filepath.Join(t.TempDir(), "runs")
		s.SyncBinary = makeSyncScript(t, fmt.Sprintf(
			"printf 'run\\n' >> %q\nif [ \"$(wc -l < %q)\" -eq 1 ]; then exit 75; fi\nexit 0\n", runLog, runLog))
		s.syncBusyTimeout = 2 * time.Second
		s.lockPollInterval = 20 * time.Millisecond
		lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "sync.lock"))
		if err != nil || !acquired {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- request(t, s.Handler(), "POST", "/api/sync", strings.NewReader(`{}`), nil) }()
		// Wait for the first attempt rather than guessing how long a shell
		// spawn takes on a loaded machine, then give a wrongly eager second
		// attempt several poll intervals to show itself.
		runs := func() int {
			data, _ := os.ReadFile(runLog)
			return strings.Count(string(data), "run")
		}
		for deadline := time.Now().Add(2 * time.Second); runs() == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(80 * time.Millisecond)
		if got := runs(); got != 1 {
			t.Fatalf("runs while the run lock was held = %d, want 1", got)
		}
		_ = lock.Close()
		response := decodeMap(t, <-done)
		if response["ran"] != true || response["busy"] != false || response["ok"] != true || response["timeout"] != false {
			t.Fatalf("busy response=%v", response)
		}
		if data, _ := os.ReadFile(runLog); strings.Count(string(data), "run") != 2 {
			t.Fatalf("second sync did not run: %q", data)
		}
	})
	t.Run("still busy after the wait", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		s.SyncBinary = makeSyncScript(t, "exit 75\n")
		s.syncBusyTimeout = time.Second
		s.lockPollInterval = 20 * time.Millisecond
		response := decodeMap(t, request(t, s.Handler(), "POST", "/api/sync", strings.NewReader(`{}`), nil))
		if response["ran"] != false || response["busy"] != true || response["ok"] != false || response["timeout"] != false {
			t.Fatalf("still busy response=%v", response)
		}
	})
	t.Run("busy timeout waits on the run lock", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		s.SyncBinary = makeSyncScript(t, "exit 75\n")
		s.syncBusyTimeout = 90 * time.Millisecond
		s.lockPollInterval = 20 * time.Millisecond
		lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "sync.lock"))
		if err != nil || !acquired {
			t.Fatal(err)
		}
		defer lock.Close()
		response := decodeMap(t, request(t, s.Handler(), "POST", "/api/sync", strings.NewReader(`{}`), nil))
		if response["ran"] != false || response["busy"] != true || response["ok"] != false || response["timeout"] != true {
			t.Fatalf("busy timeout response=%v", response)
		}
	})
	t.Run("process timeout leaves nested sync running with lock", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		childStarted := filepath.Join(t.TempDir(), "child-started")
		childDone := filepath.Join(t.TempDir(), "child-done")
		lockPath := filepath.Join(s.Config.StateDir, "lock")
		s.SyncBinary = makeSyncScript(t, fmt.Sprintf(
			"exec env MAILAPI_SYNC_HELPER_MODE=parent MAILAPI_SYNC_LOCK=%q MAILAPI_SYNC_CHILD_STARTED=%q MAILAPI_SYNC_CHILD_DONE=%q %q -test.run=^TestForceSyncNestedHelper$ --\n",
			lockPath, childStarted, childDone, executable,
		))
		s.syncTimeout = 80 * time.Millisecond
		started := time.Now()
		response := decodeMap(t, request(t, s.Handler(), "POST", "/api/sync", strings.NewReader(`{}`), nil))
		if response["ran"] != true || response["busy"] != false || response["ok"] != false || response["timeout"] != true {
			t.Fatalf("timeout response=%v", response)
		}
		if time.Since(started) > time.Second {
			t.Fatalf("sync timeout response was not prompt: %v", time.Since(started))
		}

		waitForPath(t, childStarted, time.Second)
		if _, err := os.Stat(childDone); !os.IsNotExist(err) {
			t.Fatalf("nested sync already exited after timeout: %v", err)
		}
		lock, acquired, err := flock.TryExclusive(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if acquired {
			_ = lock.Close()
			t.Fatal("sync lock was released when HTTP request timed out")
		}

		waitForPath(t, childDone, 3*time.Second)
		deadline := time.Now().Add(5 * time.Second)
		for {
			lock, acquired, err = flock.TryExclusive(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			if acquired {
				_ = lock.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("sync lock remained held after fake sync exited")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

type recordingPushRegistry struct {
	token, platform string
	calls           int
	err             error
}

func (r *recordingPushRegistry) Register(token, platform string) error {
	r.calls++
	r.token, r.platform = token, platform
	return r.err
}

type apiAddressSource struct{}

func (apiAddressSource) Address(_ context.Context, output, _ string) (json.RawMessage, error) {
	if output == "count" {
		return json.RawMessage(`[{"name":"History","address":"history@example.com","count":3}]`), nil
	}
	return json.RawMessage(`[]`), nil
}

func TestContactsRoutesHistoryHelperErrorsAndShadow(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	helper := filepath.Join(t.TempDir(), "contacts-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	service := contactsapi.New(s.Config, apiAddressSource{}, helper)
	service.RunHelper = func(_ context.Context, _ string, input []byte) ([]byte, error) {
		if strings.Contains(string(input), `"operation":"add"`) {
			return []byte(`{"ok":true,"available":true,"authorized":true}`), nil
		}
		return []byte(`{"ok":true,"available":true,"authorized":true,"contacts":[{"name":"Saved","emails":["saved@example.com"]}]}`), nil
	}
	s.contacts = service
	h := s.Handler()
	for _, path := range []string{"/api/contacts/status", "/api/contacts/suggest?q=example&limit=8", "/api/contacts/is-saved?email=saved@example.com"} {
		w := request(t, h, http.MethodGet, path, nil, nil)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	missing := request(t, h, http.MethodGet, "/api/contacts/is-saved", nil, nil)
	if missing.Code != 422 {
		t.Fatalf("missing=%d %s", missing.Code, missing.Body.String())
	}
	badLimit := request(t, h, http.MethodGet, "/api/contacts/suggest?limit=26", nil, nil)
	if badLimit.Code != 422 {
		t.Fatalf("limit=%d", badLimit.Code)
	}
	add := request(t, h, http.MethodPost, "/api/contacts", strings.NewReader(`{"name":"Ada","email":"ada@example.com"}`), nil)
	if add.Code != 200 {
		t.Fatalf("add=%d %s", add.Code, add.Body.String())
	}
	invalid := request(t, h, http.MethodPost, "/api/contacts", strings.NewReader(`{"email":"bad"}`), nil)
	if invalid.Code != 400 {
		t.Fatalf("invalid=%d %s", invalid.Code, invalid.Body.String())
	}
	for _, body := range []string{`{"email":null}`, `{"email":"ada@example.com","name":null}`} {
		nullString := request(t, h, http.MethodPost, "/api/contacts", strings.NewReader(body), nil)
		if nullString.Code != 422 || !strings.Contains(nullString.Body.String(), "string_type") {
			t.Fatalf("null string=%d %s", nullString.Code, nullString.Body.String())
		}
	}

	shadow, _ := testServer(t, ModeShadowReadonly)
	shadow.contacts = service
	blocked := request(t, shadow.Handler(), http.MethodPost, "/api/contacts", strings.NewReader(`{"email":"x@example.com"}`), nil)
	if blocked.Code != 405 {
		t.Fatalf("shadow=%d", blocked.Code)
	}
}

func TestContactsAddAvailabilityAuthorizationAndSaveErrorMapping(t *testing.T) {
	newService := func(t *testing.T, cfg *config.Config, response string) *contactsapi.Service {
		t.Helper()
		helper := filepath.Join(t.TempDir(), "contacts-helper")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		service := contactsapi.New(cfg, apiAddressSource{}, helper)
		service.RunHelper = func(_ context.Context, _ string, input []byte) ([]byte, error) {
			if strings.Contains(string(input), `"operation":"list"`) {
				return []byte(response), nil
			}
			return []byte(response), nil
		}
		return service
	}

	t.Run("unavailable", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		s.contacts = contactsapi.New(s.Config, apiAddressSource{}, "")
		w := request(t, s.Handler(), http.MethodPost, "/api/contacts", strings.NewReader(`{"email":"x@example.com"}`), nil)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Contacts framework unavailable") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("unauthorized", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		s.contacts = newService(t, s.Config, `{"ok":false,"available":true,"authorized":false,"error":"Contacts access not granted"}`)
		w := request(t, s.Handler(), http.MethodPost, "/api/contacts", strings.NewReader(`{"email":"x@example.com"}`), nil)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "Contacts access not granted") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("save failure", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		helper := filepath.Join(t.TempDir(), "contacts-helper")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		service := contactsapi.New(s.Config, apiAddressSource{}, helper)
		service.RunHelper = func(_ context.Context, _ string, input []byte) ([]byte, error) {
			if strings.Contains(string(input), `"operation":"list"`) {
				return []byte(`{"ok":true,"available":true,"authorized":true,"contacts":[]}`), nil
			}
			return []byte(`{"ok":false,"available":true,"authorized":true,"error":"save failed: denied"}`), nil
		}
		s.contacts = service
		w := request(t, s.Handler(), http.MethodPost, "/api/contacts", strings.NewReader(`{"email":"x@example.com"}`), nil)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "save failed: denied") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
}

func TestPutPushDeviceValidationRegistrationAndShadowBlock(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	registry := &recordingPushRegistry{}
	s.pushRegistry = registry
	h := s.Handler()

	nullToken := request(t, h, http.MethodPut, "/api/push/devices", strings.NewReader(`{"token":null}`), map[string]string{"Content-Type": "application/json"})
	if nullToken.Code != http.StatusUnprocessableEntity {
		t.Fatalf("null token status=%d body=%s", nullToken.Code, nullToken.Body.String())
	}
	nullResponse := decodeMap(t, nullToken)
	detail := nullResponse["detail"].([]any)[0].(map[string]any)
	if detail["type"] != "string_type" || detail["input"] != nil {
		t.Fatalf("null token detail=%v", detail)
	}
	loc := detail["loc"].([]any)
	if len(loc) != 2 || loc[0] != "body" || loc[1] != "token" {
		t.Fatalf("null token loc=%v", loc)
	}

	tests := []struct {
		name, body string
		status     int
	}{
		{"missing token", `{}`, 422},
		{"short token", `{"token":"short"}`, 422},
		{"long token", `{"token":"` + strings.Repeat("x", 4097) + `"}`, 422},
		{"wrong token type", `{"token":42}`, 422},
		{"wrong platform type", `{"token":"` + strings.Repeat("x", 16) + `","platform":42}`, 422},
		{"null platform", `{"token":"` + strings.Repeat("x", 16) + `","platform":null}`, 422},
		{"unsupported platform", `{"token":"` + strings.Repeat("x", 16) + `","platform":"ios"}`, 400},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := request(t, h, http.MethodPut, "/api/push/devices", strings.NewReader(tc.body), map[string]string{"Content-Type": "application/json"})
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	if registry.calls != 0 {
		t.Fatalf("registry called during validation: %d", registry.calls)
	}
	token := strings.Repeat("t", 32)
	w := request(t, h, http.MethodPut, "/api/push/devices", strings.NewReader(`{"token":"`+token+`"}`), map[string]string{"Content-Type": "application/json"})
	if w.Code != 200 || registry.calls != 1 || registry.token != token || registry.platform != "android" || decodeMap(t, w)["ok"] != true {
		t.Fatalf("status=%d body=%s registry=%#v", w.Code, w.Body.String(), registry)
	}
	registry.err = errors.New("write /private/secret/push-devices.json: denied")
	w = request(t, h, http.MethodPut, "/api/push/devices", strings.NewReader(`{"token":"`+token+`"}`), nil)
	if w.Code != 500 || !strings.Contains(w.Body.String(), "push device registration failed") || strings.Contains(w.Body.String(), "/private/secret") || strings.Contains(w.Body.String(), "denied") {
		t.Fatalf("registry error disclosure: %d %s", w.Code, w.Body.String())
	}

	shadow, _ := testServer(t, ModeShadowReadonly)
	shadowRegistry := &recordingPushRegistry{}
	shadow.pushRegistry = shadowRegistry
	w = request(t, shadow.Handler(), http.MethodPut, "/api/push/devices", strings.NewReader(`{"token":"`+token+`"}`), nil)
	if w.Code != http.StatusMethodNotAllowed || shadowRegistry.calls != 0 {
		t.Fatalf("shadow status=%d calls=%d body=%s", w.Code, shadowRegistry.calls, w.Body.String())
	}
}

func TestPathParamDecodesEscapedMessageIDs(t *testing.T) {
	var got string
	router := chi.NewRouter()
	router.Get("/api/message/{messageID}", func(w http.ResponseWriter, r *http.Request) {
		got = pathParam(r, "messageID")
	})
	for path, want := range map[string]string{
		"/api/message/plain@example.com":           "plain@example.com",
		"/api/message/a%2Bb%2Fc%40example.com":     "a+b/c@example.com",
		"/api/message/CA%2Bx%3Dy%40mail.gmail.com": "CA+x=y@mail.gmail.com",
	} {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
		if got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

// mbsync renames a file (adding ,U=<uid> after uploading a Sent copy) before
// notmuch new sees it; a read of the stale path must reindex and retry.
func TestReadReindexesStalePath(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	dir := t.TempDir()
	indexed := filepath.Join(dir, "indexed")
	stale := `#!/bin/sh
if [ "$1" = new ]; then touch "` + indexed + `"; exit 0; fi
if [ "$1" = show ] && [ ! -e "` + indexed + `" ]; then
  echo "Error opening /mail/Sent/cur/1.2_api.mailhost:2,S: No such file or directory" >&2; exit 1
fi
exec "` + s.Notmuch.Binary + `" "$@"
`
	script := filepath.Join(dir, "notmuch")
	if err := os.WriteFile(script, []byte(stale), 0755); err != nil {
		t.Fatal(err)
	}
	s.Notmuch.Binary = script
	for _, path := range []string{"/api/thread/abc", "/api/message/m1"} {
		_ = os.Remove(indexed)
		if w := request(t, s.Handler(), "GET", path, nil, nil); w.Code != 200 {
			t.Fatalf("%s = %d %s", path, w.Code, w.Body.String())
		}
		if _, err := os.Stat(indexed); err != nil {
			t.Fatalf("%s did not run notmuch new", path)
		}
	}
}

func TestForwardedHeadersCannotOverwritePeer(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "192.0.2.10:12345"
	req.Header.Set("X-Forwarded-For", "198.51.100.99")
	req.Header.Set("X-Real-IP", "198.51.100.99")
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if req.RemoteAddr != "192.0.2.10:12345" {
		t.Fatalf("forwarding header overwrote peer: %q", req.RemoteAddr)
	}
}
