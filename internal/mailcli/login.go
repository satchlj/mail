package mailcli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

func randomCode() (string, error) {
	var b [32]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
func (a *app) browserLogin() error {
	if a.opt.SSH != "" {
		return fail("usage", "SSH uses existing keys; use --no-ssh auth login for HTTPS", 2)
	}
	if a.opt.dry {
		return a.emit(map[string]any{"flow": "authorization_code+PKCE+PAR", "issuer": a.opt.Issuer, "client_id": a.opt.ClientID, "redirect_uri": a.opt.RedirectURI, "resource": a.resource()})
	}
	u, e := url.Parse(a.opt.RedirectURI)
	if e != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "/callback" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fail("config", "redirect_uri must be http://127.0.0.1:PORT/callback", 2)
	}
	m, h, e := a.discover()
	if e != nil {
		return e
	}
	if m.PAR == "" || m.Authorize == "" {
		return fail("auth", "issuer must support pushed authorization requests", 4)
	}
	l, e := net.Listen("tcp", u.Host)
	if e != nil {
		return fail("auth", "cannot open localhost login callback; close another login or change redirect_uri", 4)
	}
	defer l.Close()
	u.Host = l.Addr().String()
	redirect := u.String()
	state, e := randomCode()
	if e != nil {
		return e
	}
	verifier, e := randomCode()
	if e != nil {
		return e
	}
	hash := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(hash[:])
	result := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method != "POST" {
			http.Error(w, "Expected an authentication callback POST.", 405)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if e := r.ParseForm(); e != nil {
			http.Error(w, "Invalid callback.", 400)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("state")), []byte(state)) != 1 {
			http.Error(w, "Login state mismatch.", 400)
			return
		}
		code := r.PostForm.Get("code")
		if code == "" {
			select {
			case result <- "":
			default:
			}
			http.Error(w, "Login was not approved. Return to the terminal.", 400)
			return
		}
		select {
		case result <- code:
			fmt.Fprint(w, "Login received. You can close this tab and return to the terminal.")
		default:
			http.Error(w, "Callback already received.", 409)
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	go srv.Serve(l)
	defer srv.Close()
	v := url.Values{"client_id": {a.opt.ClientID}, "response_type": {"code"}, "response_mode": {"form_post"}, "redirect_uri": {redirect}, "scope": {"offline_access authelia.bearer.authz"}, "state": {state}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "audience": {a.resource()}, "resource": {a.resource()}}
	b, status, e := formRequest(a.ctx, h, m.PAR, v)
	if e != nil {
		return e
	}
	if status != 201 && status != 200 {
		return fail("auth", "login authorization rejected; check the CLI client registration and redirect URI", 4)
	}
	var par struct {
		URI     string `json:"request_uri"`
		Expires int    `json:"expires_in"`
	}
	if e = json.Unmarshal(b, &par); e != nil || par.URI == "" {
		return fail("auth", "invalid pushed authorization response", 4)
	}
	authURL, _ := url.Parse(m.Authorize)
	authURL.RawQuery = url.Values{"client_id": {a.opt.ClientID}, "request_uri": {par.URI}}.Encode()
	fmt.Fprintf(a.err, "Open this URL in a browser on this laptop to sign in:\n%s\n", authURL.String())
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
	defer cancel()
	var code string
	select {
	case <-ctx.Done():
		return fail("auth", "login canceled or timed out", 4)
	case code = <-result:
	}
	if code == "" {
		return fail("auth", "login not approved", 4)
	}
	b, status, e = formRequest(a.ctx, h, m.Token, url.Values{"grant_type": {"authorization_code"}, "client_id": {a.opt.ClientID}, "redirect_uri": {redirect}, "code": {code}, "code_verifier": {verifier}})
	if e != nil {
		return e
	}
	if status != 200 {
		return fail("auth", "login code exchange rejected", 4)
	}
	var t tokenResponse
	if e = json.Unmarshal(b, &t); e != nil {
		return fail("auth", "invalid token response", 4)
	}
	unlock, e := credentialLock(a.ctx, a.credentialsPath())
	if e != nil {
		return e
	}
	e = a.saveTokens(t, credentials{})
	unlock()
	if e != nil {
		return e
	}
	return a.emit(map[string]any{"ok": true, "signed_in": true, "resource": a.resource()})
}
