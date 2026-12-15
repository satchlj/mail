package mailapi

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satchlj/mail/internal/push"
)

func TestWebPushHTTPHandlers(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()

	// 1. GET /api/push/web/vapid-key auto-generates and persists a P-256 public key.
	w := request(t, h, http.MethodGet, "/api/push/web/vapid-key", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("vapid-key status=%d body=%s", w.Code, w.Body.String())
	}
	var keyResp struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &keyResp); err != nil || len(keyResp.PublicKey) < 60 {
		t.Fatalf("unexpected vapid-key response: %s (err=%v)", w.Body.String(), err)
	}

	// Second call returns the identical key.
	w2 := request(t, h, http.MethodGet, "/api/push/web/vapid-key", nil, nil)
	if w2.Code != http.StatusOK || w2.Body.String() != w.Body.String() {
		t.Fatalf("vapid-key changed across calls: %s vs %s", w.Body.String(), w2.Body.String())
	}

	// 2. PUT /api/push/web/subscriptions rejects non-HTTPS or invalid keys.
	w = request(t, h, http.MethodPut, "/api/push/web/subscriptions",
		strings.NewReader(`{"endpoint":"http://insecure.example/push","keys":{"p256dh":"bad","auth":"bad"}}`),
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid subscription, got %d %s", w.Code, w.Body.String())
	}

	// 3. Valid subscription registers cleanly.
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)
	subBody, _ := json.Marshal(push.WebSubscription{
		Endpoint: "https://push.example.com/sub/abc",
		Keys: push.WebSubscriptionKeys{
			P256DH: base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
		},
	})
	w = request(t, h, http.MethodPut, "/api/push/web/subscriptions",
		strings.NewReader(string(subBody)),
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusOK {
		t.Fatalf("register web push=%d %s", w.Code, w.Body.String())
	}
	reg := push.WebRegistry{Config: s.Config}
	if got := reg.List(); len(got) != 1 || got[0].Endpoint != "https://push.example.com/sub/abc" {
		t.Fatalf("stored subscriptions=%+v", got)
	}

	// 4. DELETE /api/push/web/subscriptions removes the subscription.
	w = request(t, h, http.MethodDelete, "/api/push/web/subscriptions",
		strings.NewReader(`{"endpoint":""}`),
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty endpoint delete=%d", w.Code)
	}
	w = request(t, h, http.MethodDelete, "/api/push/web/subscriptions",
		strings.NewReader(`{"endpoint":"https://push.example.com/sub/abc"}`),
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusOK {
		t.Fatalf("delete web push=%d %s", w.Code, w.Body.String())
	}
	if got := reg.List(); len(got) != 0 {
		t.Fatalf("expected 0 subscriptions after delete, got %+v", got)
	}
}

func TestWebPushStorageErrorReturns500(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	// Point StateDir at a regular file so storage operations fail with an I/O error.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Config.StateDir = blocker
	h := s.Handler()

	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)
	subBody, _ := json.Marshal(push.WebSubscription{
		Endpoint: "https://push.example.com/sub/io-err",
		Keys: push.WebSubscriptionKeys{
			P256DH: base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
		},
	})
	w := request(t, h, http.MethodPut, "/api/push/web/subscriptions",
		strings.NewReader(string(subBody)),
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("PUT with storage error = %d %s, want 500", w.Code, w.Body.String())
	}

	w = request(t, h, http.MethodDelete, "/api/push/web/subscriptions",
		strings.NewReader(`{"endpoint":"https://push.example.com/sub/io-err"}`),
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("DELETE with storage error = %d %s, want 500", w.Code, w.Body.String())
	}
}
