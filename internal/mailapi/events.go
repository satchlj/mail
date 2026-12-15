package mailapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/satchlj/mail/internal/notmuch"
)

// GET /api/events is a server-sent-events stream that tells the web app the
// moment the mail revision changes, so an open page doesn't have to poll for
// it. One shared watcher reads notmuch's revision every eventsPollInterval
// while at least one stream is open, and stops when the last one closes.
//
// Events: "revision" with the same JSON as GET /api/revision. A comment line
// every eventsHeartbeat keeps proxies from timing the stream out.

var (
	eventsPollInterval = 2 * time.Second
	eventsHeartbeat    = 25 * time.Second
)

type revisionHub struct {
	mu     sync.Mutex
	subs   map[chan notmuch.Revision]struct{}
	latest *notmuch.Revision
	stop   context.CancelFunc
}

// subscribe registers a stream and starts the watcher if it is the first.
// The returned function unregisters it and stops the watcher after the last.
func (h *revisionHub) subscribe(read func(context.Context) (notmuch.Revision, error)) (chan notmuch.Revision, func()) {
	ch := make(chan notmuch.Revision, 1)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[chan notmuch.Revision]struct{}{}
	}
	h.subs[ch] = struct{}{}
	if h.stop == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.stop = cancel
		go h.watch(ctx, read)
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subs, ch)
		if len(h.subs) == 0 && h.stop != nil {
			h.stop()
			h.stop = nil
			h.latest = nil
		}
	}
}

func (h *revisionHub) watch(ctx context.Context, read func(context.Context) (notmuch.Revision, error)) {
	t := time.NewTicker(eventsPollInterval)
	defer t.Stop()
	for {
		if rev, err := read(ctx); err == nil {
			h.publish(ctx, rev)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// publish sends rev to every stream if it differs from the last one sent. Each
// stream holds at most the newest revision; a slow reader skips stale ones.
func (h *revisionHub) publish(ctx context.Context, rev notmuch.Revision) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ctx.Err() != nil || (h.latest != nil && *h.latest == rev) {
		return
	}
	h.latest = &rev
	for ch := range h.subs {
		select {
		case <-ch:
		default:
		}
		ch <- rev
	}
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	// The front proxy (nginx) must pass events through as they are written.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	var last *notmuch.Revision
	send := func(rev notmuch.Revision) error {
		if last != nil && *last == rev {
			return nil // already sent (the opening read and the watcher can agree)
		}
		last = &rev
		data, err := json.Marshal(rev)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: revision\ndata: %s\n\n", data); err != nil {
			return err
		}
		return rc.Flush()
	}

	ch, done := s.revisions.subscribe(s.revisionValue)
	defer done()
	if _, err := io.WriteString(w, "retry: 5000\n\n"); err != nil {
		return
	}
	// The current revision first, so the page starts from a known point.
	if rev, err := s.revisionValue(r.Context()); err == nil {
		if send(rev) != nil {
			return
		}
	} else if rc.Flush() != nil {
		return
	}

	heartbeat := time.NewTicker(eventsHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.sseStopped:
			return
		case rev := <-ch:
			if send(rev) != nil {
				return
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
	}
}
