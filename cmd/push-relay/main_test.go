package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPushRelayHandler(t *testing.T) {
	var gotToken, gotThread string
	h := &relayHandler{
		send: func(_ context.Context, token, threadID string) (int, error) {
			gotToken, gotThread = token, threadID
			return http.StatusAccepted, nil
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("healthz=%d", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/push", strings.NewReader(`{"token":"tok-1234567890123456","thread_id":"t-1"}`))
	req.RemoteAddr = "192.0.2.1:1234"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted || gotToken != "tok-1234567890123456" || gotThread != "t-1" {
		t.Fatalf("push=%d token=%q thread=%q", w.Code, gotToken, gotThread)
	}

	req = httptest.NewRequest(http.MethodPost, "/push", strings.NewReader(`{}`))
	req.RemoteAddr = "192.0.2.1:1234"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing token=%d", w.Code)
	}
}
