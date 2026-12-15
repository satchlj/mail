package mailcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

func TestBrowserLoginPKCEPARAndCallbackState(t *testing.T) {
	d := isolate(t)
	var par url.Values
	var s *httptest.Server
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"pushed_authorization_request_endpoint":%q,"token_endpoint":%q}`, s.URL, s.URL+"/authorize", s.URL+"/par", s.URL+"/token")
		case "/par":
			r.ParseForm()
			par = r.PostForm
			if par.Get("code_challenge_method") != "S256" || par.Get("response_mode") != "form_post" || par.Get("resource") != "https://mail.example/" || par.Get("scope") != "offline_access authelia.bearer.authz" {
				t.Errorf("PAR=%v", par)
			}
			w.WriteHeader(201)
			fmt.Fprint(w, `{"request_uri":"urn:fixture","expires_in":300}`)
			go func() {
				callback := par.Get("redirect_uri")
				res, e := http.PostForm(callback, url.Values{"code": {"stolen"}, "state": {"wrong"}})
				if e != nil {
					t.Error(e)
					return
				}
				res.Body.Close()
				if res.StatusCode != 400 {
					t.Errorf("wrong state accepted: %d", res.StatusCode)
				}
				res, e = http.PostForm(callback, url.Values{"code": {"fixture-code"}, "state": {par.Get("state")}})
				if e != nil {
					t.Error(e)
					return
				}
				res.Body.Close()
				if res.StatusCode != 200 {
					t.Errorf("valid callback=%d", res.StatusCode)
				}
			}()
		case "/token":
			r.ParseForm()
			hash := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(hash[:]) != par.Get("code_challenge") || r.PostForm.Get("code") != "fixture-code" || r.PostForm.Get("redirect_uri") != par.Get("redirect_uri") {
				t.Errorf("PKCE/code/redirect invalid")
			}
			fmt.Fprint(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh","token_type":"Bearer","expires_in":3600}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer s.Close()
	var out, stderr bytes.Buffer
	a := &app{ctx: context.Background(), out: &out, err: &stderr, opt: options{configFile: filepath.Join(d, "config.json"), Config: Config{URL: "https://mail.example", Issuer: s.URL, ClientID: "fixture", RedirectURI: "http://127.0.0.1:0/callback"}}}
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
	defer cancel()
	a.ctx = ctx
	if e := a.browserLogin(); e != nil {
		t.Fatal(e)
	}
	c, e := readCredentials(a.credentialsPath())
	if e != nil || c.AccessToken != "fixture-access" || c.RefreshToken != "fixture-refresh" {
		t.Fatalf("saved auth: %v", e)
	}
	if bytes.Contains(out.Bytes(), []byte("fixture-access")) || bytes.Contains(stderr.Bytes(), []byte("fixture-refresh")) {
		t.Fatal("tokens exposed in output")
	}
}
