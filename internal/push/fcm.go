package push

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/satchlj/mail/internal/config"
)

const (
	fcmScope    = "https://www.googleapis.com/auth/firebase.messaging"
	fcmAudience = "https://oauth2.googleapis.com/token"
)

type serviceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
	ProjectID   string `json:"project_id"`
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix)
		}
	}
	return ""
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

func resolveServiceAccount(cfg *config.Config, env []string) (*serviceAccount, error) {
	path := envValue(env, "GOOGLE_APPLICATION_CREDENTIALS")
	if path == "" {
		path = cfg.FirebaseCredentials
	}
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(expandHome(path))
	if err != nil {
		return nil, err
	}
	var account serviceAccount
	if err := json.Unmarshal(data, &account); err != nil {
		return nil, err
	}
	if account.ClientEmail == "" || account.PrivateKey == "" || account.TokenURI == "" || account.ProjectID == "" {
		return nil, errors.New("firebase service account is missing required fields")
	}
	return &account, nil
}

func b64url(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func parsePrivateKey(text string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("decode service account private key PEM")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("service account private key is not RSA")
		}
		return rsaKey, nil
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse service account private key: %w", err)
	}
	return key, nil
}

func (n *Notifier) accessToken(ctx context.Context, account *serviceAccount) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	now := n.now().Unix()
	claims, _ := json.Marshal(map[string]any{
		"iss": account.ClientEmail, "scope": fcmScope, "aud": account.TokenURI,
		"iat": now, "exp": now + 3600,
	})
	signingInput := b64url(header) + "." + b64url(claims)
	key, err := parsePrivateKey(account.PrivateKey)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	assertion := signingInput + "." + b64url(signature)
	body := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, account.TokenURI, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := n.http().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("oauth token exchange failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var payload struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.AccessToken == "" {
		return "", errors.New("oauth token response has no access_token")
	}
	return payload.AccessToken, nil
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) > max {
		return string(runes[:max])
	}
	return value
}

func (n *Notifier) send(ctx context.Context, account *serviceAccount, accessToken, deviceToken string, message messageMetadata) (ok, stale, retryable bool, err error) {
	threadKey := truncateRunes("thread-"+message.ThreadID, 64)
	payload := map[string]any{"message": map[string]any{
		"token":        deviceToken,
		"notification": map[string]string{"title": truncateRunes(message.Sender, 120), "body": truncateRunes(message.Subject, 240)},
		"data":         map[string]string{"thread_id": message.ThreadID, "message_id": message.MessageID},
		"android": map[string]any{
			"priority": "high", "collapse_key": threadKey,
			"notification": map[string]string{"channel_id": "mail", "sound": "default", "tag": threadKey},
		},
	}}
	body, err := json.Marshal(payload)
	if err != nil {
		return false, false, true, err
	}
	endpoint := fmt.Sprintf("https://fcm.googleapis.com/v1/projects/%s/messages:send", account.ProjectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return false, false, true, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := n.http().Do(req)
	if err != nil {
		return false, false, true, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, false, true, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var ignored any
		if err := json.Unmarshal(data, &ignored); err != nil {
			return false, false, true, err
		}
		return true, false, false, nil
	}
	var payloadError struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			Details []struct {
				ErrorCode string `json:"errorCode"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &payloadError)
	for _, detail := range payloadError.Error.Details {
		stale = stale || strings.EqualFold(detail.ErrorCode, "UNREGISTERED")
	}
	messageLower := strings.ToLower(payloadError.Error.Message + " " + string(data))
	stale = stale || strings.Contains(messageLower, "registration-token-not-registered")
	authFailure := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		payloadError.Error.Status == "UNAUTHENTICATED" || payloadError.Error.Status == "PERMISSION_DENIED"
	retryable = !stale && (authFailure || resp.StatusCode == http.StatusNotFound ||
		resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500)
	return false, stale, retryable, fmt.Errorf("FCM send failed (%d): %s", resp.StatusCode, payloadError.Error.Message)
}

// Assert the standard library RSA key implements the signer used above.
var _ crypto.Signer = (*rsa.PrivateKey)(nil)
