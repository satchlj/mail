package mailcli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/flock"
)

type credentials struct {
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	Resource     string `json:"resource"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    int64  `json:"expires_at"`
}
type metadata struct {
	Issuer    string `json:"issuer"`
	Authorize string `json:"authorization_endpoint"`
	PAR       string `json:"pushed_authorization_request_endpoint"`
	Token     string `json:"token_endpoint"`
	Revoke    string `json:"revocation_endpoint"`
}
type tokenResponse struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Expires int64  `json:"expires_in"`
	Error   string `json:"error"`
}

func (a *app) credentialsPath() string {
	return filepath.Join(filepath.Dir(a.opt.configFile), "credentials.json")
}
func (a *app) resource() string { return strings.TrimRight(a.opt.URL, "/") + "/" }

func atomicSecret(path string, b []byte) error {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return fail("file", e.Error(), 6)
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".unified-mail-secret-*")
	if e != nil {
		return fail("file", e.Error(), 6)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, e = f.Write(b); e != nil {
		return fail("file", e.Error(), 6)
	}
	if e = f.Sync(); e != nil {
		return fail("file", e.Error(), 6)
	}
	if e = f.Close(); e != nil {
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return fail("file", e.Error(), 6)
	}
	return nil
}
func readCredentials(path string) (credentials, error) {
	var c credentials
	st, e := os.Stat(path)
	if e != nil {
		return c, e
	}
	if st.Mode().Perm()&0077 != 0 {
		return c, fail("auth", "credentials file must be private (chmod 600)", 4)
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return c, e
	}
	if e = json.Unmarshal(b, &c); e != nil {
		return c, fail("auth", "invalid credentials file; run auth login", 4)
	}
	return c, nil
}
func credentialLock(ctx context.Context, path string) (func(), error) {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return nil, e
	}
	lockPath := path + ".lock"
	l, acquired, err := flock.WaitExclusiveContext(ctx, lockPath, 30*time.Second, 50*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, fail("auth", "credentials locked by another process", 4)
	}
	return func() { _ = l.Close() }, nil
}
func (a *app) discover() (metadata, *http.Client, error) {
	var m metadata
	c, e := newClient(a.opt.Issuer, "", 30*time.Second)
	if e != nil {
		return m, nil, e
	}
	if c.base.Scheme != "https" && c.base.Hostname() != "127.0.0.1" && c.base.Hostname() != "localhost" {
		return m, nil, fail("auth", "authentication issuer requires HTTPS", 4)
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/.well-known/openid-configuration"
	r, e := http.NewRequestWithContext(a.ctx, "GET", u.String(), nil)
	if e != nil {
		return m, nil, e
	}
	resp, e := c.http.Do(r)
	if e != nil {
		return m, nil, fail("auth", "cannot reach authentication issuer", 4)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return m, nil, fail("auth", "issuer discovery failed", 4)
	}
	if e = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); e != nil {
		return m, nil, fail("auth", "invalid issuer metadata", 4)
	}
	if m.Issuer != strings.TrimRight(a.opt.Issuer, "/") {
		return m, nil, fail("auth", "issuer metadata mismatch", 4)
	}
	for _, endpoint := range []string{m.Token, m.Authorize, m.PAR, m.Revoke} {
		if endpoint == "" {
			continue
		}
		u, e := url.Parse(endpoint)
		if e != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host || u.User != nil {
			return m, nil, fail("auth", "issuer endpoints must have the issuer origin", 4)
		}
	}
	if m.Token == "" {
		return m, nil, fail("auth", "issuer has no token endpoint", 4)
	}
	return m, c.http, nil
}
func formRequest(ctx context.Context, c *http.Client, endpoint string, v url.Values) ([]byte, int, error) {
	r, e := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(v.Encode()))
	if e != nil {
		return nil, 0, e
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Accept", "application/json")
	resp, e := c.Do(r)
	if e != nil {
		return nil, 0, fail("auth", "authentication request failed", 4)
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if e != nil {
		return nil, 0, e
	}
	return b, resp.StatusCode, nil
}
func (a *app) saveTokens(t tokenResponse, old credentials) error {
	if t.Access == "" || !strings.EqualFold(t.Type, "Bearer") || t.Expires <= 0 {
		return fail("auth", "invalid token response", 4)
	}
	if t.Refresh == "" {
		t.Refresh = old.RefreshToken
	}
	c := credentials{Issuer: a.opt.Issuer, ClientID: a.opt.ClientID, Resource: a.resource(), AccessToken: t.Access, RefreshToken: t.Refresh, ExpiresAt: time.Now().Unix() + t.Expires}
	b, e := json.Marshal(c)
	if e != nil {
		return e
	}
	return atomicSecret(a.credentialsPath(), b)
}
func (a *app) savedAccessToken() (string, error) {
	c, e := readCredentials(a.credentialsPath())
	if errors.Is(e, os.ErrNotExist) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	if c.Resource != a.resource() || c.Issuer != a.opt.Issuer || c.ClientID != a.opt.ClientID {
		return "", fail("auth", "saved login is for a different origin/client; use a separate config directory or auth login", 4)
	}
	if c.AccessToken != "" && c.ExpiresAt > time.Now().Unix()+60 {
		return c.AccessToken, nil
	}
	unlock, e := credentialLock(a.ctx, a.credentialsPath())
	if e != nil {
		return "", e
	}
	defer unlock()
	c, e = readCredentials(a.credentialsPath())
	if e != nil {
		return "", e
	}
	if c.Resource != a.resource() || c.Issuer != a.opt.Issuer || c.ClientID != a.opt.ClientID {
		return "", fail("auth", "saved login changed to a different origin/client; use a separate config directory or auth login", 4)
	}
	if c.AccessToken != "" && c.ExpiresAt > time.Now().Unix()+60 {
		return c.AccessToken, nil
	}
	if c.RefreshToken == "" {
		return "", fail("auth", "login expired; run auth login", 4)
	}
	m, h, e := a.discover()
	if e != nil {
		return "", e
	}
	b, status, e := formRequest(a.ctx, h, m.Token, url.Values{"grant_type": {"refresh_token"}, "client_id": {a.opt.ClientID}, "refresh_token": {c.RefreshToken}})
	if e != nil {
		return "", e
	}
	var t tokenResponse
	if e = json.Unmarshal(b, &t); e != nil {
		return "", fail("auth", "invalid refresh response", 4)
	}
	if status != 200 {
		return "", fail("auth", "refresh failed ("+t.Error+"); run auth login if the grant was revoked", 4)
	}
	if e = a.saveTokens(t, c); e != nil {
		return "", e
	}
	return t.Access, nil
}
func (a *app) auth(args []string) error {
	if len(args) != 1 {
		return fail("usage", "auth login|status|logout required", 2)
	}
	switch args[0] {
	case "status":
		c, e := readCredentials(a.credentialsPath())
		if errors.Is(e, os.ErrNotExist) {
			return a.emit(map[string]any{"signed_in": false})
		}
		if e != nil {
			return e
		}
		return a.emit(map[string]any{"signed_in": true, "issuer": c.Issuer, "client_id": c.ClientID, "resource": c.Resource, "expires_at": c.ExpiresAt, "refreshable": c.RefreshToken != ""})
	case "logout":
		if a.opt.dry {
			return a.emit(map[string]any{"logout": true, "credentials_file": a.credentialsPath()})
		}
		unlock, e := credentialLock(a.ctx, a.credentialsPath())
		if e != nil {
			return e
		}
		defer unlock()
		c, e := readCredentials(a.credentialsPath())
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if c.RefreshToken != "" {
			m, h, e := a.discover()
			if e != nil {
				return e
			}
			if m.Revoke == "" {
				return fail("auth", "issuer has no revocation endpoint", 4)
			}
			_, status, e := formRequest(a.ctx, h, m.Revoke, url.Values{"client_id": {c.ClientID}, "token": {c.RefreshToken}, "token_type_hint": {"refresh_token"}})
			if e != nil {
				return e
			}
			if status != 200 {
				return fail("auth", "credential revocation failed; local login retained", 4)
			}
		}
		if e = os.Remove(a.credentialsPath()); e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		return a.emit(map[string]any{"ok": true, "signed_in": false})
	case "login":
		return a.browserLogin()
	}
	return fail("usage", "auth login|status|logout required", 2)
}
