package mailapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/publicnet"
)

const (
	gmailOAuthAuthURI  = "https://accounts.google.com/o/oauth2/auth"
	gmailOAuthTokenURI = "https://oauth2.googleapis.com/token"
	gmailOAuthFlowTTL  = 15 * time.Minute
	gmailOAuthMaxFlows = 32
	lieerCredsFilename = ".credentials.gmailieer.json"
)

// lieerScopes matches Lieer's Remote.SCOPES so tokens written here are accepted
// directly by `gmi sync` and `gmi send` without re-authorization.
var lieerScopes = []string{
	"https://www.googleapis.com/auth/gmail.readonly",
	"https://www.googleapis.com/auth/gmail.labels",
	"https://www.googleapis.com/auth/gmail.modify",
}

type gmailOAuthClientConfig struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	AuthURI      string   `json:"auth_uri,omitempty"`
	TokenURI     string   `json:"token_uri,omitempty"`
	RedirectURIs []string `json:"redirect_uris,omitempty"`
}

type parsedGmailClient struct {
	Kind string // "web" or "installed"
	gmailOAuthClientConfig
}

type gmailOAuthFlow struct {
	Account     string
	Verifier    string
	RedirectURI string
	ExpiresAt   time.Time
}

type gmailOAuthManager struct {
	mu              sync.Mutex
	flows           map[string]gmailOAuthFlow
	http            *http.Client
	allowUnsafeURIs bool // tests only: allow httptest loopback endpoints
}

func newGmailOAuthManager() *gmailOAuthManager {
	return &gmailOAuthManager{
		flows: make(map[string]gmailOAuthFlow),
		http: publicnet.NewClient(publicnet.ClientConfig{
			Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}),
	}
}

func validateGoogleOAuthURI(raw string, allowedHosts []string, pathPrefix string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must be a plain https URL")
	}
	host := strings.ToLower(u.Hostname())
	if u.Port() != "" {
		return fmt.Errorf("must not specify a custom port")
	}
	allowed := false
	for _, h := range allowedHosts {
		if host == h {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("host %q is not an allowed Google OAuth host", host)
	}
	if pathPrefix != "" && !strings.HasPrefix(u.Path, pathPrefix) {
		return fmt.Errorf("unexpected Google OAuth path %q", u.Path)
	}
	return nil
}

func parseGmailOAuthClient(data []byte) (*parsedGmailClient, error) {
	return parseGmailOAuthClientWithOptions(data, false)
}

func parseGmailOAuthClientWithOptions(data []byte, allowUnsafeURIs bool) (*parsedGmailClient, error) {
	var wrapper struct {
		Web       *gmailOAuthClientConfig `json:"web"`
		Installed *gmailOAuthClientConfig `json:"installed"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return nil, fmt.Errorf("invalid OAuth client JSON: %w", err)
	}
	var out *parsedGmailClient
	switch {
	case wrapper.Web != nil:
		out = &parsedGmailClient{Kind: "web", gmailOAuthClientConfig: *wrapper.Web}
	case wrapper.Installed != nil:
		out = &parsedGmailClient{Kind: "installed", gmailOAuthClientConfig: *wrapper.Installed}
	default:
		return nil, errors.New(`OAuth client JSON must contain a "web" or "installed" object`)
	}
	out.ClientID = strings.TrimSpace(out.ClientID)
	out.ClientSecret = strings.TrimSpace(out.ClientSecret)
	if out.ClientID == "" || out.ClientSecret == "" {
		return nil, errors.New("OAuth client JSON is missing client_id or client_secret")
	}
	out.AuthURI = strings.TrimSpace(out.AuthURI)
	out.TokenURI = strings.TrimSpace(out.TokenURI)
	if out.AuthURI == "" {
		out.AuthURI = gmailOAuthAuthURI
	}
	if out.TokenURI == "" {
		out.TokenURI = gmailOAuthTokenURI
	}
	if !allowUnsafeURIs {
		if err := validateGoogleOAuthURI(out.AuthURI, []string{"accounts.google.com"}, "/o/oauth2/"); err != nil {
			return nil, fmt.Errorf("invalid auth_uri: %w", err)
		}
		if err := validateGoogleOAuthURI(out.TokenURI, []string{"oauth2.googleapis.com", "accounts.google.com", "www.googleapis.com"}, "/"); err != nil {
			return nil, fmt.Errorf("invalid token_uri: %w", err)
		}
	}
	return out, nil
}

func (s *Server) loadGmailClient() (*parsedGmailClient, error) {
	data, err := os.ReadFile(s.Config.GmailOAuthClient)
	if err != nil {
		return nil, err
	}
	return parseGmailOAuthClientWithOptions(data, s.gmailOAuth.allowUnsafeURIs)
}

func isLoopbackHost(hostport string) bool {
	host := strings.TrimSpace(hostport)
	if h, port, err := net.SplitHostPort(host); err == nil {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 1 || n > 65535 {
			return false
		}
		host = h
	}
	host = strings.Trim(host, "[]")
	return strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
}

func (s *Server) gmailRedirectURI(r *http.Request) string {
	if s.Config != nil && s.Config.PublicOrigin != "" {
		return strings.TrimRight(s.Config.PublicOrigin, "/") + "/api/oauth/gmail/callback"
	}
	// Never trust X-Forwarded-Proto or arbitrary Host headers when
	// public_origin is unset: only allow loopback requests for local dev.
	host := strings.TrimSpace(r.Host)
	if host != "" && isLoopbackHost(host) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + host + "/api/oauth/gmail/callback"
	}
	if host == "" && s.Config != nil && s.Config.Port > 0 {
		return fmt.Sprintf("http://127.0.0.1:%d/api/oauth/gmail/callback", s.Config.Port)
	}
	return ""
}

type lieerCredentialsFile struct {
	Token        string   `json:"token"`
	RefreshToken string   `json:"refresh_token"`
	TokenURI     string   `json:"token_uri"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	Scopes       []string `json:"scopes"`
	Expiry       string   `json:"expiry,omitempty"`
}

func (s *Server) lieerCredentialsPath(account *config.Account) string {
	return filepath.Join(s.Config.MailRoot, account.PathSegment, lieerCredsFilename)
}

type gmailAccountOAuthStatus struct {
	Name            string `json:"name"`
	Label           string `json:"label"`
	Address         string `json:"address"`
	Connected       bool   `json:"connected"`
	HasRefreshToken bool   `json:"has_refresh_token"`
	Expiry          string `json:"expiry,omitempty"`
}

type gmailOAuthStatusResponse struct {
	ClientConfigured bool                      `json:"client_configured"`
	ClientType       string                    `json:"client_type,omitempty"`
	ClientPath       string                    `json:"client_path"`
	RedirectURI      string                    `json:"redirect_uri"`
	Accounts         []gmailAccountOAuthStatus `json:"accounts"`
}

func (s *Server) buildGmailOAuthStatus(r *http.Request) gmailOAuthStatusResponse {
	resp := gmailOAuthStatusResponse{
		ClientPath:  s.Config.GmailOAuthClient,
		RedirectURI: s.gmailRedirectURI(r),
		Accounts:    make([]gmailAccountOAuthStatus, 0),
	}
	if client, err := s.loadGmailClient(); err == nil {
		resp.ClientConfigured = true
		resp.ClientType = client.Kind
	}
	type accountSnap struct {
		name      string
		label     string
		address   string
		credsPath string
	}
	s.settingsMu.RLock()
	snaps := make([]accountSnap, 0, len(s.Config.Accounts))
	for _, acct := range s.Config.Accounts {
		if acct.Kind != config.KindLieer {
			continue
		}
		snaps = append(snaps, accountSnap{
			name:      acct.Name,
			label:     acct.Label,
			address:   acct.Address(),
			credsPath: s.lieerCredentialsPath(acct),
		})
	}
	s.settingsMu.RUnlock()
	for _, snap := range snaps {
		item := gmailAccountOAuthStatus{
			Name:    snap.name,
			Label:   snap.label,
			Address: snap.address,
		}
		if raw, err := os.ReadFile(snap.credsPath); err == nil {
			var creds lieerCredentialsFile
			if json.Unmarshal(raw, &creds) == nil && (creds.Token != "" || creds.RefreshToken != "") {
				item.Connected = true
				item.HasRefreshToken = creds.RefreshToken != ""
				item.Expiry = creds.Expiry
			}
		}
		resp.Accounts = append(resp.Accounts, item)
	}
	return resp
}

func (s *Server) gmailOAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	jsonResponse(w, http.StatusOK, s.buildGmailOAuthStatus(r))
}

func (s *Server) putGmailOAuthClient(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "could not read request body")
		return
	}
	// Accept either the raw Google client JSON directly or {"client_json": "..."}.
	candidate := body
	var wrapped struct {
		ClientJSON string `json:"client_json"`
	}
	if json.Unmarshal(body, &wrapped) == nil && strings.TrimSpace(wrapped.ClientJSON) != "" {
		candidate = []byte(wrapped.ClientJSON)
	}
	if _, err := parseGmailOAuthClientWithOptions(candidate, s.gmailOAuth.allowUnsafeURIs); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.Config.GmailOAuthClient), 0o700); err != nil {
		jsonError(w, http.StatusInternalServerError, fmt.Sprintf("prepare client directory: %v", err))
		return
	}
	if err := atomicfile.WriteFile(s.Config.GmailOAuthClient, candidate, 0o600); err != nil {
		jsonError(w, http.StatusInternalServerError, fmt.Sprintf("save OAuth client file: %v", err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonResponse(w, http.StatusOK, s.buildGmailOAuthStatus(r))
}

func randomToken(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *Server) gmailOAuthStart(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	var accountName string
	if field, present := raw["account"]; !present || json.Unmarshal(field, &accountName) != nil || strings.TrimSpace(accountName) == "" {
		jsonError(w, http.StatusBadRequest, "account is required")
		return
	}
	account := s.Config.AccountByName(accountName)
	if account == nil || account.Kind != config.KindLieer {
		jsonError(w, http.StatusBadRequest, fmt.Sprintf("account %q is not a Gmail (lieer) account", accountName))
		return
	}
	client, err := s.loadGmailClient()
	if err != nil {
		jsonError(w, http.StatusPreconditionFailed, fmt.Sprintf("Gmail OAuth client file is not configured (%s): %v", s.Config.GmailOAuthClient, err))
		return
	}
	state, err := randomToken(32)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not generate OAuth state")
		return
	}
	verifier, err := randomToken(32)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not generate PKCE verifier")
		return
	}
	redirectURI := s.gmailRedirectURI(r)
	if redirectURI == "" {
		jsonError(w, http.StatusPreconditionFailed, "public_origin must be set in your instance config before starting browser Gmail sign-in")
		return
	}
	now := s.now()
	s.gmailOAuth.mu.Lock()
	for k, flow := range s.gmailOAuth.flows {
		if now.After(flow.ExpiresAt) {
			delete(s.gmailOAuth.flows, k)
		}
	}
	if len(s.gmailOAuth.flows) >= gmailOAuthMaxFlows {
		s.gmailOAuth.mu.Unlock()
		jsonError(w, http.StatusTooManyRequests, "too many pending Gmail sign-ins; wait a few minutes and try again")
		return
	}
	s.gmailOAuth.flows[state] = gmailOAuthFlow{
		Account:     account.Name,
		Verifier:    verifier,
		RedirectURI: redirectURI,
		ExpiresAt:   now.Add(gmailOAuthFlowTTL),
	}
	s.gmailOAuth.mu.Unlock()

	authURL, err := url.Parse(client.AuthURI)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "invalid OAuth auth_uri")
		return
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", client.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", strings.Join(lieerScopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", pkceS256(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	if addr := account.Address(); addr != "" {
		q.Set("login_hint", addr)
	}
	authURL.RawQuery = q.Encode()

	w.Header().Set("Cache-Control", "no-store")
	jsonResponse(w, http.StatusOK, map[string]string{
		"authorize_url": authURL.String(),
		"redirect_uri":  redirectURI,
	})
}

func (s *Server) gmailOAuthCallback(w http.ResponseWriter, r *http.Request) {
	redirectResult := func(status, account, detail string) {
		q := url.Values{"gmail_oauth": {status}}
		if account != "" {
			q.Set("account", account)
		}
		if detail != "" {
			q.Set("detail", detail)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, "/settings?"+q.Encode(), http.StatusSeeOther)
	}

	state := r.URL.Query().Get("state")
	if state == "" {
		redirectResult("error", "", "Missing OAuth state parameter")
		return
	}
	s.gmailOAuth.mu.Lock()
	flow, ok := s.gmailOAuth.flows[state]
	if ok {
		delete(s.gmailOAuth.flows, state)
	}
	s.gmailOAuth.mu.Unlock()
	if !ok || s.now().After(flow.ExpiresAt) {
		redirectResult("error", "", "Sign-in session expired or unknown; try again from Settings")
		return
	}

	if oauthErr := r.URL.Query().Get("error"); oauthErr != "" {
		desc := r.URL.Query().Get("error_description")
		if desc == "" {
			desc = oauthErr
		}
		redirectResult("error", flow.Account, desc)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		redirectResult("error", flow.Account, "Google did not return an authorization code")
		return
	}

	account := s.Config.AccountByName(flow.Account)
	if account == nil || account.Kind != config.KindLieer {
		redirectResult("error", flow.Account, "Account is no longer configured")
		return
	}
	client, err := s.loadGmailClient()
	if err != nil {
		redirectResult("error", flow.Account, "Gmail OAuth client file could not be loaded")
		return
	}

	creds, err := s.exchangeGmailCode(r.Context(), client, code, flow.Verifier, flow.RedirectURI, account)
	if err != nil {
		redirectResult("error", flow.Account, err.Error())
		return
	}
	credsPath := s.lieerCredentialsPath(account)
	if err := s.withMutationLockContext(r.Context(), func() error {
		if err := os.MkdirAll(filepath.Dir(credsPath), 0o700); err != nil {
			return fmt.Errorf("create account dir: %v", err)
		}
		if err := atomicfile.WriteJSON(credsPath, creds, 0o600); err != nil {
			return fmt.Errorf("save credentials: %v", err)
		}
		return nil
	}); err != nil {
		redirectResult("error", flow.Account, err.Error())
		return
	}
	s.triggerSync(account.Name)
	redirectResult("ok", account.Name, "")
}

func (s *Server) exchangeGmailCode(ctx context.Context, client *parsedGmailClient, code, verifier, redirectURI string, account *config.Account) (*lieerCredentialsFile, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {client.ClientID},
		"client_secret": {client.ClientSecret},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, client.TokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	httpClient := s.gmailOAuth.http
	if httpClient == nil {
		httpClient = publicnet.NewClient(publicnet.ClientConfig{
			Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		})
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contacting Google token endpoint failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("reading token response: %v", err)
	}
	var tokenResp struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		ExpiresIn        int64  `json:"expires_in"`
		Scope            string `json:"scope"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("invalid token response (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || tokenResp.Error != "" {
		msg := tokenResp.ErrorDescription
		if msg == "" {
			msg = tokenResp.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("Google rejected token exchange: %s", msg)
	}
	if tokenResp.AccessToken == "" {
		return nil, errors.New("Google returned no access token")
	}

	refreshToken := tokenResp.RefreshToken
	if refreshToken == "" {
		// Preserve an existing refresh token if Google omitted one on re-consent.
		if raw, err := os.ReadFile(s.lieerCredentialsPath(account)); err == nil {
			var existing lieerCredentialsFile
			if json.Unmarshal(raw, &existing) == nil && existing.RefreshToken != "" {
				refreshToken = existing.RefreshToken
			}
		}
	}
	if refreshToken == "" {
		return nil, errors.New("Google did not grant a refresh token; revoke app access in your Google Account and try again")
	}

	scopes := lieerScopes
	if fields := strings.Fields(tokenResp.Scope); len(fields) > 0 {
		scopes = fields
	}
	expiry := ""
	if tokenResp.ExpiresIn > 0 {
		expiry = s.now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format("2006-01-02T15:04:05Z")
	}
	return &lieerCredentialsFile{
		Token:        tokenResp.AccessToken,
		RefreshToken: refreshToken,
		TokenURI:     client.TokenURI,
		ClientID:     client.ClientID,
		ClientSecret: client.ClientSecret,
		Scopes:       scopes,
		Expiry:       expiry,
	}, nil
}
