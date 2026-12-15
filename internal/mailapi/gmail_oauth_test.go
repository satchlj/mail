package mailapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGmailOAuthFullBrowserFlow(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	s.Config.PublicOrigin = "https://mail.example.com"
	s.Config.GmailOAuthClient = filepath.Join(t.TempDir(), "gmail-client.json")
	synced := make(chan string, 1)
	s.startDetached = func(argv []string) (int, error) {
		if len(argv) > 0 {
			synced <- argv[len(argv)-1]
		}
		return 0, nil
	}

	var gotCode, gotVerifier, gotRedirect, gotClientID, gotSecret string
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		gotCode = r.PostForm.Get("code")
		gotVerifier = r.PostForm.Get("code_verifier")
		gotRedirect = r.PostForm.Get("redirect_uri")
		gotClientID = r.PostForm.Get("client_id")
		gotSecret = r.PostForm.Get("client_secret")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.test-access",
			"refresh_token": "1//test-refresh",
			"expires_in":    3600,
			"scope":         strings.Join(lieerScopes, " "),
		})
	}))
	defer tokenServer.Close()
	s.gmailOAuth.http = tokenServer.Client()
	s.gmailOAuth.allowUnsafeURIs = true
	h := s.Handler()

	// 1. Before uploading client JSON, status reports unconfigured and start returns 412.
	w := request(t, h, http.MethodGet, "/api/oauth/gmail/status", nil, nil)
	if w.Code != 200 {
		t.Fatalf("status=%d %s", w.Code, w.Body.String())
	}
	var st gmailOAuthStatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.ClientConfigured || st.RedirectURI != "https://mail.example.com/api/oauth/gmail/callback" || len(st.Accounts) != 1 {
		t.Fatalf("unexpected initial status: %+v", st)
	}
	w = request(t, h, http.MethodPost, "/api/oauth/gmail/start", strings.NewReader(`{"account":"gmail"}`), map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("start without client=%d %s", w.Code, w.Body.String())
	}

	// 2. Upload Google Web OAuth client JSON via PUT /api/oauth/gmail/client.
	clientJSON := `{"web":{"client_id":"cid-123","client_secret":"sec-456","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"` + tokenServer.URL + `"}}`
	w = request(t, h, http.MethodPut, "/api/oauth/gmail/client", strings.NewReader(clientJSON), map[string]string{"Content-Type": "application/json"})
	if w.Code != 200 {
		t.Fatalf("put client=%d %s", w.Code, w.Body.String())
	}
	info, err := os.Stat(s.Config.GmailOAuthClient)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("client file stat=%v err=%v", info, err)
	}

	// 3. Reject non-lieer accounts.
	w = request(t, h, http.MethodPost, "/api/oauth/gmail/start", strings.NewReader(`{"account":"work"}`), map[string]string{"Content-Type": "application/json"})
	if w.Code != 400 {
		t.Fatalf("non-lieer start=%d", w.Code)
	}

	// 4. Start OAuth flow for gmail.
	w = request(t, h, http.MethodPost, "/api/oauth/gmail/start", strings.NewReader(`{"account":"gmail"}`), map[string]string{"Content-Type": "application/json"})
	if w.Code != 200 {
		t.Fatalf("start=%d %s", w.Code, w.Body.String())
	}
	var startResp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	authURL, err := url.Parse(startResp["authorize_url"])
	if err != nil {
		t.Fatal(err)
	}
	state := authURL.Query().Get("state")
	if state == "" || authURL.Query().Get("code_challenge_method") != "S256" || authURL.Query().Get("access_type") != "offline" || authURL.Query().Get("login_hint") != "a@example.com" {
		t.Fatalf("unexpected authorize_url: %s", startResp["authorize_url"])
	}

	// 5. Complete callback with code + state.
	cbURL := "/api/oauth/gmail/callback?code=auth-code-99&state=" + url.QueryEscape(state)
	w = request(t, h, http.MethodGet, cbURL, nil, nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/settings?account=gmail&gmail_oauth=ok" {
		t.Fatalf("callback=%d location=%q", w.Code, w.Header().Get("Location"))
	}
	if gotCode != "auth-code-99" || gotVerifier == "" || gotRedirect != "https://mail.example.com/api/oauth/gmail/callback" || gotClientID != "cid-123" || gotSecret != "sec-456" {
		t.Fatalf("token exchange mismatch: code=%q verifier=%q redirect=%q cid=%q sec=%q", gotCode, gotVerifier, gotRedirect, gotClientID, gotSecret)
	}

	// 6. Credentials file written with 0600 in Lieer/google-auth format.
	credsPath := filepath.Join(s.Config.MailRoot, "account.gmail", lieerCredsFilename)
	cinfo, err := os.Stat(credsPath)
	if err != nil || cinfo.Mode().Perm() != 0o600 {
		t.Fatalf("creds stat=%v err=%v", cinfo, err)
	}
	rawCreds, _ := os.ReadFile(credsPath)
	var creds lieerCredentialsFile
	if err := json.Unmarshal(rawCreds, &creds); err != nil {
		t.Fatal(err)
	}
	if creds.Token != "ya29.test-access" || creds.RefreshToken != "1//test-refresh" || creds.ClientID != "cid-123" || creds.ClientSecret != "sec-456" || len(creds.Scopes) != 3 {
		t.Fatalf("creds=%+v", creds)
	}

	// 7. State is single-use: replaying callback redirects with error.
	w = request(t, h, http.MethodGet, cbURL, nil, nil)
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "gmail_oauth=error") {
		t.Fatalf("replay=%d location=%q", w.Code, w.Header().Get("Location"))
	}

	// 8. Status now shows account connected with refresh token.
	w = request(t, h, http.MethodGet, "/api/oauth/gmail/status", nil, nil)
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if !st.ClientConfigured || st.ClientType != "web" || !st.Accounts[0].Connected || !st.Accounts[0].HasRefreshToken {
		t.Fatalf("post-connect status=%+v", st)
	}
}
