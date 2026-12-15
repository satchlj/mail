package mailapi

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// nextEvent reads lines until a complete "revision" event and returns its data.
func nextEvent(t *testing.T, lines *bufio.Scanner) string {
	t.Helper()
	event := ""
	for lines.Scan() {
		line := lines.Text()
		switch {
		case line == "event: revision":
			event = "revision"
		case event == "revision" && strings.HasPrefix(line, "data: "):
			return strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatalf("stream ended: %v", lines.Err())
	return ""
}

func TestEventsStreamsRevisionChanges(t *testing.T) {
	old := eventsPollInterval
	eventsPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { eventsPollInterval = old })

	s, _ := testServer(t, ModeNormal)
	dir := t.TempDir()
	revFile := filepath.Join(dir, "rev")
	if err := os.WriteFile(revFile, []byte("5"), 0644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "notmuch")
	body := "#!/bin/sh\nprintf '1\\tuuid\\t%s\\n' \"$(cat " + revFile + ")\"\n"
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	s.Notmuch.Binary = script

	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	// Browsers send this too; the gzip middleware must not buffer the stream.
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	if enc := res.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("stream was encoded as %q", enc)
	}
	lines := bufio.NewScanner(res.Body)

	if got := nextEvent(t, lines); !strings.Contains(got, `"revision":5`) {
		t.Fatalf("first event %s", got)
	}
	if err := os.WriteFile(revFile, []byte("6"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := nextEvent(t, lines); !strings.Contains(got, `"revision":6`) {
		t.Fatalf("second event %s", got)
	}

	// Closing the last stream stops the shared watcher.
	cancel()
	res.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.revisions.mu.Lock()
		stopped := s.revisions.stop == nil && len(s.revisions.subs) == 0
		s.revisions.mu.Unlock()
		if stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher still running after the stream closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
