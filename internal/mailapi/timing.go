package mailapi

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
)

// unmatchedRoute is what Python reports when routing never picked a template.
const unmatchedRoute = "/api/unmatched"

// requestTiming logs one mail_request record per /api/ request. Field order,
// formatting, and the Python spelling of complete match server/request_timing.py
// so one log parser reads both implementations during the cutover, and it logs
// no URL, query string, payload, or credential.
func requestTiming(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		started := time.Now()
		id := safeRequestID(chimw.GetReqID(r.Context()))
		timed := &timingWriter{ResponseWriter: w, id: id, started: started, status: http.StatusInternalServerError}
		complete := false
		defer func() {
			// chi fills the route template in only after routing, and only the
			// template is safe to log: a raw path or query can carry a message ID
			// or search text.
			// "/api/*" is the subrouter's own fallback, not a registered route;
			// the registered wildcard "/api/draft/*" stays reported as itself.
			route := unmatchedRoute
			if routeCtx := chi.RouteContext(r.Context()); routeCtx != nil {
				if pattern := routeCtx.RoutePattern(); pattern != "" && pattern != "/api/*" {
					route = pattern
				}
			}
			log.Printf("mail_request time=%s id=%s method=%s route=%s status=%d duration_ms=%.1f complete=%s",
				time.Now().UTC().Format("2006-01-02T15:04:05.000-07:00"), id, r.Method, route,
				timed.status, milliseconds(time.Since(started)), pythonBool(complete))
		}()
		next.ServeHTTP(timed, r)
		// A handler that returns without writing leaves net/http to send 200. A
		// panic never reaches here, so it is logged incomplete with the Python
		// default status and re-raised to Recoverer.
		if !timed.wroteHeader {
			timed.status = http.StatusOK
		}
		complete = true
	})
}

// timingWriter records the response status and stamps the correlation headers
// as they go out, so Server-Timing measures work up to the response headers
// while the logged duration also covers producing and sending the body.
type timingWriter struct {
	http.ResponseWriter
	id          string
	started     time.Time
	status      int
	wroteHeader bool
}

func (w *timingWriter) WriteHeader(status int) {
	if w.wroteHeader {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.status = status
	w.wroteHeader = true
	w.Header().Set("X-Request-ID", w.id)
	w.Header().Set("Server-Timing", fmt.Sprintf("app;dur=%.1f", milliseconds(time.Since(w.started))))
	w.ResponseWriter.WriteHeader(status)
}

func (w *timingWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *timingWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *timingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func milliseconds(elapsed time.Duration) float64 {
	return float64(elapsed.Nanoseconds()) / float64(time.Millisecond)
}

func pythonBool(value bool) string {
	if value {
		return "True"
	}
	return "False"
}

// safeRequestID keeps the record one parseable line. Python always generated
// its own hex ID; chi adopts a client-supplied X-Request-ID, so the value that
// reaches the log is constrained here instead.
func safeRequestID(id string) string {
	if id == "" {
		return "-"
	}
	if len(id) > 128 {
		id = id[:128]
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
			return r
		case strings.ContainsRune(".-_/", r):
			return r
		}
		return '_'
	}, id)
}
