// push-relay is an optional stateless FCM wake-up relay for self-hosted
// instances using a public Android APK without their own Firebase credentials.
// It forwards only an opaque {"kind":"new_mail","thread_id":"..."} data
// message; no sender, subject, or message body is accepted or logged.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/push"
	"golang.org/x/time/rate"
)

type relayHandler struct {
	send       func(ctx context.Context, token, threadID string) (int, error)
	trustProxy bool
	mu         sync.Mutex
	clients    map[string]*clientLimiter
	log        *slog.Logger
}

const maxRelayClients = 4096

type clientLimiter struct {
	lim      *rate.Limiter
	lastSeen time.Time
}

func (h *relayHandler) allow(ip string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.clients == nil {
		h.clients = make(map[string]*clientLimiter)
	}
	if c, ok := h.clients[ip]; ok {
		c.lastSeen = now
		return c.lim.Allow()
	}
	if len(h.clients) >= maxRelayClients {
		for k, v := range h.clients {
			if now.Sub(v.lastSeen) > 10*time.Minute {
				delete(h.clients, k)
			}
		}
		// Enforce hard cap even under a high-cardinality IP flood by evicting
		// the oldest tracked client.
		for len(h.clients) >= maxRelayClients {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range h.clients {
				if oldestKey == "" || v.lastSeen.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.lastSeen
				}
			}
			if oldestKey == "" {
				break
			}
			delete(h.clients, oldestKey)
		}
	}
	// 2 pushes/sec steady, burst of 20 per IP.
	c := &clientLimiter{lim: rate.NewLimiter(rate.Limit(2), 20), lastSeen: now}
	h.clients[ip] = c
	return c.lim.Allow()
}

func (h *relayHandler) clientIP(r *http.Request) string {
	if h.trustProxy {
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if ip := net.ParseIP(cand); ip != nil {
					return ip.String()
				}
			}
		}
	}
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	return ip
}

func (h *relayHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return
	}
	if r.URL.Path != "/push" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.allow(h.clientIP(r)) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Token    string `json:"token"`
		ThreadID string `json:"thread_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Token) == "" {
		http.Error(w, "token is required", http.StatusBadRequest)
		return
	}
	status, err := h.send(r.Context(), req.Token, req.ThreadID)
	if err != nil && h.log != nil {
		h.log.Warn("relay push failed", "status", status, "error", err.Error())
	}
	w.WriteHeader(status)
}

func main() {
	var listen, creds string
	var trustProxy bool
	flag.StringVar(&listen, "listen", "127.0.0.1:8399", "listen address")
	flag.StringVar(&creds, "firebase-credentials", os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"), "Firebase service account JSON path")
	flag.BoolVar(&trustProxy, "trust-proxy", false, "trust X-Real-IP / X-Forwarded-For from a local reverse proxy for rate limiting")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	sender, err := push.NewRelaySender(creds, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "push-relay: %v\n", err)
		os.Exit(1)
	}
	srv := &http.Server{
		Addr:              listen,
		Handler:           &relayHandler{send: sender.SendWakeup, trustProxy: trustProxy, log: log},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("listening", "addr", listen)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "push-relay: %v\n", err)
		os.Exit(1)
	}
}
