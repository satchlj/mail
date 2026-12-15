package mailapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"unicode/utf8"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/contacts"
)

func accountView(a *config.Account) map[string]any {
	return map[string]any{
		"name":         a.Name,
		"tag":          a.Tag,
		"kind":         a.Kind,
		"label":        a.Label,
		"short_label":  a.ShortLabel,
		"display_name": nullString(a.DisplayName),
		"address":      nullString(a.Address()),
	}
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	as := make([]any, 0, len(s.Config.Accounts))
	for _, a := range s.Config.Accounts {
		as = append(as, accountView(a))
	}
	jsonResponse(w, 200, map[string]any{"instance": s.Config.Instance, "accounts": as})
}

func (s *Server) settingsView() map[string]any {
	as := make([]any, 0, len(s.Config.Accounts))
	for _, a := range s.Config.Accounts {
		as = append(as, map[string]any{
			"name":         a.Name,
			"address":      nullString(a.Address()),
			"label":        a.Label,
			"short_label":  a.ShortLabel,
			"display_name": nullString(a.DisplayName),
		})
	}
	return map[string]any{"accounts": as, "default_from": nullString(s.Config.DefaultFrom)}
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	jsonResponse(w, 200, s.settingsView())
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	patches := map[string]map[string]json.RawMessage{}
	if value, present := raw["accounts"]; present {
		if err := json.Unmarshal(value, &patches); err != nil || patches == nil {
			validationError(w, "body", "accounts", "dict_type", "Input should be a valid dictionary", nil)
			return
		}
	}
	for name, patch := range patches {
		if patch == nil {
			validationError(w, "body", "accounts", "dict_type", "Input should be a valid dictionary", nil)
			return
		}
		if s.Config.AccountByName(name) == nil {
			jsonError(w, 400, "unknown account "+pythonRepr(name))
			return
		}
	}
	defaultRaw, setDefault := raw["default_from"]
	var defaultFrom *string
	if setDefault {
		var valid bool
		defaultFrom, valid = rawOptionalString(defaultRaw)
		if !valid {
			validationError(w, "body", "default_from", "string_type", "Input should be a valid string", nil)
			return
		}
		if defaultFrom != nil && s.Config.AccountByName(*defaultFrom) == nil {
			jsonError(w, 400, "unknown default_from "+pythonRepr(*defaultFrom))
			return
		}
	}

	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	overlay := s.Config.LoadOverlay()
	if overlay.Accounts == nil {
		overlay.Accounts = map[string]config.AccountOverlay{}
	}
	for name, rawPatch := range patches {
		patch := overlay.Accounts[name]
		for field, target := range map[string]**string{
			"label": &patch.Label, "short_label": &patch.ShortLabel, "display_name": &patch.DisplayName,
		} {
			value, present := rawPatch[field]
			if !present {
				continue
			}
			parsed, valid := rawOptionalString(value)
			if !valid {
				validationError(w, "body", "accounts", "string_type", "Input should be a valid string", nil)
				return
			}
			if parsed == nil || *parsed == "" {
				*target = nil
			} else {
				copyValue := *parsed
				*target = &copyValue
			}
		}
		if patch.Empty() {
			delete(overlay.Accounts, name)
		} else {
			overlay.Accounts[name] = patch
		}
	}
	if setDefault {
		if defaultFrom == nil || *defaultFrom == "" {
			overlay.DefaultFrom = ""
		} else {
			overlay.DefaultFrom = *defaultFrom
		}
	}
	if err := atomicfile.WriteJSON(s.Config.SettingsFile(), overlay, 0o600); err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	s.Config.ApplyOverlay(overlay)
	jsonResponse(w, 200, s.settingsView())
}

func (s *Server) putPushDevice(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	tokenRaw, present := raw["token"]
	if !present {
		validationError(w, "body", "token", "missing", "Field required", nil)
		return
	}
	var token string
	if bytes.Equal(bytes.TrimSpace(tokenRaw), []byte("null")) || json.Unmarshal(tokenRaw, &token) != nil {
		validationError(w, "body", "token", "string_type", "Input should be a valid string", nil)
		return
	}
	tokenLength := utf8.RuneCountInString(token)
	if tokenLength < 16 {
		validationError(w, "body", "token", "string_too_short", "String should have at least 16 characters", token)
		return
	}
	if tokenLength > 4096 {
		validationError(w, "body", "token", "string_too_long", "String should have at most 4096 characters", token)
		return
	}
	platform := "android"
	if platformRaw, present := raw["platform"]; present {
		if bytes.Equal(bytes.TrimSpace(platformRaw), []byte("null")) {
			validationError(w, "body", "platform", "string_type", "Input should be a valid string", nil)
			return
		}
		if err := json.Unmarshal(platformRaw, &platform); err != nil {
			validationError(w, "body", "platform", "string_type", "Input should be a valid string", nil)
			return
		}
	}
	if platform != "android" {
		jsonError(w, http.StatusBadRequest, "unsupported push platform")
		return
	}
	if err := s.pushRegistry.Register(token, platform); err != nil {
		log.Printf("push device registration failed: %v", err)
		jsonError(w, http.StatusInternalServerError, "push device registration failed")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) contactsStatus(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, http.StatusOK, s.contacts.Status(r.Context()))
}

func (s *Server) contactsSuggest(w http.ResponseWriter, r *http.Request) {
	limit, ok := intQuery(w, r, "limit", ptr(8), ptr(0), ptr(25))
	if !ok {
		return
	}
	jsonResponse(w, http.StatusOK, s.contacts.Suggest(r.Context(), r.URL.Query().Get("q"), limit))
}

func (s *Server) contactsIsSaved(w http.ResponseWriter, r *http.Request) {
	email, ok := requiredQuery(w, r, "email")
	if !ok {
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"saved": s.contacts.IsSaved(r.Context(), email)})
}

func (s *Server) contactsAdd(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	emailRaw, present := raw["email"]
	if !present {
		validationError(w, "body", "email", "missing", "Field required", nil)
		return
	}
	var email string
	if bytes.Equal(bytes.TrimSpace(emailRaw), []byte("null")) || json.Unmarshal(emailRaw, &email) != nil {
		validationError(w, "body", "email", "string_type", "Input should be a valid string", nil)
		return
	}
	name := ""
	if nameRaw, present := raw["name"]; present {
		if bytes.Equal(bytes.TrimSpace(nameRaw), []byte("null")) || json.Unmarshal(nameRaw, &name) != nil {
			validationError(w, "body", "name", "string_type", "Input should be a valid string", nil)
			return
		}
	}
	if err := s.contacts.Add(r.Context(), name, email); err != nil {
		if errors.Is(err, contacts.ErrPermission) {
			jsonError(w, http.StatusServiceUnavailable, err.Error())
		} else {
			jsonError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
}
