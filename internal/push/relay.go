package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// RelaySender sends opaque FCM wake-up data messages using a Firebase service
// account. It caches the short-lived Google OAuth2 access token in memory.
type RelaySender struct {
	account  *serviceAccount
	notifier *Notifier
	mu       sync.Mutex
	token    string
	expires  time.Time
}

// NewRelaySender loads a Firebase service account JSON file for push relay use.
func NewRelaySender(credentialsPath string, httpClient HTTPClient) (*RelaySender, error) {
	if strings.TrimSpace(credentialsPath) == "" {
		return nil, errors.New("firebase credentials path is required")
	}
	data, err := os.ReadFile(expandHome(credentialsPath))
	if err != nil {
		return nil, err
	}
	var acct serviceAccount
	if err := json.Unmarshal(data, &acct); err != nil {
		return nil, err
	}
	if acct.ClientEmail == "" || acct.PrivateKey == "" || acct.TokenURI == "" || acct.ProjectID == "" {
		return nil, errors.New("firebase service account is missing required fields")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &RelaySender{
		account:  &acct,
		notifier: &Notifier{HTTP: httpClient, Clock: time.Now},
	}, nil
}

func (r *RelaySender) bearer(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.notifier.now()
	if r.token != "" && now.Before(r.expires) {
		return r.token, nil
	}
	tok, err := r.notifier.accessToken(ctx, r.account)
	if err != nil {
		return "", err
	}
	r.token = tok
	r.expires = now.Add(45 * time.Minute)
	return tok, nil
}

// SendWakeup forwards an opaque new-mail wake-up data message to FCM.
// Returns the HTTP status to report back to the caller (202, 410, 502, etc.).
func (r *RelaySender) SendWakeup(ctx context.Context, deviceToken, threadID string) (int, error) {
	deviceToken = strings.TrimSpace(deviceToken)
	if len(deviceToken) < 16 || len(deviceToken) > 4096 {
		return http.StatusBadRequest, errors.New("invalid device token")
	}
	tok, err := r.bearer(ctx)
	if err != nil {
		return http.StatusBadGateway, fmt.Errorf("fcm auth failed: %w", err)
	}
	dataFields := map[string]string{"kind": "new_mail"}
	if threadID = strings.TrimSpace(threadID); threadID != "" && len(threadID) <= 256 {
		dataFields["thread_id"] = threadID
	}
	payload, err := json.Marshal(map[string]any{
		"message": map[string]any{
			"token": deviceToken,
			"android": map[string]any{
				"priority": "high",
			},
			"data": dataFields,
		},
	})
	if err != nil {
		return http.StatusInternalServerError, err
	}
	endpoint := fmt.Sprintf("https://fcm.googleapis.com/v1/projects/%s/messages:send", r.account.ProjectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return http.StatusInternalServerError, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.notifier.HTTP.Do(req)
	if err != nil {
		return http.StatusBadGateway, fmt.Errorf("fcm request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return http.StatusAccepted, nil
	}
	if resp.StatusCode == http.StatusNotFound && strings.Contains(string(body), "UNREGISTERED") {
		return http.StatusGone, errors.New("device token unregistered")
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return http.StatusBadGateway, fmt.Errorf("fcm temporary failure: HTTP %d", resp.StatusCode)
	}
	return http.StatusBadRequest, fmt.Errorf("fcm rejected request: HTTP %d", resp.StatusCode)
}
