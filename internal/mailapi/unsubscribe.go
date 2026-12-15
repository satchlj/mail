package mailapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/satchlj/mail/internal/config"
	mailmessage "github.com/satchlj/mail/internal/message"
)

// unsubscribeView is the "unsubscribe" field of a message object: what the
// client may offer, never what the server will act on, since POST
// /api/unsubscribe rereads the message itself.
type unsubscribeView struct {
	OneClick bool    `json:"one_click"`
	HTTP     *string `json:"http"`
	Mailto   *string `json:"mailto"`
}

// unsubscribeTargets is what a message's List-Unsubscribe header offers.
type unsubscribeTargets struct {
	https, http, mailto string
	// oneClick is RFC 8058: an https URI that accepts a bare POST.
	oneClick bool
}

func (t unsubscribeTargets) view() *unsubscribeView {
	link := t.https
	if link == "" {
		link = t.http
	}
	if link == "" && t.mailto == "" {
		return nil
	}
	view := &unsubscribeView{OneClick: t.oneClick}
	if link != "" {
		view.HTTP = &link
	}
	if t.mailto != "" {
		mailto := t.mailto
		view.Mailto = &mailto
	}
	return view
}

// maxHeaderBytes bounds the read of a message file's header block. Real
// headers are a few kilobytes; this only stops a pathological file.
const maxHeaderBytes = 1 << 20

// readUnsubscribe parses List-Unsubscribe from the first file of a message
// that still exists. notmuch's JSON carries only a fixed set of headers, so the
// file is the only source; reading stops at the end of the header block.
func readUnsubscribe(files []string) unsubscribeTargets {
	for _, path := range files {
		file, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return unsubscribeTargets{}
		}
		// A malformed line ends the header early; what came before it is still
		// usable, which is all a spam-tolerant reader can ask for.
		header, _ := textproto.NewReader(bufio.NewReader(io.LimitReader(file, maxHeaderBytes))).ReadMIMEHeader()
		_ = file.Close()
		return parseUnsubscribe(header)
	}
	return unsubscribeTargets{}
}

var bracketedURI = regexp.MustCompile(`<([^<>]*)>`)

// parseUnsubscribe takes the first https, http and mailto URIs from the
// angle-bracketed List-Unsubscribe list (RFC 2369). textproto has already
// unfolded the header, but senders also fold inside a long URI, and RFC 2369
// says that whitespace is not part of it.
func parseUnsubscribe(header textproto.MIMEHeader) unsubscribeTargets {
	var targets unsubscribeTargets
	for _, value := range header.Values("List-Unsubscribe") {
		for _, match := range bracketedURI.FindAllStringSubmatch(value, -1) {
			uri := strings.Map(func(r rune) rune {
				if unicode.IsSpace(r) {
					return -1
				}
				return r
			}, match[1])
			parsed, err := url.Parse(uri)
			if err != nil {
				continue
			}
			switch strings.ToLower(parsed.Scheme) {
			case "https":
				if targets.https == "" && parsed.Host != "" {
					targets.https = uri
				}
			case "http":
				if targets.http == "" && parsed.Host != "" {
					targets.http = uri
				}
			case "mailto":
				if targets.mailto == "" && parsed.Opaque != "" {
					targets.mailto = uri
				}
			}
		}
	}
	for _, value := range header.Values("List-Unsubscribe-Post") {
		if strings.EqualFold(strings.TrimSpace(value), "List-Unsubscribe=One-Click") {
			targets.oneClick = targets.https != ""
		}
	}
	return targets
}

func (s *Server) unsubscribe(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeBodyObject(w, r)
	if !ok {
		return
	}
	idRaw, present := raw["id"]
	if !present {
		validationError(w, "body", "id", "missing", "Field required", nil)
		return
	}
	var id string
	if bytes.Equal(bytes.TrimSpace(idRaw), []byte("null")) || json.Unmarshal(idRaw, &id) != nil {
		validationError(w, "body", "id", "string_type", "Input should be a valid string", nil)
		return
	}
	shown, err := reindexOnMissing(r.Context(), s, func() (json.RawMessage, error) { return s.Notmuch.ShowMessage(r.Context(), id, false) })
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	forest, err := parseForest(shown)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	messages := allMessages(forest)
	if len(messages) == 0 {
		jsonError(w, 404, "message not found")
		return
	}
	msg := messages[0]
	// The targets come from the message file, never from the request, so the
	// client cannot point the server at a URL or address of its choosing.
	targets := readUnsubscribe(msg.Filenames)
	switch {
	case targets.oneClick:
		if err := s.postOneClick(r.Context(), targets.https); err != nil {
			jsonError(w, 502, "unsubscribe request failed: "+err.Error())
			return
		}
		jsonResponse(w, 200, map[string]any{"ok": true, "method": "one_click"})
	case targets.mailto != "":
		s.mailtoUnsubscribe(w, r, msg, targets.mailto)
	default:
		jsonError(w, 400, "no automatic unsubscribe; open the link")
	}
}

// mailtoUnsubscribe sends the request a mailto URI describes, from the account
// that received the message, so the list sees the subscribed address.
func (s *Server) mailtoUnsubscribe(w http.ResponseWriter, r *http.Request, msg *NMMessage, uri string) {
	to, subject, body, err := parseMailto(uri)
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	s.settingsMu.RLock()
	account := s.receivingAccount(msg)
	if account == nil {
		s.settingsMu.RUnlock()
		jsonError(w, 400, "cannot tell which account received this message")
		return
	}
	headers, err := accountHeaders(account, to, "", "", subject, s.now)
	s.settingsMu.RUnlock()
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	built, err := mailmessage.Build(headers, body, nil)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	warning, err := s.deliver(r.Context(), account, built)
	if err != nil {
		jsonError(w, 502, "send failed: "+err.Error())
		return
	}
	response := map[string]any{"ok": true, "method": "mailto"}
	if warning != "" {
		response["warning"] = warning
	}
	jsonResponse(w, 200, response)
}

// receivingAccount picks the account a message was delivered to: the one whose
// tag it carries, or, for mail that reached several, the one it was addressed
// to. Callers hold settingsMu for reading.
func (s *Server) receivingAccount(msg *NMMessage) *config.Account {
	tagged := map[string]bool{}
	for _, tag := range msg.Tags {
		tagged[tag] = true
	}
	var candidates []*config.Account
	for _, account := range s.Config.Accounts {
		if tagged[account.Tag] {
			candidates = append(candidates, account)
		}
	}
	if len(candidates) <= 1 {
		if len(candidates) == 0 {
			return nil
		}
		return candidates[0]
	}
	recipients, _ := mail.ParseAddressList(strings.Trim(msg.Headers["To"]+", "+msg.Headers["Cc"], ", "))
	for _, account := range candidates {
		for _, recipient := range recipients {
			for _, address := range account.Addresses {
				if strings.EqualFold(recipient.Address, address) {
					return account
				}
			}
		}
	}
	return candidates[0]
}

// parseMailto reads an RFC 6068 mailto URI. Only the first recipient is used:
// an unsubscribe address names one mailbox, and honouring a list would let a
// sender use the button to mail anyone. "+" stays literal, as RFC 6068 says.
func parseMailto(uri string) (to, subject, body string, err error) {
	parsed, err := url.Parse(uri)
	if err != nil || !strings.EqualFold(parsed.Scheme, "mailto") {
		return "", "", "", errors.New("invalid unsubscribe address")
	}
	recipients, err := url.PathUnescape(parsed.Opaque)
	if err != nil {
		return "", "", "", errors.New("invalid unsubscribe address")
	}
	subject = "unsubscribe"
	for _, field := range strings.Split(parsed.RawQuery, "&") {
		key, value, _ := strings.Cut(field, "=")
		value, err := url.PathUnescape(value)
		if err != nil {
			continue
		}
		switch strings.ToLower(key) {
		case "to":
			if recipients == "" {
				recipients = value
			}
		case "subject":
			if value != "" {
				subject = value
			}
		case "body":
			body = value
		}
	}
	first, _, _ := strings.Cut(recipients, ",")
	address, err := mail.ParseAddress(strings.TrimSpace(first))
	if err != nil {
		return "", "", "", errors.New("invalid unsubscribe address")
	}
	return address.Address, subject, body, nil
}

// One-click unsubscribe fetches a URL a stranger chose, from a host on a
// private network and a tailnet, so every limit below is deliberate.
const (
	unsubscribeTimeout   = 15 * time.Second
	unsubscribeRedirects = 3
	unsubscribeUserAgent = "unified-mail unsubscribe"
)

func (s *Server) postOneClick(ctx context.Context, target string) error {
	client := s.unsubscribeClient
	if client == nil {
		client = newUnsubscribeClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", unsubscribeUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the list answered %s", resp.Status)
	}
	return nil
}

// newUnsubscribeClient builds the one-click client: the guarded public client
// (see newPublicClient) with an overall timeout and https-only redirects.
func newUnsubscribeClient() *http.Client {
	return newPublicClient(publicClientConfig{Timeout: unsubscribeTimeout, CheckRedirect: checkUnsubscribeRedirect})
}

// checkUnsubscribeRedirect allows a few redirects, all of them https.
func checkUnsubscribeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > unsubscribeRedirects {
		return fmt.Errorf("more than %d redirects", unsubscribeRedirects)
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("redirect to non-https URL refused")
	}
	return nil
}
