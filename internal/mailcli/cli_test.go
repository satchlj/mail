package mailcli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func isolate(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv("UNIFIED_MAIL_CONFIG", filepath.Join(d, "config.json"))
	t.Setenv("UNIFIED_MAIL_URL", "")
	t.Setenv("UNIFIED_MAIL_SSH", "")
	t.Setenv("UNIFIED_MAIL_TOKEN", "")
	t.Setenv("UNIFIED_MAIL_TOKEN_FILE", "")
	return d
}
func run(t *testing.T, base string, args []string, input string) (int, string, string) {
	t.Helper()
	var out, err bytes.Buffer
	prefix := []string{"--url", base}
	code := Run(context.Background(), append(prefix, args...), strings.NewReader(input), &out, &err, "test")
	return code, out.String(), err.String()
}

func TestCommandsWireContract(t *testing.T) {
	isolate(t)
	tests := []struct {
		name                       string
		args                       []string
		method, path, query, input string
		body                       map[string]any
	}{
		{"health", []string{"health"}, "GET", "/api/health", "", "", nil},
		{"accounts", []string{"accounts"}, "GET", "/api/config", "", "", nil},
		{"revision", []string{"revision"}, "GET", "/api/revision", "", "", nil},
		{"settings", []string{"settings", "get"}, "GET", "/api/settings", "", "", nil},
		{"count", []string{"count", "from:a@example.com", "--output", "threads"}, "GET", "/api/count", "q=from%3Aa%40example.com&output=threads", "", nil},
		{"message-escaped", []string{"message", "<x/y+?@example.com>"}, "GET", "/api/message/x%2Fy+%3F@example.com", "", "", nil},
		{"thread", []string{"thread", "abc"}, "GET", "/api/thread/abc", "", "", nil},
		{"snippets", []string{"snippets", "abc", "def"}, "GET", "/api/snippets", "threads=abc%2Cdef", "", nil},
		{"changes", []string{"changes", "--since", "43"}, "GET", "/api/changes", "since=43", "", nil},
		{"sync", []string{"sync"}, "POST", "/api/sync", "", "", map[string]any{}},
		{"tag", []string{"tag", "--id", "a@b", "--thread", "abc", "--add", "label", "--remove", "unread"}, "POST", "/api/tag", "", "", map[string]any{"ids": []any{"a@b"}, "threads": []any{"abc"}, "add": []any{"label"}, "remove": []any{"unread"}}},
		{"archive", []string{"archive", "--thread", "abc"}, "POST", "/api/archive", "", "", map[string]any{"ids": []any{}, "threads": []any{"abc"}}},
		{"unarchive", []string{"unarchive", "--id", "a"}, "POST", "/api/unarchive", "", "", map[string]any{"ids": []any{"a"}, "threads": []any{}}},
		{"trash", []string{"trash", "--id", "a"}, "POST", "/api/trash", "", "", map[string]any{"ids": []any{"a"}, "threads": []any{}}},
		{"read", []string{"read", "--id", "a"}, "POST", "/api/tag", "", "", map[string]any{"ids": []any{"a"}, "threads": []any{}, "add": []any{}, "remove": []any{"unread"}}},
		{"draft-delete", []string{"draft", "delete", "a/b@c"}, "DELETE", "/api/draft/a%2Fb@c", "", "", nil},
		{"settings-update", []string{"settings", "update", "--file", "-"}, "PUT", "/api/settings", "", `{"default_from":null}`, map[string]any{"default_from": nil}},
		{"push", []string{"push", "register", "--file", "-"}, "PUT", "/api/push/devices", "", `{"token":"fixture","platform":"android"}`, map[string]any{"token": "fixture", "platform": "android"}},
		{"contacts-add", []string{"contacts", "add", "a@example.com", "--name", "Alice"}, "POST", "/api/contacts", "", "", map[string]any{"name": "Alice", "email": "a@example.com"}},
		{"contacts-suggest", []string{"contacts", "suggest", "Alice", "--limit", "3"}, "GET", "/api/contacts/suggest", "q=Alice&limit=3", "", nil},
		{"contacts-saved", []string{"contacts", "is-saved", "a@example.com"}, "GET", "/api/contacts/is-saved", "email=a%40example.com", "", nil},
		{"contacts-status", []string{"contacts", "status"}, "GET", "/api/contacts/status", "", "", nil},
		{"raw", []string{"request", "PUT", "/api/settings", "--data", "-"}, "PUT", "/api/settings", "", `{"accounts":{}}`, map[string]any{"accounts": map[string]any{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != tt.method || r.URL.EscapedPath() != tt.path {
					t.Errorf("got %s %s", r.Method, r.URL.EscapedPath())
				}
				if tt.query != "" {
					expected, _ := url.ParseQuery(tt.query)
					if r.URL.Query().Encode() != expected.Encode() {
						t.Errorf("query=%s", r.URL.RawQuery)
					}
				}
				if tt.body != nil {
					var got map[string]any
					json.NewDecoder(r.Body).Decode(&got)
					gb, _ := json.Marshal(got)
					wb, _ := json.Marshal(tt.body)
					if !bytes.Equal(gb, wb) {
						t.Errorf("body=%s want=%s", gb, wb)
					}
				}
				fmt.Fprint(w, `{"ok":true}`)
			}))
			defer s.Close()
			code, out, err := run(t, s.URL, tt.args, tt.input)
			if code != 0 || !json.Valid([]byte(out)) || err != "" || calls != 1 {
				t.Fatalf("code=%d out=%s err=%s calls=%d", code, out, err, calls)
			}
		})
	}
}

func TestSearchPresetsPaginationJSONL(t *testing.T) {
	isolate(t)
	var offsets []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/queries" {
			fmt.Fprint(w, `{"unified":{"inbox":"tag:inbox"}}`)
			return
		}
		if r.URL.Query().Get("q") != "(tag:inbox) and (subject:test)" {
			t.Errorf("query=%s", r.URL.Query().Get("q"))
		}
		offsets = append(offsets, r.URL.Query().Get("offset"))
		if r.URL.Query().Get("offset") == "0" {
			fmt.Fprint(w, `[{"thread":"a"},{"thread":"b"}]`)
		} else {
			fmt.Fprint(w, `[{"thread":"c"}]`)
		}
	}))
	defer s.Close()
	code, out, err := run(t, s.URL, []string{"--jsonl", "search", "subject:test", "--folder", "inbox", "--all", "--limit", "2"}, "")
	if code != 0 || err != "" || strings.Join(offsets, ",") != "0,2" || len(strings.Split(strings.TrimSpace(out), "\n")) != 3 {
		t.Fatalf("%d %s %s %v", code, out, err, offsets)
	}
}

func TestComposeMultipartAndDraft(t *testing.T) {
	d := isolate(t)
	file := filepath.Join(d, "quoted \"résumé.txt")
	os.WriteFile(file, []byte("fixture attachment"), 0600)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/send" {
			if r.ContentLength <= 0 {
				t.Error("missing content length")
			}
			if e := r.ParseMultipartForm(1 << 20); e != nil {
				t.Fatal(e)
			}
			defer r.MultipartForm.RemoveAll()
			if r.FormValue("account") != "gmail" || r.FormValue("body") != "line 1\nline 2" || r.FormValue("forward_of") != "old@id" || r.FormValue("to") != "A <a@b>, c@d" {
				t.Errorf("fields=%v", r.MultipartForm.Value)
			}
			f, h, e := r.FormFile("attachments")
			if e != nil {
				t.Fatal(e)
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			if string(b) != "fixture attachment" || h.Filename != filepath.Base(file) {
				t.Errorf("attachment %s %s", h.Filename, b)
			}
		} else {
			var got map[string]any
			json.NewDecoder(r.Body).Decode(&got)
			if got["replaces"] != "draft@id" || got["references"] != "<original@id>" || got["in_reply_to"] != "original@id" {
				t.Errorf("draft=%v", got)
			}
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer s.Close()
	code, _, err := run(t, s.URL, []string{"send", "--account", "gmail", "--to", "A <a@b>", "--to", "c@d", "--body-file", "-", "--forward", "old@id", "--attach", file}, "line 1\nline 2")
	if code != 0 {
		t.Fatal(err)
	}
	code, _, err = run(t, s.URL, []string{"draft", "save", "--account", "gmail", "--replaces", "draft@id", "--reply-to", "original@id", "--references", "<original@id>"}, "")
	if code != 0 {
		t.Fatal(err)
	}
}

func TestDryRunAndInvalidCommandsNeverConnect(t *testing.T) {
	isolate(t)
	tests := [][]string{{"send", "--account", "gmail"}, {"archive"}, {"tag", "--thread", "not-a-thread", "--add", "x"}, {"count", "*", "--output", "invalid"}, {"search", "*", "--limit", "501"}, {"draft", "save", "--account", "gmail", "--attach", "x"}, {"send", "--account", "gmail", "--to", "a@b", "--forward", "x", "--reply-to", "y"}, {"settings", "update", "--file", "-"}, {"request", "GET", "https://evil.example/api/health"}, {"attachment", "a", "0", "--output", "-"}}
	for _, args := range tests {
		code, _, _ := run(t, "http://127.0.0.1:1", append([]string{"--dry-run"}, args...), "invalid")
		if code != 2 {
			t.Errorf("%v code=%d", args, code)
		}
	}
	code, out, err := run(t, "http://127.0.0.1:1", []string{"--dry-run", "archive", "--id", "a"}, "")
	if code != 0 || !strings.Contains(out, `"ids":["a"]`) || err != "" {
		t.Fatalf("%d %s %s", code, out, err)
	}
}

func TestAuthRedirectNeverLeaksToken(t *testing.T) {
	isolate(t)
	t.Setenv("UNIFIED_MAIL_TOKEN", "fixture-secret")
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Error("missing bearer")
		}
		http.Redirect(w, r, other.URL, 302)
	}))
	defer s.Close()
	code, out, err := run(t, s.URL, []string{"health"}, "")
	if code != 4 || out != "" || leaked || strings.Contains(err, "fixture-secret") {
		t.Fatalf("%d %s %s leaked=%v", code, out, err, leaked)
	}
}

func TestNoMutationReplayAndAmbiguousFailure(t *testing.T) {
	isolate(t)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		h, _, _ := w.(http.Hijacker).Hijack()
		h.Close()
	}))
	defer s.Close()
	code, _, err := run(t, s.URL, []string{"archive", "--id", "a"}, "")
	if code != 3 || calls.Load() != 1 || !strings.Contains(err, `"ambiguous":true`) {
		t.Fatalf("code=%d calls=%d err=%s", code, calls.Load(), err)
	}
}

func TestDownloadsAreAtomicAndDoNotOverwrite(t *testing.T) {
	d := isolate(t)
	name := filepath.Join(d, "attachment.bin")
	os.WriteFile(name, []byte("original"), 0600)
	payload := []byte{0, 255, 1, 2}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(payload) }))
	defer s.Close()
	code, _, err := run(t, s.URL, []string{"attachment", "a/b@c", "2", "--output", name}, "")
	got, _ := os.ReadFile(name)
	if code != 6 || string(got) != "original" {
		t.Fatalf("%d %s %v", code, err, got)
	}
	code, _, err = run(t, s.URL, []string{"attachment", "a", "2", "--output", name, "--force"}, "")
	got, _ = os.ReadFile(name)
	if code != 0 || !bytes.Equal(got, payload) {
		t.Fatalf("%d %s %v", code, err, got)
	}
	code, out, err := run(t, s.URL, []string{"attachment", "a", "2", "--output", "-"}, "")
	if code != 0 || out != string(payload) || err != "" {
		t.Fatalf("%d %q %s", code, out, err)
	}
}

func TestConcurrentRefreshRotation(t *testing.T) {
	d := isolate(t)
	var refreshes atomic.Int32
	var s *httptest.Server
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration" {
			fmt.Fprintf(w, `{"issuer":%q,"token_endpoint":%q}`, s.URL, s.URL+"/token")
			return
		}
		r.ParseForm()
		if r.Form.Get("refresh_token") != "old-refresh" {
			t.Errorf("refresh token=%s", r.Form.Get("refresh_token"))
		}
		refreshes.Add(1)
		fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":3600}`)
	}))
	defer s.Close()
	c := credentials{Issuer: s.URL, ClientID: "fixture", Resource: "https://mail.example/", AccessToken: "expired", RefreshToken: "old-refresh", ExpiresAt: 1}
	b, _ := json.Marshal(c)
	path := filepath.Join(d, "credentials.json")
	atomicSecret(path, b)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := &app{ctx: context.Background(), opt: options{configFile: filepath.Join(d, "config.json"), Config: Config{URL: "https://mail.example", Issuer: s.URL, ClientID: "fixture"}}}
			token, e := a.savedAccessToken()
			if e != nil || token != "new-access" {
				t.Errorf("token=%q err=%v", token, e)
			}
		}()
	}
	wg.Wait()
	saved, e := readCredentials(path)
	if e != nil || saved.RefreshToken != "rotated-refresh" || refreshes.Load() != 1 {
		t.Fatalf("saved=%+v err=%v refreshes=%d", saved, e, refreshes.Load())
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0600 {
		t.Fatal(st.Mode())
	}
}

func TestWatchCancellation(t *testing.T) {
	isolate(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"revision":5,"message_ids":[]}`)
		go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	}))
	defer s.Close()
	var out, err bytes.Buffer
	code := Run(ctx, []string{"--url", s.URL, "watch", "--since", "4", "--interval", "1s"}, strings.NewReader(""), &out, &err, "test")
	if code != 0 {
		t.Fatalf("code=%d err=%s", code, err.String())
	}
}

func TestTokenOriginBindingAndFilePermissions(t *testing.T) {
	d := isolate(t)
	c := credentials{Issuer: "https://auth.example", ClientID: "fixture", Resource: "https://mail.example/", AccessToken: "secret", ExpiresAt: time.Now().Unix() + 3600}
	b, _ := json.Marshal(c)
	path := filepath.Join(d, "credentials.json")
	atomicSecret(path, b)
	a := &app{ctx: context.Background(), opt: options{configFile: filepath.Join(d, "config.json"), Config: Config{URL: "https://other.example", Issuer: c.Issuer, ClientID: c.ClientID}}}
	if _, e := a.savedAccessToken(); e == nil {
		t.Fatal("accepted credential for wrong origin")
	}
	os.Chmod(path, 0644)
	if _, e := readCredentials(path); e == nil {
		t.Fatal("accepted world-readable credential")
	}
	if _, e := newClient("http://not-loopback.example", "secret", time.Second); e == nil {
		t.Fatal("accepted bearer over plain remote HTTP")
	}
}
