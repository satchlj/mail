package mailmcp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testResource = "https://mail.example.test/mcp"
	testClient   = "unified-mail-claude"
	testIntro    = "unified-mail-mcp-introspect"
	testSecret   = "s3cret+/=value"
	testSub      = "7b0c1d1e-0000-4000-8000-000000000001"
)

// fakeAuthelia serves a JWKS and an introspection endpoint.
type fakeAuthelia struct {
	srv     *httptest.Server
	key     *rsa.PrivateKey
	claims  func(token string) map[string]any // introspection response
	down    atomic.Bool
	intros  atomic.Int32
	badAuth atomic.Int32
}

func newFakeAuthelia(t *testing.T) *fakeAuthelia {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAuthelia{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			http.Error(w, "down", 502)
			return
		}
		e := big.NewInt(int64(key.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(e)}}})
	})
	mux.HandleFunc("/api/oidc/introspection", func(w http.ResponseWriter, r *http.Request) {
		f.intros.Add(1)
		if f.down.Load() {
			http.Error(w, "down", 502)
			return
		}
		id, secret, ok := r.BasicAuth()
		if !ok || id != testIntro || secret != "s3cret%2B%2F%3Dvalue" {
			f.badAuth.Add(1)
			http.Error(w, "unauthorized", 401)
			return
		}
		_ = r.ParseForm()
		_ = json.NewEncoder(w).Encode(f.claims(r.PostForm.Get("token")))
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	f.claims = func(string) map[string]any { return f.goodIntrospection() }
	return f
}

func (f *fakeAuthelia) goodIntrospection() map[string]any {
	now := time.Now().Unix()
	return map[string]any{"active": true, "aud": []string{testResource}, "client_id": testClient, "iss": f.srv.URL,
		"sub": testSub, "username": "alice", "token_type": "bearer", "exp": now + 600, "iat": now, "scope": "unified-mail offline_access"}
}

func (f *fakeAuthelia) token(t *testing.T, mutate func(h map[string]any, c jwt.MapClaims)) string {
	t.Helper()
	now := time.Now().Unix()
	c := jwt.MapClaims{"iss": f.srv.URL, "sub": testSub, "aud": []string{testResource}, "exp": now + 600, "iat": now, "client_id": testClient, "scope": "unified-mail", "jti": "j"}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["typ"] = "at+jwt"
	tok.Header["kid"] = "k1"
	if mutate != nil {
		mutate(tok.Header, c)
	}
	s, err := tok.SignedString(f.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *fakeAuthelia) authenticator(t *testing.T, mut func(*AuthConfig)) *Authenticator {
	t.Helper()
	cfg := AuthConfig{Issuer: f.srv.URL, Resource: testResource, Scope: "unified-mail", AdvertiseScopes: []string{"unified-mail", "offline_access"},
		ClientID: testClient, IntrospectionClientID: testIntro, ClientSecret: testSecret, AllowedUsername: "alice", HTTPClient: f.srv.Client()}
	if mut != nil {
		mut(&cfg)
	}
	a, err := NewAuthenticator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAuthenticate(t *testing.T) {
	f := newFakeAuthelia(t)
	a := f.authenticator(t, nil)
	ctx := context.Background()
	check := func(name, header string, wantStatus int, wantOutcome string) {
		t.Helper()
		s, o := a.Authenticate(ctx, header)
		if s != wantStatus || o != wantOutcome {
			t.Errorf("%s: got %d %s, want %d %s", name, s, o, wantStatus, wantOutcome)
		}
	}
	good := f.token(t, nil)
	check("valid", "Bearer "+good, 200, "oauth_bearer")
	check("missing", "", 401, "missing_bearer")
	check("basic scheme", "Basic abc", 401, "invalid_token")
	check("garbage", "Bearer not.a.jwt", 401, "invalid_token")

	// JWT-level failures never reach introspection.
	before := f.intros.Load()
	check("jwt wrong audience", "Bearer "+f.token(t, func(_ map[string]any, c jwt.MapClaims) { c["aud"] = "https://other.example/mcp" }), 401, "invalid_token")
	check("jwt wrong client", "Bearer "+f.token(t, func(_ map[string]any, c jwt.MapClaims) { c["client_id"] = "reminders-gemini-spark" }), 401, "invalid_token")
	check("jwt from introspection client", "Bearer "+f.token(t, func(_ map[string]any, c jwt.MapClaims) { c["client_id"] = testIntro }), 401, "invalid_token")
	check("jwt wrong issuer", "Bearer "+f.token(t, func(_ map[string]any, c jwt.MapClaims) { c["iss"] = "https://evil.example" }), 401, "invalid_token")
	check("jwt expired", "Bearer "+f.token(t, func(_ map[string]any, c jwt.MapClaims) { c["exp"] = time.Now().Unix() - 5 }), 401, "invalid_token")
	check("jwt id token typ", "Bearer "+f.token(t, func(h map[string]any, _ jwt.MapClaims) { h["typ"] = "JWT" }), 401, "invalid_token")
	check("jwt missing client_id", "Bearer "+f.token(t, func(_ map[string]any, c jwt.MapClaims) { delete(c, "client_id") }), 401, "invalid_token")
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	forged := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": f.srv.URL, "sub": testSub, "aud": testResource, "exp": time.Now().Unix() + 60, "iat": time.Now().Unix(), "client_id": testClient})
	forged.Header["typ"], forged.Header["kid"] = "at+jwt", "k1"
	fs, _ := forged.SignedString(other)
	check("forged signature", "Bearer "+fs, 401, "invalid_token")
	if f.intros.Load() != before {
		t.Errorf("introspection called for JWT-invalid tokens")
	}

	introspect := func(name string, mutate func(map[string]any), wantStatus int, wantOutcome string) {
		t.Helper()
		f.claims = func(string) map[string]any { c := f.goodIntrospection(); mutate(c); return c }
		check(name, "Bearer "+good, wantStatus, wantOutcome)
		f.claims = func(string) map[string]any { return f.goodIntrospection() }
	}
	introspect("revoked", func(c map[string]any) { c["active"] = false }, 401, "invalid_token")
	introspect("wrong audience", func(c map[string]any) { c["aud"] = []string{"https://bot.au.pe/mcp"} }, 401, "wrong_audience")
	introspect("wrong client", func(c map[string]any) { c["client_id"] = "other" }, 401, "wrong_client")
	introspect("introspection client's own token", func(c map[string]any) { c["client_id"] = testIntro }, 401, "wrong_client")
	introspect("wrong issuer", func(c map[string]any) { c["iss"] = "https://evil.example" }, 401, "wrong_issuer")
	introspect("subject mismatch", func(c map[string]any) { c["sub"] = "someone-else" }, 401, "wrong_subject")
	introspect("other user", func(c map[string]any) { c["username"] = "bob" }, 401, "user_not_allowed")
	introspect("no username", func(c map[string]any) { delete(c, "username") }, 401, "user_not_allowed")
	introspect("refresh token", func(c map[string]any) { c["token_type"] = "refresh_token" }, 401, "wrong_token_type")
	introspect("expired", func(c map[string]any) { c["exp"] = float64(time.Now().Unix() - 1) }, 401, "expired_token")
	introspect("not yet valid", func(c map[string]any) { c["nbf"] = float64(time.Now().Unix() + 100) }, 401, "not_yet_valid")
	introspect("missing scope", func(c map[string]any) { c["scope"] = "offline_access reminders" }, 403, "insufficient_scope")
	introspect("scope prefix only", func(c map[string]any) { c["scope"] = "unified-mail-extra" }, 403, "insufficient_scope")
	if f.badAuth.Load() != 0 {
		t.Errorf("introspection client authentication was malformed")
	}

	// Subject pinning, alone or with the username.
	pinned := f.authenticator(t, func(c *AuthConfig) { c.AllowedUsername = ""; c.AllowedSubject = testSub })
	if s, o := pinned.Authenticate(ctx, "Bearer "+good); s != 200 {
		t.Errorf("pinned subject: %d %s", s, o)
	}
	wrong := f.authenticator(t, func(c *AuthConfig) { c.AllowedSubject = "another-sub" })
	if s, o := wrong.Authenticate(ctx, "Bearer "+good); s != 401 || o != "user_not_allowed" {
		t.Errorf("wrong pinned subject: %d %s", s, o)
	}

	// Authorization server down: 503, not 401.
	f.down.Store(true)
	check("introspection down", "Bearer "+good, 503, "authorization_server_unavailable")
	cold := f.authenticator(t, nil)
	if s, o := cold.Authenticate(ctx, "Bearer "+good); s != 503 || o != "authorization_server_unavailable" {
		t.Errorf("jwks down: %d %s", s, o)
	}
}

func TestAuthConfigRequiresUserPin(t *testing.T) {
	_, err := NewAuthenticator(AuthConfig{Issuer: "https://a.example", Resource: testResource, Scope: "s", ClientID: "c", ClientSecret: "x"})
	if err == nil {
		t.Fatal("accepted a config without an allowed user")
	}
	if _, err := NewAuthenticator(AuthConfig{Issuer: "http://a.example", Resource: testResource, Scope: "s", ClientID: "c", ClientSecret: "x", AllowedUsername: "u"}); err == nil {
		t.Fatal("accepted a non-https issuer")
	}
}

func TestMiddlewareAndMetadata(t *testing.T) {
	f := newFakeAuthelia(t)
	a := f.authenticator(t, nil)
	h := NewHandler(HTTPConfig{Upstream: mustUpstream(t, "http://127.0.0.1:1"), Auth: a, Logger: discardLogger(), AllowedOrigins: []string{"https://claude.ai"}})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := `Bearer realm="unified-mail", resource_metadata="https://mail.example.test/.well-known/oauth-protected-resource/mcp", scope="unified-mail offline_access"`
	if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") != want {
		t.Fatalf("unauthenticated: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer garbage")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("bad token: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	req, _ = http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("foreign origin: %d", resp.StatusCode)
	}

	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		resp.Body.Close()
		if resp.StatusCode != 200 || m["resource"] != testResource || m["authorization_servers"].([]any)[0] != f.srv.URL {
			t.Fatalf("%s: %d %v", p, resp.StatusCode, m)
		}
	}
}

func TestCheckLoopback(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8396", "[::1]:8396"} {
		if CheckLoopback(ok) != nil {
			t.Errorf("rejected %s", ok)
		}
	}
	for _, bad := range []string{":8396", "0.0.0.0:8396", "198.51.100.10:8396", "localhost:8396"} {
		if CheckLoopback(bad) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

type headerTransport struct {
	host, auth string
	base       http.RoundTripper
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = h.host
	r.Header.Set("Authorization", h.auth)
	return h.base.RoundTrip(r)
}

// TestAuthenticatedToolCall runs a real MCP session through the auth
// middleware, arriving over loopback with the public Host as nginx sends it.
func TestAuthenticatedToolCall(t *testing.T) {
	f := newFakeAuthelia(t)
	backend := httptest.NewServer(newFakeBackend())
	defer backend.Close()
	h := NewHandler(HTTPConfig{Upstream: mustUpstream(t, backend.URL), Auth: f.authenticator(t, nil), Logger: discardLogger()})
	srv := httptest.NewServer(h)
	defer srv.Close()
	hc := &http.Client{Transport: headerTransport{host: "mail.example.test", auth: "Bearer " + f.token(t, nil), base: http.DefaultTransport}}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: hc, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_inbox", Arguments: map[string]any{"limit": 3}})
	if err != nil || res.IsError {
		t.Fatalf("authenticated call: %v %+v", err, res)
	}
	if f.intros.Load() == 0 {
		t.Fatal("token was not introspected")
	}
}
