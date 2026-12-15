// unified-mail-mcp serves the unified-mail API as an MCP server (Streamable
// HTTP at /mcp) for claude.ai custom connectors, protected by Authelia OAuth.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/mailmcp"
)

var version = "dev"

func env(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return fallback
}

// readSecret reads a secret file without ever echoing its contents.
func readSecret(path string) (string, error) {
	if path == "" {
		return "", errors.New("--client-secret-file is required unless --insecure-dev-no-auth is set")
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("client secret file: %w", err)
	}
	if st.Mode().Perm()&0o007 != 0 {
		return "", errors.New("client secret file must not be world-accessible")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("client secret file: %w", err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return "", errors.New("client secret file must hold exactly one non-empty line")
	}
	return s, nil
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "error", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	f := flag.NewFlagSet("mail-mcp", flag.ContinueOnError)
	listen := f.String("listen", env("UNIFIED_MAIL_MCP_LISTEN", "127.0.0.1:8396"), "listen address (env UNIFIED_MAIL_MCP_LISTEN)")
	upstream := f.String("upstream", env("UNIFIED_MAIL_MCP_UPSTREAM", "http://127.0.0.1:8377"), "mail-api base URL (env UNIFIED_MAIL_MCP_UPSTREAM)")
	upstreamTimeout := f.Duration("upstream-timeout", 150*time.Second, "per-request timeout for the mail API")
	account := f.String("account", env("UNIFIED_MAIL_MCP_ACCOUNT", ""), "account name that drafts and sends may use (env UNIFIED_MAIL_MCP_ACCOUNT)")
	resource := f.String("resource", env("UNIFIED_MAIL_MCP_RESOURCE", ""), "public MCP URL = OAuth resource/audience (env UNIFIED_MAIL_MCP_RESOURCE)")
	issuer := f.String("issuer", env("UNIFIED_MAIL_MCP_ISSUER", ""), "OIDC issuer URL (env UNIFIED_MAIL_MCP_ISSUER)")
	clientID := f.String("client-id", env("UNIFIED_MAIL_MCP_CLIENT_ID", "mail-mcp-client"), "OAuth client ID tokens must be issued to (env UNIFIED_MAIL_MCP_CLIENT_ID)")
	extraClientIDs := f.String("allowed-client-ids", env("UNIFIED_MAIL_MCP_ALLOWED_CLIENT_IDS", ""), "optional comma-separated additional OAuth client IDs accepted alongside --client-id (env UNIFIED_MAIL_MCP_ALLOWED_CLIENT_IDS)")
	introspectID := f.String("introspection-client-id", env("UNIFIED_MAIL_MCP_INTROSPECTION_CLIENT_ID", "mail-mcp-introspect"), "server-only confidential client used for token introspection (env UNIFIED_MAIL_MCP_INTROSPECTION_CLIENT_ID)")
	secretFile := f.String("client-secret-file", env("UNIFIED_MAIL_MCP_CLIENT_SECRET_FILE", ""), "file holding the introspection client's secret (env UNIFIED_MAIL_MCP_CLIENT_SECRET_FILE)")
	scope := f.String("scope", env("UNIFIED_MAIL_MCP_SCOPE", "mail"), "scope every token must carry (env UNIFIED_MAIL_MCP_SCOPE)")
	advertise := f.String("advertise-scopes", env("UNIFIED_MAIL_MCP_ADVERTISE_SCOPES", "mail offline_access"), "scopes listed in metadata and challenges")
	username := f.String("allowed-username", env("UNIFIED_MAIL_MCP_ALLOWED_USERNAME", ""), "username tokens must belong to (env UNIFIED_MAIL_MCP_ALLOWED_USERNAME)")
	subject := f.String("allowed-subject", env("UNIFIED_MAIL_MCP_ALLOWED_SUBJECT", ""), "Authelia subject (sub) tokens must carry (env UNIFIED_MAIL_MCP_ALLOWED_SUBJECT)")
	origins := f.String("allowed-origins", env("UNIFIED_MAIL_MCP_ALLOWED_ORIGINS", "https://claude.ai,https://claude.com,https://gemini.google.com"), "browser Origins accepted on /mcp")
	devNoAuth := f.Bool("insecure-dev-no-auth", false, "disable OAuth (loopback listen address only) for local testing")
	showVersion := f.Bool("version", false, "print version and exit")
	if err := f.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	up, err := mailmcp.NewUpstream(*upstream, *upstreamTimeout, *account)
	if err != nil {
		return fmt.Errorf("upstream: %w", err)
	}
	cfg := mailmcp.HTTPConfig{Upstream: up, AllowedOrigins: splitList(*origins), Logger: log, Version: version}
	if *devNoAuth {
		if err := mailmcp.CheckLoopback(*listen); err != nil {
			return err
		}
		log.Warn("OAuth DISABLED (--insecure-dev-no-auth); loopback only")
	} else {
		secret, err := readSecret(*secretFile)
		if err != nil {
			return err
		}
		scopes := splitList(*advertise)
		if len(scopes) == 0 || scopes[0] != *scope {
			scopes = append([]string{*scope}, removeString(scopes, *scope)...)
		}
		cfg.Auth, err = mailmcp.NewAuthenticator(mailmcp.AuthConfig{
			Issuer: *issuer, Resource: *resource, Scope: *scope, AdvertiseScopes: scopes,
			ClientID: *clientID, AllowedClientIDs: splitList(*extraClientIDs), IntrospectionClientID: *introspectID, ClientSecret: secret, AllowedUsername: *username, AllowedSubject: *subject,
		})
		if err != nil {
			return fmt.Errorf("auth: %w", err)
		}
	}

	srv := &http.Server{
		Addr:              *listen,
		Handler:           mailmcp.NewHandler(cfg),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      *upstreamTimeout + 30*time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", *listen, "account", *account, "auth", !*devNoAuth, "resource", *resource, "version", version)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

func removeString(list []string, s string) []string {
	out := list[:0:0]
	for _, v := range list {
		if v != s {
			out = append(out, v)
		}
	}
	return out
}
