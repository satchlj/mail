package mailmcp

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPConfig wires the MCP server into an HTTP handler.
type HTTPConfig struct {
	Upstream       *Upstream
	Auth           *Authenticator // nil only in insecure dev mode
	AllowedOrigins []string       // browser Origins accepted on /mcp (none = reject any Origin)
	Logger         *slog.Logger
	Version        string
}

// MCPPath is where the Streamable HTTP endpoint is mounted.
const MCPPath = "/mcp"

// NewHandler returns the HTTP handler: /mcp (MCP Streamable HTTP, stateless,
// JSON responses), the RFC 9728 metadata routes, and /healthz.
func NewHandler(cfg HTTPConfig) http.Handler {
	server := NewServer(cfg.Upstream, cfg.Logger, cfg.Version)
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// Behind nginx every request arrives over loopback with the public
		// Host header; bearer auth, not Host checks, protects that mode.
		DisableLocalhostProtection: cfg.Auth != nil,
		MaxRequestBodyBytes:        4 << 20,
	})
	var mcpHandler http.Handler = streamable
	logAuth := func(r *http.Request, status int, outcome string) {
		if status != 200 {
			cfg.Logger.Info("mcp_auth", "status", status, "outcome", outcome, "method", r.Method)
		}
	}
	if cfg.Auth != nil {
		mcpHandler = cfg.Auth.Middleware(logAuth)(mcpHandler)
	}
	mcpHandler = originGuard(cfg.AllowedOrigins, cfg.Logger)(mcpHandler)

	mux := http.NewServeMux()
	mux.Handle(MCPPath, mcpHandler)
	if cfg.Auth != nil {
		meta := cfg.Auth.MetadataHandler()
		mux.Handle("/.well-known/oauth-protected-resource", meta)
		mux.Handle("/.well-known/oauth-protected-resource"+MCPPath, meta)
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})
	return requestLog(cfg.Logger, mux)
}

// originGuard rejects browser requests from unexpected origins (DNS
// rebinding / cross-site use). Server-to-server clients send no Origin.
func originGuard(allowed []string, log *slog.Logger) func(http.Handler) http.Handler {
	set := map[string]bool{}
	for _, o := range allowed {
		set[strings.TrimRight(o, "/")] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if o := r.Header.Get("Origin"); o != "" && !set[o] {
				log.Info("mcp_origin_rejected")
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = 200
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// requestLog records method, path, status and duration only: no query
// strings, headers, bodies or client-supplied identifiers.
func requestLog(log *slog.Logger, next http.Handler) http.Handler {
	known := map[string]bool{MCPPath: true, "/healthz": true, "/.well-known/oauth-protected-resource": true, "/.well-known/oauth-protected-resource" + MCPPath: true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		path := r.URL.Path
		if !known[path] {
			path = "other"
		}
		if path == "/healthz" {
			return
		}
		log.Info("http_request", "method", r.Method, "path", path, "status", rec.status, "duration_ms", time.Since(start).Milliseconds())
	})
}

// CheckLoopback returns an error unless addr (host:port) binds only a
// loopback interface. Used to keep --insecure-dev-no-auth local.
func CheckLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("insecure dev mode may only listen on a loopback address literal (127.0.0.1 or ::1)")
	}
	return nil
}
