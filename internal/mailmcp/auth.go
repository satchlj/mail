package mailmcp

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// AuthConfig describes the OAuth 2.0 protected resource. Every access token
// must be an RS256 at+jwt signed by the issuer's JWKS with this resource as
// audience and an allowed client_id, AND an authenticated introspection
// call (never cached, so revocation is immediate) must report it active with
// the same audience, client, issuer and subject, a bearer type, a live
// expiry, and the required scope. On top of that the user is pinned.
type AuthConfig struct {
	Issuer          string // e.g. https://auth.example.com
	Resource        string // e.g. https://mail.example.com/mcp
	ResourceName    string
	Scope           string   // required scope, e.g. unified-mail
	AdvertiseScopes []string // scopes_supported / challenge scope (Scope first)
	ClientID        string   // primary client ID tokens may be issued to
	AllowedClientIDs []string // optional additional allowed client IDs (e.g. secondary connectors)
	// IntrospectionClientID and ClientSecret are the server-only confidential
	// client used to call the introspection endpoint. Authelia lets one client
	// introspect tokens issued to another, so ClientID can be a public client.
	// An empty IntrospectionClientID means ClientID itself.
	IntrospectionClientID string
	ClientSecret          string
	AllowedUsername       string // introspection "username" must equal this (if set)
	AllowedSubject        string // token "sub" must equal this (if set)
	HTTPClient            *http.Client
	Now                   func() time.Time
}

// Authenticator validates bearer tokens for the MCP endpoint.
type Authenticator struct {
	cfg            AuthConfig
	allowedClients map[string]bool
	metadataURL    string
	jwksURL        string
	introURL       string

	mu          sync.Mutex
	keys        map[string]*rsa.PublicKey
	fetchedAt   time.Time
	refreshDone chan struct{}
	refreshErr  error
}

const jwksLifespan = 300 * time.Second

// MetadataURL returns the RFC 9728 metadata URL for a resource URL:
// https://host/mcp -> https://host/.well-known/oauth-protected-resource/mcp.
func MetadataURL(resource string) (string, error) {
	u, err := url.Parse(resource)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("resource must be an https URL without query, fragment or credentials")
	}
	path := strings.TrimRight(u.Path, "/")
	return u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource" + path, nil
}

// NewAuthenticator checks the configuration and returns an Authenticator.
func NewAuthenticator(cfg AuthConfig) (*Authenticator, error) {
	iss, err := url.Parse(cfg.Issuer)
	if err != nil || iss.Scheme != "https" || iss.Host == "" || iss.RawQuery != "" || iss.Fragment != "" {
		return nil, errors.New("issuer must be an https URL")
	}
	meta, err := MetadataURL(cfg.Resource)
	if err != nil {
		return nil, err
	}
	if cfg.Scope == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("scope, client ID and introspection client secret are required")
	}
	if cfg.IntrospectionClientID == "" {
		cfg.IntrospectionClientID = cfg.ClientID
	}
	if cfg.AllowedUsername == "" && cfg.AllowedSubject == "" {
		return nil, errors.New("an allowed username or subject is required")
	}
	if len(cfg.AdvertiseScopes) == 0 {
		cfg.AdvertiseScopes = []string{cfg.Scope}
	}
	if cfg.HTTPClient == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		cfg.HTTPClient = &http.Client{Transport: t, Timeout: 5 * time.Second}
	}
	// Never follow redirects with client credentials attached.
	hc := *cfg.HTTPClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.HTTPClient = &hc
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ResourceName == "" {
		cfg.ResourceName = "Unified Mail"
	}
	allowedClients := map[string]bool{cfg.ClientID: true}
	for _, cid := range cfg.AllowedClientIDs {
		if cid = strings.TrimSpace(cid); cid != "" {
			allowedClients[cid] = true
		}
	}
	base := strings.TrimRight(cfg.Issuer, "/")
	return &Authenticator{
		cfg:            cfg,
		allowedClients: allowedClients,
		metadataURL:    meta,
		jwksURL:        base + "/jwks.json",
		introURL:       base + "/api/oidc/introspection",
	}, nil
}

// Metadata is the protected resource metadata document (RFC 9728).
func (a *Authenticator) Metadata() map[string]any {
	return map[string]any{
		"resource":                 a.cfg.Resource,
		"resource_name":            a.cfg.ResourceName,
		"authorization_servers":    []string{strings.TrimRight(a.cfg.Issuer, "/")},
		"scopes_supported":         a.cfg.AdvertiseScopes,
		"bearer_methods_supported": []string{"header"},
	}
}

// MetadataHandler serves Metadata as JSON.
func (a *Authenticator) MetadataHandler() http.Handler {
	body, _ := json.Marshal(a.Metadata())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(body)
	})
}

// Challenge is the WWW-Authenticate value for a failed request.
func (a *Authenticator) Challenge(status int, outcome string) string {
	fields := []string{`Bearer realm="unified-mail"`, `resource_metadata="` + a.metadataURL + `"`, `scope="` + strings.Join(a.cfg.AdvertiseScopes, " ") + `"`}
	if status == http.StatusForbidden {
		fields = append(fields, `error="insufficient_scope"`)
	} else if outcome != "missing_bearer" {
		fields = append(fields, `error="invalid_token"`)
	}
	return strings.Join(fields, ", ")
}

// Authenticate returns an HTTP status (200, 401, 403 or 503) and a
// non-sensitive outcome label. It never caches a positive result.
func (a *Authenticator) Authenticate(ctx context.Context, header string) (int, string) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		if header == "" {
			return 401, "missing_bearer"
		}
		return 401, "invalid_token"
	}
	token := parts[1]
	if len(token) < 1 || len(token) > 8192 {
		return 401, "invalid_token"
	}
	signed, status, outcome := a.verifyJWT(ctx, token)
	if status != 200 {
		return status, outcome
	}
	claims, err := a.introspect(ctx, token)
	if err != nil {
		// Distinguish authorization-server unavailability from a bad token.
		return 503, "authorization_server_unavailable"
	}
	if active, _ := claims["active"].(bool); !active {
		return 401, "invalid_token"
	}
	if !audienceContains(claims["aud"], a.cfg.Resource) {
		return 401, "wrong_audience"
	}
	if cid, _ := claims["client_id"].(string); cid != signed["client_id"] {
		return 401, "wrong_client"
	}
	if iss, ok := claims["iss"]; ok {
		if s, _ := iss.(string); strings.TrimRight(s, "/") != strings.TrimRight(a.cfg.Issuer, "/") {
			return 401, "wrong_issuer"
		}
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return 401, "missing_subject"
	}
	if sub != signed["sub"] {
		return 401, "wrong_subject"
	}
	if a.cfg.AllowedSubject != "" && sub != a.cfg.AllowedSubject {
		return 401, "user_not_allowed"
	}
	if a.cfg.AllowedUsername != "" {
		if u, _ := claims["username"].(string); u != a.cfg.AllowedUsername {
			return 401, "user_not_allowed"
		}
	}
	if tt, ok := claims["token_type"]; ok {
		if s, _ := tt.(string); !strings.EqualFold(s, "bearer") {
			return 401, "wrong_token_type"
		}
	}
	now := float64(a.cfg.Now().Unix())
	exp, ok := claims["exp"].(float64)
	if !ok || !(now < exp) {
		return 401, "expired_token"
	}
	if nbf, ok := claims["nbf"]; ok {
		if v, isNum := nbf.(float64); !isNum || v > now {
			return 401, "not_yet_valid"
		}
	}
	scope, _ := claims["scope"].(string)
	if !containsField(scope, a.cfg.Scope) {
		return 403, "insufficient_scope"
	}
	return 200, "oauth_bearer"
}

func containsField(list, want string) bool {
	for _, s := range strings.Fields(list) {
		if s == want {
			return true
		}
	}
	return false
}

func audienceContains(v any, want string) bool {
	switch aud := v.(type) {
	case string:
		return aud == want
	case []any:
		for _, x := range aud {
			if s, _ := x.(string); s == want {
				return true
			}
		}
	}
	return false
}

var errJWKSUnavailable = errors.New("jwks unavailable")

func (a *Authenticator) verifyJWT(ctx context.Context, token string) (jwt.MapClaims, int, string) {
	claims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithAudience(a.cfg.Resource),
		jwt.WithIssuer(strings.TrimRight(a.cfg.Issuer, "/")),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithTimeFunc(a.cfg.Now),
	)
	_, err := parser.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if typ, _ := t.Header["typ"].(string); !strings.EqualFold(typ, "at+jwt") {
			return nil, errors.New("not an access token")
		}
		kid, _ := t.Header["kid"].(string)
		return a.key(ctx, kid)
	})
	if errors.Is(err, errJWKSUnavailable) {
		return nil, 503, "authorization_server_unavailable"
	}
	if err != nil {
		return nil, 401, "invalid_token"
	}
	for _, name := range []string{"exp", "iat", "sub", "iss", "aud", "client_id"} {
		if _, ok := claims[name]; !ok {
			return nil, 401, "invalid_token"
		}
	}
	if cid, _ := claims["client_id"].(string); !a.allowedClients[cid] {
		return nil, 401, "invalid_token"
	}
	if s, _ := claims["sub"].(string); s == "" {
		return nil, 401, "invalid_token"
	}
	return claims, 200, ""
}

// key returns the issuer's RSA signing key for kid, refreshing the JWKS
// every 5 minutes or when an unknown kid appears (at most every 10s).
// Never holds a.mu across network I/O; concurrent callers coalesce onto a
// single in-flight fetch.
func (a *Authenticator) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	for {
		a.mu.Lock()
		now := a.cfg.Now()
		fresh := a.keys != nil && now.Sub(a.fetchedAt) < jwksLifespan
		if k := a.pick(kid); fresh && k != nil {
			a.mu.Unlock()
			return k, nil
		}
		needFetch := !fresh || now.Sub(a.fetchedAt) > 10*time.Second
		if !needFetch {
			k := a.pick(kid)
			a.mu.Unlock()
			if k != nil {
				return k, nil
			}
			return nil, errors.New("unknown signing key")
		}
		if ch := a.refreshDone; ch != nil {
			a.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return nil, errJWKSUnavailable
			}
			// Re-check cache after the in-flight refresh finished.
			a.mu.Lock()
			now = a.cfg.Now()
			k := a.pick(kid)
			stale := a.keys == nil || now.Sub(a.fetchedAt) >= jwksLifespan
			err := a.refreshErr
			a.mu.Unlock()
			if k != nil && !stale {
				return k, nil
			}
			if err != nil && stale {
				return nil, errJWKSUnavailable
			}
			if k != nil {
				return k, nil
			}
			return nil, errors.New("unknown signing key")
		}
		ch := make(chan struct{})
		a.refreshDone = ch
		a.refreshErr = nil
		a.mu.Unlock()

		// Use a detached bounded timeout so one caller cancelling does not
		// abort the shared JWKS refresh for other waiting requests.
		fetchCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		keys, err := a.fetchJWKS(fetchCtx)
		cancel()

		a.mu.Lock()
		if err == nil {
			a.keys, a.fetchedAt = keys, a.cfg.Now()
		}
		a.refreshErr = err
		a.refreshDone = nil
		close(ch)
		now = a.cfg.Now()
		stale := a.keys == nil || now.Sub(a.fetchedAt) >= jwksLifespan
		k := a.pick(kid)
		a.mu.Unlock()

		if err != nil && stale {
			return nil, errJWKSUnavailable
		}
		if k != nil {
			return k, nil
		}
		return nil, errors.New("unknown signing key")
	}
}

func (a *Authenticator) pick(kid string) *rsa.PublicKey {
	if kid != "" {
		return a.keys[kid]
	}
	if len(a.keys) == 1 {
		for _, k := range a.keys {
			return k
		}
	}
	return nil
}

func (a *Authenticator) fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.jwksURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("jwks: HTTP %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kty, Kid, Use, Alg, N, E string
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		exp := 0
		for _, b := range e {
			exp = exp<<8 | int(b)
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
	}
	if len(keys) == 0 {
		return nil, errors.New("jwks: no RS256 signing keys")
	}
	return keys, nil
}

// introspect calls the issuer's fixed introspection endpoint (never a
// caller-supplied URL), authenticating as the introspection client with
// client_secret_basic.
func (a *Authenticator) introspect(ctx context.Context, token string) (map[string]any, error) {
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.introURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// RFC 6749 §2.3.1: form-encode the credentials before Basic encoding.
	req.SetBasicAuth(url.QueryEscape(a.cfg.IntrospectionClientID), url.QueryEscape(a.cfg.ClientSecret))
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("introspection: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil {
		return nil, err
	}
	if len(raw) > 65536 {
		return nil, errors.New("introspection: oversized response")
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil || claims == nil {
		return nil, errors.New("introspection: invalid JSON")
	}
	return claims, nil
}

// Middleware rejects unauthenticated requests with RFC 6750 challenges.
func (a *Authenticator) Middleware(log func(r *http.Request, status int, outcome string)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			status, outcome := a.Authenticate(r.Context(), r.Header.Get("Authorization"))
			if status == 200 {
				if log != nil {
					log(r, status, outcome)
				}
				next.ServeHTTP(w, r)
				return
			}
			if log != nil {
				log(r, status, outcome)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			if status == 503 {
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"error":"Authorization server temporarily unavailable"}`))
				return
			}
			w.Header().Set("WWW-Authenticate", a.Challenge(status, outcome))
			w.WriteHeader(status)
			if status == 403 {
				_, _ = w.Write([]byte(`{"error":"Insufficient scope"}`))
			} else {
				_, _ = w.Write([]byte(`{"error":"Bearer token required or invalid"}`))
			}
		})
	}
}
