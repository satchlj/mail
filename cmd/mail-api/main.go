package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/mailapi"
	"github.com/satchlj/mail/internal/notmuch"
)

func main() {
	var configPath, listen, webRoot, modeText, syncBinary, contactsHelper, pdfBrowser string
	flag.StringVar(&configPath, "config", "", "instance JSON (defaults to UNIFIED_MAIL_CONFIG)")
	flag.StringVar(&listen, "listen", "", "listen address (defaults to 127.0.0.1:<config port>)")
	flag.StringVar(&webRoot, "web-root", "", "static frontend root (defaults to web/build beside repository)")
	flag.StringVar(&modeText, "mode", "normal", "normal or shadow-readonly")
	flag.StringVar(&syncBinary, "sync-binary", "", "mail-sync executable (defaults to ~/.local/bin/mail-sync, sibling binary, or PATH)")
	flag.StringVar(&contactsHelper, "contacts-helper", "", "native Contacts helper executable (optional)")
	flag.StringVar(&pdfBrowser, "pdf-browser", "", "Chrome/Chromium executable for PDF exports (default: discover Google Chrome, Chromium, or a Playwright headless shell)")
	flag.Parse()
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal(err)
	}
	mode := mailapi.Mode(modeText)
	if mode != mailapi.ModeNormal && mode != mailapi.ModeShadowReadonly {
		fatal(fmt.Errorf("invalid --mode %q (want normal or shadow-readonly)", modeText))
	}
	if listen == "" {
		listen = fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	}
	if webRoot == "" {
		webRoot = defaultWebRoot()
	}
	nm := notmuch.NewClient(cfg.NotmuchConfig, nil)
	syncConfigPath := configPath
	if syncConfigPath == "" {
		syncConfigPath = os.Getenv(config.EnvConfig)
	}
	api, err := mailapi.New(cfg, nm, webRoot, mode, mailapi.Options{
		SyncBinary: syncBinary, SyncConfigPath: syncConfigPath, ContactsHelper: contactsHelper,
		PDFBrowser: pdfBrowser,
	})
	if err != nil {
		fatal(err)
	}
	server := &http.Server{Addr: listen, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		// Close SSE streams first so server.Shutdown does not wait out 15s on
		// open tabs, then close the HTTP listener and drain in-flight requests
		// before stopping the debounced sync scheduler.
		api.StopEvents()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
		done := make(chan struct{})
		go func() {
			api.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-shutdownCtx.Done():
		}
	}()
	fmt.Fprintf(os.Stderr, "unified-mail-api-go listening on %s (%s)\n", listen, mode)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fatal(err)
	}
}
func defaultWebRoot() string {
	cwd, _ := os.Getwd()
	candidates := []string{
		filepath.Join(cwd, "web", "build"),
		filepath.Join(cwd, "..", "web", "build"),
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "..", "..", "web", "build"))
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return filepath.Clean(candidate)
		}
	}
	return filepath.Clean(candidates[0])
}
func fatal(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
