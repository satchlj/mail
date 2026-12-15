package mailapi

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGmailOAuthRejectsNonGoogleURIsAndUntrustedHeaders(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	s.Config.GmailOAuthClient = filepath.Join(t.TempDir(), "gmail-client.json")
	h := s.Handler()

	badClients := []string{
		`{"web":{"client_id":"c","client_secret":"s","token_uri":"https://evil.example/token"}}`,
		`{"web":{"client_id":"c","client_secret":"s","token_uri":"http://127.0.0.1:8080/token"}}`,
		`{"web":{"client_id":"c","client_secret":"s","auth_uri":"https://evil.example/o/oauth2/auth"}}`,
		`{"web":{"client_id":"c","client_secret":"s","auth_uri":"https://accounts.google.com:8443/o/oauth2/auth"}}`,
	}
	for _, body := range badClients {
		w := request(t, h, http.MethodPut, "/api/oauth/gmail/client",
			strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
		if w.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for %s, got %d %s", body, w.Code, w.Body.String())
		}
	}

	// Valid Google URIs succeed.
	validClient := `{"web":{"client_id":"c","client_secret":"s","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token"}}`
	w := request(t, h, http.MethodPut, "/api/oauth/gmail/client",
		strings.NewReader(validClient), map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusOK {
		t.Fatalf("valid client rejected: %d %s", w.Code, w.Body.String())
	}

	// Without PublicOrigin, non-loopback Host + X-Forwarded-Proto must NOT be trusted.
	s.Config.PublicOrigin = ""
	req := httptest.NewRequest(http.MethodPost, "http://evil.example/api/oauth/gmail/start", strings.NewReader(`{"account":"gmail"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "http")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 without PublicOrigin on non-loopback Host, got %d %s", rec.Code, rec.Body.String())
	}

	// Loopback Host without PublicOrigin still works for local dev.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8377/api/oauth/gmail/start", strings.NewReader(`{"account":"gmail"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "http://127.0.0.1:8377/api/oauth/gmail/callback") {
		t.Fatalf("loopback start failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSanitizeHTMLBlocksCSSCommentAndImageSetBypass(t *testing.T) {
	cases := []string{
		`<div style="background: u/**/rl(https://evil.test/px.png)">hi</div>`,
		`<div style="background: -webkit-image-set(url(https://evil.test/px.png) 1x)">hi</div>`,
		`<div style="@im/**/port 'https://evil.test/a.css'">hi</div>`,
		`<div style="background: url(https://evil.test/unclosed">hi</div>`,
	}
	for _, src := range cases {
		got := sanitizeHTML(src, nil)
		if strings.Contains(strings.ToLower(got), "evil.test") {
			t.Errorf("CSS tracking bypass leaked into sanitized HTML:\n in:  %s\n out: %s", src, got)
		}
	}
}

func TestSimplifyMessageEscapesSpecialCharsInCIDURL(t *testing.T) {
	msg := &NMMessage{
		ID:      "abc#1?2%3/4@example.com",
		Headers: map[string]string{"From": "a@example.com"},
		Body: []Part{{
			ID:          1,
			ContentType: "multipart/related",
			Content: []byte(`[
				{"id":2,"content-type":"text/html","content":"<img src=\"cid:pic1\">"},
				{"id":3,"content-type":"image/png","content-id":"<pic1>"}
			]`),
		}},
	}
	simplified := simplifyMessage(msg)
	if simplified.BodyHTML == nil {
		t.Fatal("expected body_html")
	}
	want := `/api/message/abc%231%3F2%253%2F4@example.com/part/3`
	if !strings.Contains(*simplified.BodyHTML, want) {
		t.Fatalf("expected escaped cid URL %q, got %s", want, *simplified.BodyHTML)
	}
}

func TestDefaultBodyLimitReturns413(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	huge := `{"ids":["` + strings.Repeat("a", 2<<20) + `"]}`
	w := request(t, h, http.MethodPost, "/api/archive",
		strings.NewReader(huge), map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 2MiB /api/archive body, got %d %s", w.Code, w.Body.String())
	}
	hugeDraft := `{"account":"gmail","body":"` + strings.Repeat("b", 2<<20) + `"}`
	w = request(t, h, http.MethodPost, "/api/draft",
		strings.NewReader(hugeDraft), map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 2MiB /api/draft body, got %d %s", w.Code, w.Body.String())
	}
}

func TestStreamingGzipAndSSEFlushWithoutEventStreamAccept(t *testing.T) {
	// 1. Streaming gzip compresses >=500B JSON and leaves <500B raw.
	mw := gzipAtLeast(500)
	large := strings.Repeat(`{"a":1},`, 200)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/small" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte("[" + large + "{}]"))
	}))

	req := httptest.NewRequest(http.MethodGet, "/small", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != `{"ok":true}` {
		t.Fatalf("small response altered: enc=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/large", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("large response not gzipped: enc=%q", rec.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(gr)
	if err != nil || string(decoded) != "["+large+"{}]" {
		t.Fatalf("gzip roundtrip mismatch: err=%v len=%d", err, len(decoded))
	}

	// 2. /api/events with Accept: */* and Accept-Encoding: gzip still streams
	// uncompressed and exits promptly on Server.Close().
	old := eventsPollInterval
	eventsPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { eventsPollInterval = old })

	s, _ := testServer(t, ModeNormal)
	dir := t.TempDir()
	script := filepath.Join(dir, "notmuch")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '1\\tuuid\\t9\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.Notmuch.Binary = script
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	evReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	evReq.Header.Set("Accept", "*/*")
	evReq.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultTransport.RoundTrip(evReq)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Encoding") != "" {
		t.Fatalf("SSE was gzipped when Accept was */*: %q", res.Header.Get("Content-Encoding"))
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(res.Body)
		close(done)
	}()
	// Calling s.Close() must terminate the SSE stream promptly.
	s.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Server.Close() did not terminate open SSE stream")
	}
}

func TestNegativeLimitOffsetAndLoopbackHostValidation(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()

	for _, path := range []string{
		"/api/search?q=tag:inbox&limit=-1",
		"/api/search?q=tag:inbox&offset=-5",
		"/api/contacts/suggest?q=a&limit=-1",
	} {
		w := request(t, h, http.MethodGet, path, nil, nil)
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("GET %s = %d %s, want 422", path, w.Code, w.Body.String())
		}
	}

	validLoopback := []string{"localhost", "localhost:8377", "127.0.0.1", "127.0.0.1:8377", "::1", "[::1]:8377"}
	for _, host := range validLoopback {
		if !isLoopbackHost(host) {
			t.Errorf("isLoopbackHost(%q) = false, want true", host)
		}
	}
	invalidLoopback := []string{"localhost:abc", "127.0.0.1:0", "127.0.0.1:70000", "127.0.0.1:", "evil.example:8377"}
	for _, host := range invalidLoopback {
		if isLoopbackHost(host) {
			t.Errorf("isLoopbackHost(%q) = true, want false", host)
		}
	}
}
