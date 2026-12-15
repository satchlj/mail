package mailapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/satchlj/mail/internal/push"
)

func (s *Server) getVAPIDKey(w http.ResponseWriter, r *http.Request) {
	keys, err := push.EnsureVAPIDKeys(s.Config)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonResponse(w, http.StatusOK, map[string]string{"public_key": keys.PublicKey})
}

func (s *Server) putWebPushSubscription(w http.ResponseWriter, r *http.Request) {
	var sub push.WebSubscription
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&sub); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid subscription JSON")
		return
	}
	reg := push.WebRegistry{Config: s.Config, Now: s.now}
	if err := reg.Register(sub); err != nil {
		if errors.Is(err, push.ErrInvalidSubscription) {
			jsonError(w, http.StatusBadRequest, err.Error())
		} else {
			jsonError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) deleteWebPushSubscription(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Endpoint) == "" {
		jsonError(w, http.StatusBadRequest, "endpoint is required")
		return
	}
	reg := push.WebRegistry{Config: s.Config, Now: s.now}
	if err := reg.Unregister(body.Endpoint); err != nil {
		if errors.Is(err, push.ErrInvalidSubscription) {
			jsonError(w, http.StatusBadRequest, err.Error())
		} else {
			jsonError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
}
