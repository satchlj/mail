package push

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/config"
)

func decryptRFC8291(t *testing.T, uaPriv *ecdh.PrivateKey, authSecret, body []byte) []byte {
	t.Helper()
	if len(body) < 16+4+1+65+17 {
		t.Fatalf("ciphertext too short: %d", len(body))
	}
	salt := body[:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	if rs != webPushRecordSize {
		t.Fatalf("rs=%d want=%d", rs, webPushRecordSize)
	}
	idLen := int(body[20])
	if idLen != 65 {
		t.Fatalf("idlen=%d want=65", idLen)
	}
	asPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatalf("parse asPub: %v", err)
	}
	ecdhSecret, err := uaPriv.ECDH(asPub)
	if err != nil {
		t.Fatalf("ecdh: %v", err)
	}
	prkKey := hkdfExtract(authSecret, ecdhSecret)
	uaPubBytes := uaPriv.PublicKey().Bytes()
	keyInfo := append(append([]byte("WebPush: info\x00"), uaPubBytes...), asPubBytes...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)
	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpand(prk, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("decrypt aes128gcm: %v", err)
	}
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		t.Fatalf("missing final delimiter 0x02: %x", plain)
	}
	return plain[:len(plain)-1]
}

type webPushStubNotmuch struct {
	ids       []string
	threadIDs []string
	messages  map[string]string
}

func (s *webPushStubNotmuch) SearchSorted(_ context.Context, _ string, _, _ int, output, _ string, _ bool) (json.RawMessage, error) {
	if output == "threads" && len(s.threadIDs) > 0 {
		b, _ := json.Marshal(s.threadIDs)
		return json.RawMessage(b), nil
	}
	b, _ := json.Marshal(s.ids)
	return json.RawMessage(b), nil
}

func (s *webPushStubNotmuch) ShowMessage(_ context.Context, id string, _ bool) (json.RawMessage, error) {
	return json.RawMessage(s.messages[id]), nil
}

func TestWebPushEncryptVAPIDAndStalePruning(t *testing.T) {
	cfg := &config.Config{
		Instance:     "test",
		StateDir:     t.TempDir(),
		PublicOrigin: "https://mail.example.com",
		Accounts: []*config.Account{
			{Name: "gmail", Kind: config.KindLieer, Tag: "gmail"},
		},
	}

	keys1, err := EnsureVAPIDKeys(cfg)
	if err != nil {
		t.Fatal(err)
	}
	keys2, err := EnsureVAPIDKeys(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if keys1.PublicKey != keys2.PublicKey || keys1.PrivateKey != keys2.PrivateKey {
		t.Fatalf("VAPID keys regenerated across calls")
	}

	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)

	var gotAuthHeader, gotEncoding string
	var gotBody []byte
	statusToReturn := http.StatusCreated
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		gotEncoding = r.Header.Get("Content-Encoding")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(statusToReturn)
	}))
	defer pushSrv.Close()

	reg := WebRegistry{Config: cfg, Now: func() time.Time { return time.Unix(1700000000, 0) }}
	sub := WebSubscription{
		Endpoint: pushSrv.URL + "/push/sub-1",
		Keys: WebSubscriptionKeys{
			P256DH: base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
		},
	}
	if err := reg.Register(sub); err != nil {
		t.Fatal(err)
	}
	if len(reg.List()) != 1 {
		t.Fatalf("subscriptions=%d want=1", len(reg.List()))
	}

	nm := &webPushStubNotmuch{
		ids:       []string{"m-web-1"},
		threadIDs: []string{"t-web-1"},
		messages: map[string]string{
			"m-web-1": `[[{"id":"m-web-1","thread":"t-web-1","headers":{"From":"Alice <alice@example.com>","Subject":"Web Push Works"}}]]`,
		},
	}
	notifier := &Notifier{
		HTTP:    pushSrv.Client(),
		Clock:   func() time.Time { return time.Unix(1700000000, 0) },
		Notmuch: nm,
	}
	before, after := 10, 11
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &before, &after); err != nil {
		t.Fatal(err)
	}
	if gotEncoding != "aes128gcm" {
		t.Fatalf("Content-Encoding=%q want=aes128gcm", gotEncoding)
	}
	// Verify VAPID JWT signature against stored public key.
	if !strings.HasPrefix(gotAuthHeader, "vapid t=") {
		t.Fatalf("Authorization=%q", gotAuthHeader)
	}
	parts := strings.Split(strings.TrimPrefix(gotAuthHeader, "vapid t="), ", k=")
	if len(parts) != 2 || parts[1] != keys1.PublicKey {
		t.Fatalf("unexpected vapid header: %q", gotAuthHeader)
	}
	jwtParts := strings.Split(parts[0], ".")
	if len(jwtParts) != 3 {
		t.Fatalf("invalid JWT: %q", parts[0])
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(jwtParts[2])
	if err != nil || len(sigBytes) != 64 {
		t.Fatalf("invalid ES256 sig: len=%d err=%v", len(sigBytes), err)
	}
	pubRaw, _ := decodeB64URL(keys1.PublicKey)
	pubKey := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(pubRaw[1:33]),
		Y:     new(big.Int).SetBytes(pubRaw[33:65]),
	}
	digest := sha256.Sum256([]byte(jwtParts[0] + "." + jwtParts[1]))
	if !ecdsa.Verify(pubKey, digest[:], new(big.Int).SetBytes(sigBytes[:32]), new(big.Int).SetBytes(sigBytes[32:])) {
		t.Fatal("VAPID ES256 signature failed verification")
	}

	// Decrypt payload and verify contents.
	decrypted := decryptRFC8291(t, uaPriv, authSecret, gotBody)
	var payload map[string]string
	if err := json.Unmarshal(decrypted, &payload); err != nil {
		t.Fatalf("unmarshal decrypted payload: %v", err)
	}
	if payload["title"] != "Alice" || payload["body"] != "Web Push Works" || payload["thread_id"] != "t-web-1" {
		t.Fatalf("payload=%+v", payload)
	}

	// Verify 410 Gone prunes stale subscription.
	statusToReturn = http.StatusGone
	nm.ids = []string{"m-web-2"}
	nm.messages["m-web-2"] = `[[{"id":"m-web-2","thread":"t-web-2","headers":{"From":"Bob","Subject":"Gone"}}]]`
	before, after = 11, 12
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &before, &after); err != nil {
		t.Fatal(err)
	}
	if len(reg.List()) != 0 {
		t.Fatalf("expected stale 410 subscription to be pruned, got %d", len(reg.List()))
	}
}

func TestPushRelayFanoutWithoutFirebaseCredentials(t *testing.T) {
	var relayPayloads []map[string]string
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]string
		_ = json.NewDecoder(r.Body).Decode(&p)
		relayPayloads = append(relayPayloads, p)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer relaySrv.Close()

	cfg := &config.Config{
		Instance:     "test",
		StateDir:     t.TempDir(),
		PushRelayURL: relaySrv.URL + "/push",
		Accounts: []*config.Account{
			{Name: "gmail", Kind: config.KindLieer, Tag: "gmail"},
		},
	}
	if err := (Registry{Config: cfg}).Register("android-token-1", "android"); err != nil {
		t.Fatal(err)
	}
	nm := &webPushStubNotmuch{
		ids:       []string{"m-relay-1"},
		threadIDs: []string{"t-relay-1"},
		messages: map[string]string{
			"m-relay-1": `[[{"id":"m-relay-1","thread":"t-relay-1","headers":{"From":"Secret Sender","Subject":"Private Subject"}}]]`,
		},
	}
	notifier := &Notifier{HTTP: relaySrv.Client(), Notmuch: nm}
	before, after := 1, 2
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &before, &after); err != nil {
		t.Fatal(err)
	}
	if len(relayPayloads) != 1 {
		t.Fatalf("relayPayloads=%+v", relayPayloads)
	}
	p := relayPayloads[0]
	if p["token"] != "android-token-1" || p["thread_id"] != "t-relay-1" || p["kind"] != "new_mail" {
		t.Fatalf("unexpected relay payload: %+v", p)
	}
	// Privacy check: no sender/subject sent to relay.
	if p["title"] != "" || p["body"] != "" || p["subject"] != "" || p["sender"] != "" {
		t.Fatalf("relay payload leaked metadata: %+v", p)
	}
}

func TestWebPushRefusesLoopbackAndDeduplicatesAcrossFCMRetries(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)

	// 1. Default HTTP client (n.HTTP == nil) must refuse loopback endpoints (SSRF protection).
	loopbackSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer loopbackSrv.Close()

	cfg := &config.Config{
		Instance:     "test",
		StateDir:     t.TempDir(),
		PublicOrigin: "https://mail.example.com",
		Accounts:     []*config.Account{{Name: "gmail", Kind: config.KindLieer, Tag: "gmail"}},
	}
	keys, err := EnsureVAPIDKeys(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sub := WebSubscription{
		Endpoint: loopbackSrv.URL + "/push/loopback",
		Keys: WebSubscriptionKeys{
			P256DH: base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
		},
	}
	prodNotifier := &Notifier{}
	if _, err := prodNotifier.sendWebPush(context.Background(), cfg, keys, sub, messageMetadata{
		MessageID: "m1", ThreadID: "t1", Sender: "Alice", Subject: "Hi",
	}); err == nil {
		t.Fatal("expected default Web Push client to refuse loopback endpoint")
	}

	// 2. Oversized plaintext rejected by encryptWebPushPayload, while sendWebPush truncates safely.
	if _, err := encryptWebPushPayload(sub, make([]byte, webPushRecordSize)); err == nil {
		t.Fatal("expected encryptWebPushPayload to reject payload exceeding RFC 8188 record size")
	}
	var webHits int
	webSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webHits++
		w.WriteHeader(http.StatusCreated)
	}))
	defer webSrv.Close()

	sub.Endpoint = webSrv.URL + "/push/ok"
	if err := (WebRegistry{Config: cfg}).Register(sub); err != nil {
		t.Fatal(err)
	}
	// Configure an unreachable relay so Android push fails & stays pending,
	// forcing a retry on the next pass; Web Push must STILL only fire once!
	cfg.PushRelayURL = "https://127.0.0.1:1/unreachable"
	if err := (Registry{Config: cfg}).Register("android-token-long-enough-12345", "android"); err != nil {
		t.Fatal(err)
	}
	longSender := strings.Repeat("S", 5000)
	longSubject := strings.Repeat("B", 5000)
	nm := &webPushStubNotmuch{
		ids:       []string{"m-dedup-1"},
		threadIDs: []string{"t-dedup-1"},
		messages: map[string]string{
			"m-dedup-1": `[[{"id":"m-dedup-1","thread":"t-dedup-1","headers":{"From":"` + longSender + `","Subject":"` + longSubject + `"}}]]`,
		},
	}
	notifier := &Notifier{HTTP: webSrv.Client(), Notmuch: nm}
	b1, a1 := 1, 2
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &b1, &a1); err != nil {
		t.Fatal(err)
	}
	// Second pass sees the same message ID again (e.g. overlapping window / retry).
	if err := notifier.NotifyNewMessages(context.Background(), cfg, nil, &b1, &a1); err != nil {
		t.Fatal(err)
	}
	if webHits != 1 {
		t.Fatalf("expected exactly 1 Web Push delivery across retries, got %d", webHits)
	}
}
