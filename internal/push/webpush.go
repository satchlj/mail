package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/publicnet"
)

const (
	maxWebPushSubscriptions = 64
	webPushRecordSize       = 4096
	maxWebPushPlaintext     = webPushRecordSize - 17 // 1-byte delimiter + 16-byte GCM tag
)

var defaultWebPushHTTPClient = publicnet.NewClient(publicnet.ClientConfig{
	Timeout: 15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	KeepAlives: true,
})

var defaultRelayHTTPClient = &http.Client{
	Timeout: 15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// VAPIDKeys holds an ECDSA P-256 keypair used to authenticate Web Push requests
// per RFC 8292. Keys are auto-generated per instance on first use.
type VAPIDKeys struct {
	PublicKey  string `json:"public_key"`
	PrivateKey string `json:"private_key"`
}

// WebSubscription is a browser PushSubscription JSON record.
type WebSubscription struct {
	Endpoint  string              `json:"endpoint"`
	Keys      WebSubscriptionKeys `json:"keys"`
	UpdatedAt int64               `json:"updated_at,omitempty"`
}

// WebSubscriptionKeys holds the browser's P-256 ECDH public key and 16-byte
// authentication secret (base64url encoded).
type WebSubscriptionKeys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// WebRegistry manages browser PushSubscription records in state_dir.
type WebRegistry struct {
	Config *config.Config
	Now    func() time.Time
}

func (r WebRegistry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r WebRegistry) lockPath() string {
	return filepath.Join(r.Config.StateDir, "web-push-subscriptions.lock")
}

// EnsureVAPIDKeys loads or generates the instance's VAPID P-256 keypair.
func EnsureVAPIDKeys(cfg *config.Config) (VAPIDKeys, error) {
	if cfg == nil {
		return VAPIDKeys{}, errors.New("config is required")
	}
	var keys VAPIDKeys
	err := withFileLock(filepath.Join(cfg.StateDir, "vapid.lock"), func() error {
		found, err := atomicfile.ReadJSON(cfg.VAPIDFile(), &keys)
		if err == nil && found && keys.PublicKey != "" && keys.PrivateKey != "" {
			if _, err := parseVAPIDPrivateKey(keys.PrivateKey); err == nil {
				return nil
			}
		}
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return fmt.Errorf("generate VAPID key: %w", err)
		}
		ecdhKey, err := priv.ECDH()
		if err != nil {
			return fmt.Errorf("encode VAPID key: %w", err)
		}
		keys = VAPIDKeys{
			PublicKey:  base64.RawURLEncoding.EncodeToString(ecdhKey.PublicKey().Bytes()),
			PrivateKey: base64.RawURLEncoding.EncodeToString(ecdhKey.Bytes()),
		}
		return atomicfile.WriteJSON(cfg.VAPIDFile(), keys, 0o600)
	})
	return keys, err
}

func parseVAPIDPrivateKey(encoded string) (*ecdsa.PrivateKey, error) {
	raw, err := decodeB64URL(encoded)
	if err != nil {
		return nil, err
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("invalid VAPID private key length %d", len(raw))
	}
	ecdhKey, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		return nil, err
	}
	pub := ecdhKey.PublicKey().Bytes()
	if len(pub) != 65 || pub[0] != 0x04 {
		return nil, errors.New("invalid P-256 public key")
	}
	return &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(pub[1:33]),
			Y:     new(big.Int).SetBytes(pub[33:65]),
		},
		D: new(big.Int).SetBytes(raw),
	}, nil
}

func decodeB64URL(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "=")
	s = strings.ReplaceAll(s, "+", "-")
	s = strings.ReplaceAll(s, "/", "_")
	return base64.RawURLEncoding.DecodeString(s)
}

// ErrInvalidSubscription marks caller-supplied Web Push subscription errors
// (as distinct from storage or lock I/O failures).
var ErrInvalidSubscription = errors.New("invalid web push subscription")

func validateWebSubscription(sub WebSubscription) (WebSubscription, error) {
	sub.Endpoint = strings.TrimSpace(sub.Endpoint)
	u, err := url.Parse(sub.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return WebSubscription{}, fmt.Errorf("%w: endpoint must be an https URL", ErrInvalidSubscription)
	}
	pubBytes, err := decodeB64URL(sub.Keys.P256DH)
	if err != nil {
		return WebSubscription{}, fmt.Errorf("%w: invalid p256dh key", ErrInvalidSubscription)
	}
	if _, err := ecdh.P256().NewPublicKey(pubBytes); err != nil {
		return WebSubscription{}, fmt.Errorf("%w: invalid p256dh curve point", ErrInvalidSubscription)
	}
	authBytes, err := decodeB64URL(sub.Keys.Auth)
	if err != nil || len(authBytes) != 16 {
		return WebSubscription{}, fmt.Errorf("%w: auth key must be 16 bytes", ErrInvalidSubscription)
	}
	sub.Keys.P256DH = base64.RawURLEncoding.EncodeToString(pubBytes)
	sub.Keys.Auth = base64.RawURLEncoding.EncodeToString(authBytes)
	return sub, nil
}

type webSubFile struct {
	Subscriptions []WebSubscription `json:"subscriptions"`
}

func readWebSubs(path string) []WebSubscription {
	var doc webSubFile
	found, err := atomicfile.ReadJSON(path, &doc)
	if err != nil || !found {
		return nil
	}
	out := make([]WebSubscription, 0, len(doc.Subscriptions))
	for _, s := range doc.Subscriptions {
		if valid, err := validateWebSubscription(s); err == nil {
			out = append(out, valid)
		}
	}
	return out
}

// Register stores or refreshes a browser PushSubscription.
func (r WebRegistry) Register(sub WebSubscription) error {
	if r.Config == nil {
		return errors.New("config is required")
	}
	valid, err := validateWebSubscription(sub)
	if err != nil {
		return err
	}
	valid.UpdatedAt = r.now().Unix()
	return withFileLock(r.lockPath(), func() error {
		subs := readWebSubs(r.Config.WebPushSubscriptionsFile())
		kept := make([]WebSubscription, 0, len(subs)+1)
		for _, existing := range subs {
			if existing.Endpoint == valid.Endpoint {
				continue
			}
			kept = append(kept, existing)
		}
		kept = append(kept, valid)
		if len(kept) > maxWebPushSubscriptions {
			kept = kept[len(kept)-maxWebPushSubscriptions:]
		}
		return atomicfile.WriteJSON(r.Config.WebPushSubscriptionsFile(), webSubFile{Subscriptions: kept}, 0o600)
	})
}

// Unregister removes a browser PushSubscription by endpoint.
func (r WebRegistry) Unregister(endpoint string) error {
	if r.Config == nil {
		return errors.New("config is required")
	}
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return fmt.Errorf("%w: endpoint is required", ErrInvalidSubscription)
	}
	return r.RemoveEndpoints(map[string]bool{endpoint: true})
}

// RemoveEndpoints deletes stale or unsubscribed endpoints.
func (r WebRegistry) RemoveEndpoints(stale map[string]bool) error {
	if r.Config == nil || len(stale) == 0 {
		return nil
	}
	return withFileLock(r.lockPath(), func() error {
		subs := readWebSubs(r.Config.WebPushSubscriptionsFile())
		kept := make([]WebSubscription, 0, len(subs))
		for _, existing := range subs {
			if stale[existing.Endpoint] {
				continue
			}
			kept = append(kept, existing)
		}
		return atomicfile.WriteJSON(r.Config.WebPushSubscriptionsFile(), webSubFile{Subscriptions: kept}, 0o600)
	})
}

// List returns all registered valid Web Push subscriptions.
func (r WebRegistry) List() []WebSubscription {
	if r.Config == nil {
		return nil
	}
	return readWebSubs(r.Config.WebPushSubscriptionsFile())
}

// hkdfExtract implements RFC 5869 HKDF-Extract with SHA-256.
func hkdfExtract(salt, ikm []byte) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

// hkdfExpand implements RFC 5869 HKDF-Expand with SHA-256 for lengths <= 32.
func hkdfExpand(prk, info []byte, length int) []byte {
	mac := hmac.New(sha256.New, prk)
	mac.Write(info)
	mac.Write([]byte{0x01})
	return mac.Sum(nil)[:length]
}

// encryptWebPushPayload encrypts plaintext per RFC 8291 (aes128gcm).
func encryptWebPushPayload(sub WebSubscription, plaintext []byte) ([]byte, error) {
	if len(plaintext) > maxWebPushPlaintext {
		return nil, fmt.Errorf("web push payload too large (%d bytes, max %d)", len(plaintext), maxWebPushPlaintext)
	}
	uaPubBytes, err := decodeB64URL(sub.Keys.P256DH)
	if err != nil {
		return nil, err
	}
	uaPub, err := ecdh.P256().NewPublicKey(uaPubBytes)
	if err != nil {
		return nil, err
	}
	authSecret, err := decodeB64URL(sub.Keys.Auth)
	if err != nil || len(authSecret) != 16 {
		return nil, errors.New("invalid auth secret")
	}

	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	asPubBytes := asPriv.PublicKey().Bytes()
	ecdhSecret, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, err
	}

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}

	// RFC 8291 §3.3
	prkKey := hkdfExtract(authSecret, ecdhSecret)
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(uaPubBytes)+len(asPubBytes))
	keyInfo = append(keyInfo, "WebPush: info\x00"...)
	keyInfo = append(keyInfo, uaPubBytes...)
	keyInfo = append(keyInfo, asPubBytes...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)

	// RFC 8291 §3.4 / RFC 8188
	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpand(prk, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	record := make([]byte, len(plaintext)+1)
	copy(record, plaintext)
	record[len(plaintext)] = 0x02 // final record delimiter

	ciphertext := aead.Seal(nil, nonce, record, nil)

	// Content-Coding header: salt(16) || rs(4) || idlen(1) || keyid(65)
	out := make([]byte, 0, 16+4+1+len(asPubBytes)+len(ciphertext))
	out = append(out, salt...)
	var rs [4]byte
	binary.BigEndian.PutUint32(rs[:], webPushRecordSize)
	out = append(out, rs[:]...)
	out = append(out, byte(len(asPubBytes)))
	out = append(out, asPubBytes...)
	out = append(out, ciphertext...)
	return out, nil
}

// signVAPIDJWT creates an RFC 8292 ES256 JWT for the push endpoint origin.
func signVAPIDJWT(keys VAPIDKeys, endpoint, subject string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("invalid push endpoint")
	}
	priv, err := parseVAPIDPrivateKey(keys.PrivateKey)
	if err != nil {
		return "", err
	}
	if subject == "" {
		subject = "mailto:noreply@localhost"
	}
	header, _ := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256"})
	claims, _ := json.Marshal(map[string]any{
		"aud": u.Scheme + "://" + u.Host,
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": subject,
	})
	signingInput := b64url(header) + "." + b64url(claims)
	digest := sha256.Sum256([]byte(signingInput))
	rVal, sVal, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return "", err
	}
	var sig [64]byte
	rVal.FillBytes(sig[:32])
	sVal.FillBytes(sig[32:])
	return signingInput + "." + b64url(sig[:]), nil
}

func (n *Notifier) sendWebPush(ctx context.Context, cfg *config.Config, keys VAPIDKeys, sub WebSubscription, msg messageMetadata) (stale bool, err error) {
	payload, err := json.Marshal(map[string]string{
		"title":      truncateRunes(msg.Sender, 120),
		"body":       truncateRunes(msg.Subject, 240),
		"thread_id":  truncateRunes(msg.ThreadID, 256),
		"message_id": truncateRunes(msg.MessageID, 512),
	})
	if err != nil {
		return false, err
	}
	if len(payload) > maxWebPushPlaintext {
		payload, err = json.Marshal(map[string]string{
			"title":     truncateRunes(msg.Sender, 80),
			"body":      truncateRunes(msg.Subject, 120),
			"thread_id": truncateRunes(msg.ThreadID, 128),
		})
		if err != nil {
			return false, err
		}
	}
	encrypted, err := encryptWebPushPayload(sub, payload)
	if err != nil {
		return false, fmt.Errorf("encrypt web push: %w", err)
	}
	subject := "mailto:noreply@localhost"
	if cfg != nil && cfg.PublicOrigin != "" {
		subject = cfg.PublicOrigin
	}
	jwtToken, err := signVAPIDJWT(keys, sub.Endpoint, subject, n.now())
	if err != nil {
		return false, fmt.Errorf("sign VAPID JWT: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(encrypted))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", "86400")
	req.Header.Set("Urgency", "high")
	req.Header.Set("Authorization", fmt.Sprintf("vapid t=%s, k=%s", jwtToken, keys.PublicKey))

	client := n.HTTP
	if client == nil {
		client = defaultWebPushHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("web push delivery failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("web push HTTP %d", resp.StatusCode)
	}
	return false, nil
}

func (n *Notifier) notifyWebPush(ctx context.Context, cfg *config.Config, messageIDs []string, preloaded map[string]messageMetadata) {
	reg := WebRegistry{Config: cfg, Now: n.Clock}
	subs := reg.List()
	if len(subs) == 0 || len(messageIDs) == 0 {
		return
	}
	keys, err := EnsureVAPIDKeys(cfg)
	if err != nil {
		n.warnf("web push VAPID keys: %v", err)
		return
	}
	stale := map[string]bool{}
	for _, id := range messageIDs {
		msg, ok := preloaded[id]
		if !ok {
			var found bool
			msg, found, err = n.metadataForMessage(ctx, id)
			if err != nil || !found {
				continue
			}
		}
		for _, sub := range subs {
			if stale[sub.Endpoint] {
				continue
			}
			isStale, err := n.sendWebPush(ctx, cfg, keys, sub, msg)
			if err != nil {
				n.warnf("web push failed: %v", err)
			}
			if isStale {
				stale[sub.Endpoint] = true
			}
		}
	}
	if len(stale) > 0 {
		if err := reg.RemoveEndpoints(stale); err != nil {
			n.warnf("prune stale web push subscriptions: %v", err)
		}
	}
}

// sendViaRelay posts an opaque wake-up notification to a configured FCM push
// relay so self-hosted servers without Firebase credentials can wake a public
// Android APK. No message body, sender, or subject is sent to the relay.
func (n *Notifier) sendViaRelay(ctx context.Context, relayURL, token string, msg messageMetadata) (delivered, stale, retryable bool, err error) {
	body, err := json.Marshal(map[string]string{
		"token":     token,
		"thread_id": msg.ThreadID,
		"kind":      "new_mail",
	})
	if err != nil {
		return false, false, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, relayURL, bytes.NewReader(body))
	if err != nil {
		return false, false, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := n.HTTP
	if client == nil {
		client = defaultRelayHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, false, true, fmt.Errorf("push relay request failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return true, false, false, nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return false, true, false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return false, false, true, fmt.Errorf("push relay HTTP %d", resp.StatusCode)
	default:
		return false, false, false, fmt.Errorf("push relay HTTP %d", resp.StatusCode)
	}
}
