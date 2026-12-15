// Package mailmcp exposes the unified-mail API to MCP clients (claude.ai
// custom connectors) as a small set of search/read/draft/send tools.
package mailmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/mailcli"
)

// Upstream is the unified-mail backend API, with every compose operation
// pinned to one account.
type Upstream struct {
	c       *mailcli.Client
	account string
}

// NewUpstream returns a client for the API at baseURL. account is the only
// account drafts and sends may use.
func NewUpstream(baseURL string, timeout time.Duration, account string) (*Upstream, error) {
	if strings.TrimSpace(account) == "" {
		return nil, errors.New("account name is required")
	}
	c, err := mailcli.NewClient(baseURL, timeout, "unified-mail-mcp/1")
	if err != nil {
		return nil, err
	}
	return &Upstream{c: c, account: account}, nil
}

// Account is the pinned compose account name.
func (u *Upstream) Account() string { return u.account }

type apiAccount struct {
	Name    string  `json:"name"`
	Tag     string  `json:"tag"`
	Kind    string  `json:"kind"`
	Address *string `json:"address"`
}

type apiAttachment struct {
	Part        int    `json:"part"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        *int64 `json:"size"`
}

type apiMessage struct {
	ID          string          `json:"id"`
	Timestamp   int64           `json:"timestamp"`
	Tags        []string        `json:"tags"`
	From        *string         `json:"from"`
	ReplyTo     *string         `json:"reply_to"`
	To          *string         `json:"to"`
	CC          *string         `json:"cc"`
	Subject     *string         `json:"subject"`
	Date        *string         `json:"date"`
	Attachments []apiAttachment `json:"attachments"`
	BodyText    *string         `json:"body_text"`
	Depth       int             `json:"depth"`
}

type apiThread struct {
	ThreadID     string       `json:"thread_id"`
	InInbox      bool         `json:"in_inbox"`
	SnoozedUntil *float64     `json:"snoozed_until"`
	Messages     []apiMessage `json:"messages"`
}

type searchRow struct {
	Thread       string   `json:"thread"`
	Timestamp    int64    `json:"timestamp"`
	DateRelative string   `json:"date_relative"`
	Matched      int      `json:"matched"`
	Total        int      `json:"total"`
	Authors      string   `json:"authors"`
	Subject      string   `json:"subject"`
	Tags         []string `json:"tags"`
	InInbox      bool     `json:"in_inbox"`
}

// composeAccount is the pinned account as the backend reports it.
type composeAccount struct {
	Name    string
	Tag     string
	Address string
}

func (u *Upstream) getJSON(ctx context.Context, path string, out any) error {
	raw, err := u.c.JSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("unexpected backend response shape: %w", err)
	}
	return nil
}

// composeAccount looks up the pinned account in GET /api/config and refuses
// to continue unless it exists with a send address.
func (u *Upstream) composeAccount(ctx context.Context) (composeAccount, error) {
	var cfg struct {
		Accounts []apiAccount `json:"accounts"`
	}
	if err := u.getJSON(ctx, "/api/config", &cfg); err != nil {
		return composeAccount{}, err
	}
	for _, a := range cfg.Accounts {
		if a.Name == u.account {
			if a.Address == nil || *a.Address == "" {
				return composeAccount{}, fmt.Errorf("account %q has no send address", u.account)
			}
			return composeAccount{Name: a.Name, Tag: a.Tag, Address: *a.Address}, nil
		}
	}
	return composeAccount{}, fmt.Errorf("pinned account %q is not configured on the backend", u.account)
}

func (u *Upstream) presets(ctx context.Context) (map[string]map[string]string, error) {
	var p map[string]map[string]string
	return p, u.getJSON(ctx, "/api/queries", &p)
}

func (u *Upstream) search(ctx context.Context, q string, limit, offset int) ([]searchRow, error) {
	v := url.Values{"q": {q}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
	var rows []searchRow
	if err := u.getJSON(ctx, "/api/search?"+v.Encode(), &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (u *Upstream) thread(ctx context.Context, id string) (apiThread, error) {
	var t apiThread
	return t, u.getJSON(ctx, "/api/thread/"+mailcli.IDPath(id), &t)
}

func (u *Upstream) message(ctx context.Context, id string) (apiMessage, error) {
	var m apiMessage
	return m, u.getJSON(ctx, "/api/message/"+mailcli.IDPath(id), &m)
}

var errTooLarge = errors.New("too large")

// part downloads MIME part n of message id. Part 0 is the raw RFC 5322
// message. More than max bytes is errTooLarge.
func (u *Upstream) part(ctx context.Context, id string, n int, max int64) ([]byte, string, error) {
	r, err := u.c.Request(ctx, http.MethodGet, "/api/message/"+mailcli.IDPath(id)+"/part/"+strconv.Itoa(n), "", nil)
	if err != nil {
		return nil, "", err
	}
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, "", fmt.Errorf("download interrupted: %w", err)
	}
	if int64(len(data)) > max {
		return nil, "", errTooLarge
	}
	ctype, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return data, ctype, nil
}

// headers reads only the header block of message id's raw source.
func (u *Upstream) headers(ctx context.Context, id string) (mail.Header, error) {
	r, err := u.c.Request(ctx, http.MethodGet, "/api/message/"+mailcli.IDPath(id)+"/part/0", "", nil)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	msg, err := mail.ReadMessage(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("cannot parse message headers: %w", err)
	}
	return msg.Header, nil
}

type draftBody struct {
	Account    string  `json:"account"`
	To         string  `json:"to"`
	Cc         string  `json:"cc"`
	Bcc        string  `json:"bcc"`
	Subject    string  `json:"subject"`
	Body       string  `json:"body"`
	InReplyTo  *string `json:"in_reply_to,omitempty"`
	References *string `json:"references,omitempty"`
	Replaces   *string `json:"replaces,omitempty"`
}

func (u *Upstream) saveDraft(ctx context.Context, d draftBody) (string, string, error) {
	if d.Account != u.account {
		return "", "", fmt.Errorf("refusing account %q; only %q may be used", d.Account, u.account)
	}
	raw, err := u.c.JSON(ctx, http.MethodPost, "/api/draft", d)
	if err != nil {
		return "", "", err
	}
	var out struct {
		ID     string  `json:"id"`
		Thread *string `json:"thread"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" {
		return "", "", errors.New("unexpected draft response from backend")
	}
	thread := ""
	if out.Thread != nil {
		thread = *out.Thread
	}
	return out.ID, thread, nil
}

func (u *Upstream) deleteDraft(ctx context.Context, id string) error {
	_, err := u.c.JSON(ctx, http.MethodDelete, "/api/draft/"+mailcli.IDPath(id), nil)
	return err
}

type sendForm struct {
	Account, To, Cc, Bcc, Subject, Body, InReplyTo string
}

// send posts one message to /api/send. It is never retried.
func (u *Upstream) send(ctx context.Context, f sendForm) (string, string, error) {
	if f.Account != u.account {
		return "", "", fmt.Errorf("refusing account %q; only %q may be used", f.Account, u.account)
	}
	v := url.Values{"account": {f.Account}, "to": {f.To}, "cc": {f.Cc}, "bcc": {f.Bcc}, "subject": {f.Subject}, "body": {f.Body}}
	if f.InReplyTo != "" {
		v.Set("in_reply_to", f.InReplyTo)
	}
	r, err := u.c.Request(ctx, http.MethodPost, "/api/send", "application/x-www-form-urlencoded", strings.NewReader(v.Encode()))
	if err != nil {
		return "", "", err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return "", "", &mailcli.Failure{Kind: "transport", Message: "send response interrupted", Ambiguous: true}
	}
	var out struct {
		OK        bool   `json:"ok"`
		MessageID string `json:"message_id"`
		Warning   string `json:"warning"`
	}
	if json.Unmarshal(b, &out) != nil || !out.OK {
		return "", "", &mailcli.Failure{Kind: "protocol", Message: "send returned an unexpected response", Ambiguous: true}
	}
	return strings.Trim(out.MessageID, "<>"), out.Warning, nil
}
