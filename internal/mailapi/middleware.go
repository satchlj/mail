package mailapi

import (
	"bytes"
	"compress/gzip"
	"mime"
	"net/http"
	"strings"
	"sync"
)

func (s *Server) shadowGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Mode == ModeShadowReadonly && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			w.Header().Set("Allow", "GET, HEAD, OPTIONS")
			jsonError(w, 405, "Method Not Allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := false
		for _, o := range s.Config.NativeOrigins {
			if origin == o {
				allowed = true
				break
			}
		}
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
				w.Header().Set("Access-Control-Allow-Headers", "authorization, content-type")
				w.WriteHeader(200)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// defaultBodyLimit caps request bodies on all JSON/form endpoints. Only
// /api/send accepts multipart attachments and enforces its own higher 64 MiB
// limit via http.MaxBytesReader.
func defaultBodyLimit(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil && r.URL.Path != "/api/send" {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(nil)
	},
}

func isIncompressibleContentType(ct string) bool {
	if ct == "" {
		return false
	}
	media, _, err := mime.ParseMediaType(ct)
	if err != nil {
		media = strings.TrimSpace(strings.Split(ct, ";")[0])
	}
	media = strings.ToLower(media)
	if media == "text/event-stream" ||
		media == "application/pdf" ||
		media == "application/zip" ||
		media == "application/gzip" ||
		media == "application/x-gzip" ||
		media == "application/octet-stream" {
		return true
	}
	if strings.HasPrefix(media, "image/") && media != "image/svg+xml" {
		return true
	}
	if strings.HasPrefix(media, "video/") || strings.HasPrefix(media, "audio/") {
		return true
	}
	return false
}

func skipGzipPath(path string) bool {
	return path == "/api/events" ||
		strings.Contains(path, "/part/") ||
		strings.HasSuffix(path, "/export")
}

// streamingGzipWriter buffers at most `min` bytes to decide whether to enable
// streaming gzip, then writes directly to the underlying writer or gzip stream.
// It implements Flush() and Unwrap() so streaming handlers (SSE, etc.) never
// break even if they pass through this wrapper.
type streamingGzipWriter struct {
	w       http.ResponseWriter
	min     int
	status  int
	decided bool
	useGzip bool
	gz      *gzip.Writer
	buf     bytes.Buffer
}

func (g *streamingGzipWriter) Header() http.Header { return g.w.Header() }

func (g *streamingGzipWriter) Unwrap() http.ResponseWriter { return g.w }

func (g *streamingGzipWriter) WriteHeader(code int) {
	if g.decided {
		return
	}
	if g.status == 0 {
		g.status = code
	}
	// Never compress no-body statuses, already-encoded responses, or binary/SSE types.
	if code == http.StatusNoContent || code == http.StatusNotModified ||
		g.w.Header().Get("Content-Encoding") != "" ||
		isIncompressibleContentType(g.w.Header().Get("Content-Type")) {
		g.commitRaw()
	}
}

func (g *streamingGzipWriter) commitRaw() {
	if g.decided {
		return
	}
	g.decided = true
	g.useGzip = false
	if g.status == 0 {
		g.status = http.StatusOK
	}
	g.w.WriteHeader(g.status)
	if g.buf.Len() > 0 {
		_, _ = g.w.Write(g.buf.Bytes())
		g.buf.Reset()
	}
}

func (g *streamingGzipWriter) commitGzip() error {
	if g.decided {
		return nil
	}
	g.decided = true
	g.useGzip = true
	if g.status == 0 {
		g.status = http.StatusOK
	}
	h := g.w.Header()
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	h.Del("Content-Length")
	g.w.WriteHeader(g.status)
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.w)
	g.gz = gz
	if g.buf.Len() > 0 {
		_, err := g.gz.Write(g.buf.Bytes())
		g.buf.Reset()
		return err
	}
	return nil
}

func (g *streamingGzipWriter) Write(p []byte) (int, error) {
	if g.status == 0 {
		g.status = http.StatusOK
	}
	if !g.decided {
		ct := g.w.Header().Get("Content-Type")
		if ct == "" {
			sample := p
			if g.buf.Len() > 0 {
				sample = append(append([]byte(nil), g.buf.Bytes()...), p...)
			}
			if len(sample) > 0 {
				ct = http.DetectContentType(sample)
				g.w.Header().Set("Content-Type", ct)
			}
		}
		if g.w.Header().Get("Content-Encoding") != "" ||
			isIncompressibleContentType(ct) ||
			g.status == http.StatusNoContent || g.status == http.StatusNotModified {
			g.commitRaw()
			return g.w.Write(p)
		}
		if g.buf.Len()+len(p) < g.min {
			return g.buf.Write(p)
		}
		if err := g.commitGzip(); err != nil {
			return 0, err
		}
		return g.gz.Write(p)
	}
	if g.useGzip {
		return g.gz.Write(p)
	}
	return g.w.Write(p)
}

func (g *streamingGzipWriter) Flush() {
	if !g.decided {
		g.commitRaw()
	} else if g.useGzip && g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *streamingGzipWriter) Close() {
	if !g.decided {
		if g.status != 0 || g.buf.Len() > 0 {
			g.commitRaw()
		}
		return
	}
	if g.useGzip && g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(nil)
		gzipWriterPool.Put(g.gz)
		g.gz = nil
	}
}

func gzipAtLeast(min int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") ||
				r.Method == http.MethodHead ||
				strings.Contains(r.Header.Get("Accept"), "text/event-stream") ||
				skipGzipPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			gw := &streamingGzipWriter{w: w, min: min}
			defer gw.Close()
			next.ServeHTTP(gw, r)
		})
	}
}
