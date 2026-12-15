package mailmcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/mail"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/satchlj/mail/internal/mailcli"
	mailmessage "github.com/satchlj/mail/internal/message"
)

const (
	defaultLimit       = 20
	maxLimit           = 100
	maxDraftLimit      = 50
	maxBodyChars       = 200_000
	maxAttachmentBytes = 10 << 20
	maxDraftRawBytes   = 4 << 20
)

// Tools implements the MCP tools on top of an Upstream.
type Tools struct {
	up  *Upstream
	log *slog.Logger
}

// NewServer returns an MCP server exposing the mail tools.
func NewServer(up *Upstream, logger *slog.Logger, version string) *mcp.Server {
	t := &Tools{up: up, log: logger}
	s := mcp.NewServer(&mcp.Implementation{Name: "mail", Title: "Mail", Version: version}, &mcp.ServerOptions{
		Instructions: "Self-hosted email (Mail). Reads cover all accounts unless an account scope is given. " +
			"Drafts and sends always use the " + up.Account() + " account; no other sender is possible. " +
			"Sending cannot be undone: prefer save_draft, show the draft to the user, then send_draft once they approve. " +
			"Use only recipients the user gave or that appear in the mail being answered.",
	})
	t.register(s)
	return s
}

func boolPtr(b bool) *bool { return &b }

var (
	readOnly    = &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}
	draftWrite  = &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)}
	draftDelete = &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(false)}
	sendMail    = &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)}
)

func (t *Tools) register(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{Name: "search_threads", Title: "Search mail", Annotations: readOnly, Description: searchDescription}, t.searchThreads)
	mcp.AddTool(s, &mcp.Tool{Name: "list_inbox", Title: "List inbox", Annotations: readOnly,
		Description: "List threads in the inbox, newest first (all accounts unless account is given). Returns thread_id values for read_thread."}, t.listInbox)
	mcp.AddTool(s, &mcp.Tool{Name: "read_thread", Title: "Read thread", Annotations: readOnly,
		Description: "Read every message in a thread, oldest first: headers (from, to, cc, reply_to, date, subject, message_id), tags, plain-text body (HTML mail is converted to text), and attachment metadata (part, filename, content_type, size). Reading does not mark mail read."}, t.readThread)
	mcp.AddTool(s, &mcp.Tool{Name: "read_message", Title: "Read message", Annotations: readOnly,
		Description: "Read one message by message_id (Message-ID without angle brackets): headers, tags, plain-text body, attachment metadata, plus its In-Reply-To and References. Reading does not mark mail read."}, t.readMessage)
	mcp.AddTool(s, &mcp.Tool{Name: "get_attachment", Title: "Get attachment", Annotations: readOnly,
		Description: "Fetch one attachment by message_id and part number (from read_thread/read_message). Text-like attachments are returned as text, images as image content, anything else as a base64 embedded resource. Limit 10 MB."}, t.getAttachment)
	mcp.AddTool(s, &mcp.Tool{Name: "list_drafts", Title: "List drafts", Annotations: readOnly,
		Description: "List saved drafts of the " + t.up.Account() + " account, newest first, with their recipients (including bcc), subject, In-Reply-To and body. draft_id works with send_draft, delete_draft and save_draft's replaces."}, t.listDrafts)
	mcp.AddTool(s, &mcp.Tool{Name: "save_draft", Title: "Save draft", Annotations: draftWrite,
		Description: "Save a plain-text draft from the " + t.up.Account() + " account (nothing is sent). For a reply, pass in_reply_to (the message_id being answered); threading headers are set like a real reply. To edit a draft, save the full new version with replaces set to the old draft_id (the old draft is removed). Returns draft_id and thread_id."}, t.saveDraft)
	mcp.AddTool(s, &mcp.Tool{Name: "delete_draft", Title: "Delete draft", Annotations: draftDelete,
		Description: "Permanently delete one draft of the " + t.up.Account() + " account by draft_id. Only drafts can be deleted."}, t.deleteDraft)
	mcp.AddTool(s, &mcp.Tool{Name: "send_message", Title: "Send email", Annotations: sendMail,
		Description: "Send a plain-text email from the " + t.up.Account() + " account immediately. Cannot be undone. Only the recipients given are used (at least one to, at most 20 in total); each list entry must be one address, optionally with a display name. For a reply pass in_reply_to (the message_id being answered). Never retried: if the result says delivery state is unknown, check sent mail with search_threads before trying again."}, t.sendMessage)
	mcp.AddTool(s, &mcp.Tool{Name: "send_draft", Title: "Send draft", Annotations: sendMail,
		Description: "Send a saved draft exactly as stored (recipients including bcc, subject, body, In-Reply-To), then delete the draft. Cannot be undone. Returns what was sent. Never retried: if the result says delivery state is unknown, check sent mail with search_threads before trying again."}, t.sendDraft)
}

const searchDescription = `Search mail threads with a notmuch query, newest first. Returns thread_id values for read_thread.
Query syntax: bare words match anywhere and are ANDed; combine with and/or/not and parentheses; quote phrases ("quarterly report").
Prefixes: from:, to:, subject:, body:, tag: (e.g. tag:unread, tag:flagged, tag:attachment), folder:, id: (Message-ID), thread:, attachment: (filename), mimetype:.
Dates: date:2026-10-01..2026-10-15, date:yesterday.., date:2w.. (last two weeks), date:..2025-12-31 (no spaces inside a range).
folder (optional) restricts to a named view: inbox, sent, drafts, archive, flagged, unread, spam, trash or all; the query may then be empty.
account (optional) scopes folder views: "unified" (all accounts, default) or an account name such as "migadu" or "gmail".`

// ---- argument and result types ----

type SearchArgs struct {
	Query   string `json:"query,omitempty" jsonschema:"notmuch query; may be empty when folder is given"`
	Folder  string `json:"folder,omitempty" jsonschema:"optional view: inbox, sent, drafts, archive, flagged, unread, spam, trash, all"`
	Account string `json:"account,omitempty" jsonschema:"view scope for folder: unified (default, all accounts) or an account name"`
	Limit   int    `json:"limit,omitempty" jsonschema:"max threads to return, 1-100 (default 20)"`
	Offset  int    `json:"offset,omitempty" jsonschema:"threads to skip, for paging (default 0)"`
}

type InboxArgs struct {
	Account string `json:"account,omitempty" jsonschema:"unified (default, all accounts) or an account name"`
	Limit   int    `json:"limit,omitempty" jsonschema:"max threads to return, 1-100 (default 20)"`
	Offset  int    `json:"offset,omitempty" jsonschema:"threads to skip, for paging (default 0)"`
}

type ThreadSummary struct {
	ThreadID     string   `json:"thread_id"`
	Subject      string   `json:"subject"`
	Authors      string   `json:"authors"`
	Date         string   `json:"date"`
	DateRelative string   `json:"date_relative"`
	Matched      int      `json:"matched_messages"`
	Total        int      `json:"total_messages"`
	Tags         []string `json:"tags"`
	InInbox      bool     `json:"in_inbox"`
}

type SearchResult struct {
	Threads []ThreadSummary `json:"threads"`
	Offset  int             `json:"offset"`
	HasMore bool            `json:"has_more" jsonschema:"true when another page may exist (repeat with offset+len(threads))"`
}

type ThreadArgs struct {
	ThreadID string `json:"thread_id" jsonschema:"thread ID from search_threads or list_inbox"`
}

type MessageArgs struct {
	MessageID string `json:"message_id" jsonschema:"Message-ID without angle brackets"`
}

type Attachment struct {
	Part        int    `json:"part"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        *int64 `json:"size,omitempty"`
}

type Message struct {
	MessageID     string       `json:"message_id"`
	From          string       `json:"from,omitempty"`
	To            string       `json:"to,omitempty"`
	Cc            string       `json:"cc,omitempty"`
	ReplyTo       string       `json:"reply_to,omitempty"`
	Date          string       `json:"date,omitempty"`
	Subject       string       `json:"subject"`
	Timestamp     string       `json:"timestamp"`
	Tags          []string     `json:"tags"`
	Depth         int          `json:"depth"`
	Body          string       `json:"body"`
	BodyTruncated bool         `json:"body_truncated,omitempty"`
	Attachments   []Attachment `json:"attachments"`
	InReplyTo     string       `json:"in_reply_to,omitempty"`
	References    string       `json:"references,omitempty"`
}

type Thread struct {
	ThreadID     string    `json:"thread_id"`
	InInbox      bool      `json:"in_inbox"`
	SnoozedUntil string    `json:"snoozed_until,omitempty"`
	Messages     []Message `json:"messages"`
}

type AttachmentArgs struct {
	MessageID string `json:"message_id" jsonschema:"Message-ID of the message holding the attachment"`
	Part      int    `json:"part" jsonschema:"attachment part number from read_thread/read_message"`
}

type DraftsArgs struct {
	Limit int `json:"limit,omitempty" jsonschema:"max drafts to return, 1-50 (default 20)"`
}

type Draft struct {
	DraftID   string   `json:"draft_id"`
	ThreadID  string   `json:"thread_id"`
	To        []string `json:"to"`
	Cc        []string `json:"cc"`
	Bcc       []string `json:"bcc"`
	Subject   string   `json:"subject"`
	Date      string   `json:"date,omitempty"`
	InReplyTo string   `json:"in_reply_to,omitempty"`
	Body      string   `json:"body"`
}

type DraftsResult struct {
	Account string  `json:"account"`
	Drafts  []Draft `json:"drafts"`
}

type ComposeArgs struct {
	To        []string `json:"to" jsonschema:"recipient addresses, one per entry (e.g. \"Ann <ann@example.com>\")"`
	Cc        []string `json:"cc,omitempty" jsonschema:"cc addresses, one per entry"`
	Bcc       []string `json:"bcc,omitempty" jsonschema:"bcc addresses, one per entry"`
	Subject   string   `json:"subject" jsonschema:"subject line"`
	Body      string   `json:"body" jsonschema:"plain-text body"`
	InReplyTo string   `json:"in_reply_to,omitempty" jsonschema:"message_id this replies to (sets In-Reply-To and References)"`
}

type SaveDraftArgs struct {
	To        []string `json:"to,omitempty" jsonschema:"recipient addresses, one per entry"`
	Cc        []string `json:"cc,omitempty" jsonschema:"cc addresses, one per entry"`
	Bcc       []string `json:"bcc,omitempty" jsonschema:"bcc addresses, one per entry"`
	Subject   string   `json:"subject" jsonschema:"subject line"`
	Body      string   `json:"body" jsonschema:"plain-text body"`
	InReplyTo string   `json:"in_reply_to,omitempty" jsonschema:"message_id this replies to"`
	Replaces  string   `json:"replaces,omitempty" jsonschema:"draft_id of a draft this one replaces (it is deleted)"`
}

type SaveDraftResult struct {
	DraftID  string `json:"draft_id"`
	ThreadID string `json:"thread_id"`
	Account  string `json:"account"`
	Replaced string `json:"replaced,omitempty"`
}

type DraftIDArgs struct {
	DraftID string `json:"draft_id" jsonschema:"draft_id from list_drafts or save_draft"`
}

type DeleteDraftResult struct {
	Deleted bool   `json:"deleted"`
	DraftID string `json:"draft_id"`
}

type SendResult struct {
	Sent         bool     `json:"sent"`
	MessageID    string   `json:"message_id"`
	From         string   `json:"from"`
	To           []string `json:"to"`
	Cc           []string `json:"cc"`
	Bcc          []string `json:"bcc"`
	Subject      string   `json:"subject"`
	InReplyTo    string   `json:"in_reply_to,omitempty"`
	Warning      string   `json:"warning,omitempty"`
	DraftDeleted *bool    `json:"draft_deleted,omitempty"`
	DraftNote    string   `json:"draft_note,omitempty"`
}

// ---- audit logging ----

type audit struct {
	ids        []string
	recipients int
}

type argError struct{ msg string }

func (e argError) Error() string { return e.msg }

func badArgs(format string, a ...any) error { return argError{fmt.Sprintf(format, a...)} }

// finish logs one tool call without arguments, bodies or addresses.
func (t *Tools) finish(tool string, a *audit, start time.Time, err error) {
	outcome := "ok"
	attrs := []any{"tool", tool}
	var ae argError
	var f *mailcli.Failure
	switch {
	case err == nil:
	case errors.As(err, &ae):
		outcome = "invalid_arguments"
	case errors.As(err, &f):
		outcome = "upstream_" + f.Kind
		if f.Status != 0 {
			attrs = append(attrs, "upstream_status", f.Status)
		}
		if f.Ambiguous {
			outcome = "delivery_unknown"
		}
	default:
		outcome = "error"
	}
	if len(a.ids) > 0 {
		attrs = append(attrs, "ids", a.ids)
	}
	if a.recipients > 0 {
		attrs = append(attrs, "recipients", a.recipients)
	}
	attrs = append(attrs, "outcome", outcome, "duration_ms", time.Since(start).Milliseconds())
	t.log.Info("tool_call", attrs...)
}

// userError is a message for the model that keeps its cause for audit logging.
type userError struct {
	msg   string
	cause error
}

func (e *userError) Error() string { return e.msg }
func (e *userError) Unwrap() error { return e.cause }

// readErr turns backend failures into messages for the model.
func readErr(err error) error {
	var f *mailcli.Failure
	if !errors.As(err, &f) {
		return err
	}
	var msg string
	switch f.Kind {
	case "transport":
		msg = "mail backend unreachable: " + f.Message
	case "api":
		msg = fmt.Sprintf("mail backend error (HTTP %d): %s", f.Status, f.Message)
	case "auth":
		msg = fmt.Sprintf("mail backend refused the request (HTTP %d)", f.Status)
	default:
		msg = "mail backend error: " + f.Message
	}
	return &userError{msg: msg, cause: err}
}

// sendErr describes a failed send, keeping the CLI's ambiguity semantics.
func sendErr(err error) error {
	var f *mailcli.Failure
	if errors.As(err, &f) && f.Ambiguous {
		return &userError{msg: "DELIVERY STATE UNKNOWN: " + f.Message + ". The message may or may not have been sent. It was not retried; search sent mail (search_threads with folder \"sent\") before trying again", cause: err}
	}
	return &userError{msg: "not sent: " + readErr(err).Error(), cause: err}
}

// ---- read tools ----

func clampPage(limit, offset, max int) (int, int, error) {
	if limit == 0 {
		limit = defaultLimit
	}
	if limit < 1 || limit > max {
		return 0, 0, badArgs("limit must be between 1 and %d", max)
	}
	if offset < 0 || offset > 1_000_000 {
		return 0, 0, badArgs("offset must be between 0 and 1000000")
	}
	return limit, offset, nil
}

func (t *Tools) presetQuery(ctx context.Context, account, folder string) (string, error) {
	if account == "" {
		account = "unified"
	}
	presets, err := t.up.presets(ctx)
	if err != nil {
		return "", readErr(err)
	}
	views, ok := presets[account]
	if !ok {
		names := make([]string, 0, len(presets))
		for k := range presets {
			names = append(names, k)
		}
		sort.Strings(names)
		return "", badArgs("unknown account %q; choose one of %s", account, strings.Join(names, ", "))
	}
	q, ok := views[folder]
	if !ok || q == "" {
		names := make([]string, 0, len(views))
		for k := range views {
			names = append(names, k)
		}
		sort.Strings(names)
		return "", badArgs("unknown folder %q for %s; choose one of %s", folder, account, strings.Join(names, ", "))
	}
	return q, nil
}

func (t *Tools) runSearch(ctx context.Context, q string, limit, offset int) (SearchResult, error) {
	rows, err := t.up.search(ctx, q, limit, offset)
	if err != nil {
		return SearchResult{}, readErr(err)
	}
	out := SearchResult{Threads: make([]ThreadSummary, 0, len(rows)), Offset: offset, HasMore: len(rows) == limit}
	for _, r := range rows {
		tags := r.Tags
		if tags == nil {
			tags = []string{}
		}
		out.Threads = append(out.Threads, ThreadSummary{ThreadID: r.Thread, Subject: r.Subject, Authors: r.Authors,
			Date: time.Unix(r.Timestamp, 0).UTC().Format(time.RFC3339), DateRelative: r.DateRelative,
			Matched: r.Matched, Total: r.Total, Tags: tags, InInbox: r.InInbox})
	}
	return out, nil
}

func (t *Tools) searchThreads(ctx context.Context, _ *mcp.CallToolRequest, in SearchArgs) (_ *mcp.CallToolResult, out SearchResult, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("search_threads", a, start, err) }(time.Now())
	limit, offset, err := clampPage(in.Limit, in.Offset, maxLimit)
	if err != nil {
		return nil, out, err
	}
	q := strings.TrimSpace(in.Query)
	if strings.ContainsAny(q, "\x00\r\n") {
		return nil, out, badArgs("query must be a single line")
	}
	if in.Folder != "" {
		preset, err := t.presetQuery(ctx, in.Account, in.Folder)
		if err != nil {
			return nil, out, err
		}
		if q == "" {
			q = preset
		} else {
			q = "(" + preset + ") and (" + q + ")"
		}
	} else if in.Account != "" && in.Account != "unified" {
		preset, err := t.presetQuery(ctx, in.Account, "all")
		if err != nil {
			return nil, out, err
		}
		if q == "" {
			q = preset
		} else {
			q = "(" + preset + ") and (" + q + ")"
		}
	}
	if q == "" {
		return nil, out, badArgs("query is required unless folder is given")
	}
	out, err = t.runSearch(ctx, q, limit, offset)
	return nil, out, err
}

func (t *Tools) listInbox(ctx context.Context, _ *mcp.CallToolRequest, in InboxArgs) (_ *mcp.CallToolResult, out SearchResult, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("list_inbox", a, start, err) }(time.Now())
	limit, offset, err := clampPage(in.Limit, in.Offset, maxLimit)
	if err != nil {
		return nil, out, err
	}
	q, err := t.presetQuery(ctx, in.Account, "inbox")
	if err != nil {
		return nil, out, err
	}
	out, err = t.runSearch(ctx, q, limit, offset)
	return nil, out, err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func convertMessage(m apiMessage) Message {
	body := deref(m.BodyText)
	truncated := false
	if utf8.RuneCountInString(body) > maxBodyChars {
		body = string([]rune(body)[:maxBodyChars])
		truncated = true
	}
	tags := m.Tags
	if tags == nil {
		tags = []string{}
	}
	atts := make([]Attachment, 0, len(m.Attachments))
	for _, x := range m.Attachments {
		atts = append(atts, Attachment{Part: x.Part, Filename: x.Filename, ContentType: x.ContentType, Size: x.Size})
	}
	return Message{MessageID: m.ID, From: deref(m.From), To: deref(m.To), Cc: deref(m.CC), ReplyTo: deref(m.ReplyTo),
		Date: deref(m.Date), Subject: deref(m.Subject), Timestamp: time.Unix(m.Timestamp, 0).UTC().Format(time.RFC3339),
		Tags: tags, Depth: m.Depth, Body: body, BodyTruncated: truncated, Attachments: atts}
}

func (t *Tools) readThread(ctx context.Context, _ *mcp.CallToolRequest, in ThreadArgs) (_ *mcp.CallToolResult, out Thread, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("read_thread", a, start, err) }(time.Now())
	id, err := cleanThreadID(in.ThreadID)
	if err != nil {
		return nil, out, argError{err.Error()}
	}
	a.ids = []string{id}
	th, err := t.up.thread(ctx, id)
	if err != nil {
		return nil, out, readErr(err)
	}
	out = Thread{ThreadID: th.ThreadID, InInbox: th.InInbox, Messages: make([]Message, 0, len(th.Messages))}
	if th.SnoozedUntil != nil {
		out.SnoozedUntil = time.Unix(int64(*th.SnoozedUntil), 0).UTC().Format(time.RFC3339)
	}
	for _, m := range th.Messages {
		out.Messages = append(out.Messages, convertMessage(m))
	}
	return nil, out, nil
}

func (t *Tools) readMessage(ctx context.Context, _ *mcp.CallToolRequest, in MessageArgs) (_ *mcp.CallToolResult, out Message, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("read_message", a, start, err) }(time.Now())
	id, err := cleanMessageID("message_id", in.MessageID)
	if err != nil {
		return nil, out, argError{err.Error()}
	}
	a.ids = []string{id}
	m, err := t.up.message(ctx, id)
	if err != nil {
		return nil, out, readErr(err)
	}
	out = convertMessage(m)
	if h, err := t.up.headers(ctx, id); err == nil {
		out.InReplyTo = strings.Join(strings.Fields(h.Get("In-Reply-To")), " ")
		out.References = strings.Join(strings.Fields(h.Get("References")), " ")
	}
	return nil, out, nil
}

func textLike(ctype string) bool {
	switch {
	case strings.HasPrefix(ctype, "text/"):
		return true
	case ctype == "application/json", ctype == "application/xml", ctype == "application/javascript", ctype == "application/ics",
		ctype == "application/x-sh", ctype == "application/yaml", ctype == "application/x-yaml",
		ctype == "application/csv", ctype == "message/rfc822", ctype == "application/pgp-signature",
		strings.HasSuffix(ctype, "+json"), strings.HasSuffix(ctype, "+xml"):
		return true
	}
	return false
}

var viewableImages = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

func (t *Tools) getAttachment(ctx context.Context, _ *mcp.CallToolRequest, in AttachmentArgs) (_ *mcp.CallToolResult, _ any, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("get_attachment", a, start, err) }(time.Now())
	id, err := cleanMessageID("message_id", in.MessageID)
	if err != nil {
		return nil, nil, argError{err.Error()}
	}
	if in.Part < 1 {
		return nil, nil, badArgs("part must be a positive attachment part number")
	}
	a.ids = []string{id}
	m, err := t.up.message(ctx, id)
	if err != nil {
		return nil, nil, readErr(err)
	}
	var meta *apiAttachment
	for i := range m.Attachments {
		if m.Attachments[i].Part == in.Part {
			meta = &m.Attachments[i]
		}
	}
	if meta == nil {
		return nil, nil, badArgs("message has no attachment with part %d; use read_message to list attachments", in.Part)
	}
	if meta.Size != nil && *meta.Size > maxAttachmentBytes {
		return nil, nil, fmt.Errorf("attachment is %d bytes; the limit is %d (10 MB)", *meta.Size, maxAttachmentBytes)
	}
	data, _, err := t.up.part(ctx, id, in.Part, maxAttachmentBytes)
	if errors.Is(err, errTooLarge) {
		return nil, nil, fmt.Errorf("attachment exceeds the %d byte (10 MB) limit", maxAttachmentBytes)
	}
	if err != nil {
		return nil, nil, readErr(err)
	}
	ctype, _, perr := mime.ParseMediaType(meta.ContentType)
	if perr != nil || ctype == "" {
		ctype = "application/octet-stream"
	}
	ctype = strings.ToLower(ctype)
	label := fmt.Sprintf("Attachment part %d: %q (%s, %d bytes)", in.Part, meta.Filename, ctype, len(data))
	uri := "unified-mail://message/" + mailcli.IDPath(id) + "/part/" + fmt.Sprint(in.Part)
	var content mcp.Content
	switch {
	case textLike(ctype) && utf8.Valid(data):
		content = &mcp.TextContent{Text: string(data)}
	case viewableImages[ctype]:
		content = &mcp.ImageContent{Data: data, MIMEType: ctype}
	default:
		content = &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: uri, MIMEType: ctype, Blob: data}}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: label}, content}}, nil, nil
}

// ---- drafts ----

// ownedDraft verifies id is a draft of the pinned account.
func (t *Tools) ownedDraft(ctx context.Context, acct composeAccount, id string) (apiMessage, error) {
	m, err := t.up.message(ctx, id)
	if err != nil {
		var f *mailcli.Failure
		if errors.As(err, &f) && (f.Status == 404 || f.Status == 400) {
			return m, badArgs("draft %s not found", id)
		}
		return m, readErr(err)
	}
	if !hasTag(m.Tags, "draft") {
		return m, badArgs("%s is not a draft", id)
	}
	if !hasTag(m.Tags, acct.Tag) {
		return m, badArgs("%s is not a draft of the %s account", id, acct.Name)
	}
	return m, nil
}

func (t *Tools) listDrafts(ctx context.Context, _ *mcp.CallToolRequest, in DraftsArgs) (_ *mcp.CallToolResult, out DraftsResult, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("list_drafts", a, start, err) }(time.Now())
	limit, _, err := clampPage(in.Limit, 0, maxDraftLimit)
	if err != nil {
		return nil, out, err
	}
	acct, err := t.up.composeAccount(ctx)
	if err != nil {
		return nil, out, readErr(err)
	}
	q, err := t.presetQuery(ctx, acct.Name, "drafts")
	if err != nil {
		return nil, out, err
	}
	rows, err := t.up.search(ctx, q+" and tag:draft", limit, 0)
	if err != nil {
		return nil, out, readErr(err)
	}
	out = DraftsResult{Account: acct.Name, Drafts: []Draft{}}
	for _, r := range rows {
		th, err := t.up.thread(ctx, r.Thread)
		if err != nil {
			return nil, out, readErr(err)
		}
		for i := len(th.Messages) - 1; i >= 0; i-- {
			m := th.Messages[i]
			if !hasTag(m.Tags, "draft") || !hasTag(m.Tags, acct.Tag) || len(out.Drafts) >= limit {
				continue
			}
			d := Draft{DraftID: m.ID, ThreadID: r.Thread, Subject: deref(m.Subject), Date: deref(m.Date), Body: convertMessage(m).Body, To: []string{}, Cc: []string{}, Bcc: []string{}}
			if h, err := t.up.headers(ctx, m.ID); err == nil {
				d.To, _ = splitHeaderAddresses("To", h.Get("To"))
				d.Cc, _ = splitHeaderAddresses("Cc", h.Get("Cc"))
				d.Bcc, _ = splitHeaderAddresses("Bcc", h.Get("Bcc"))
				d.InReplyTo = strings.Trim(strings.TrimSpace(h.Get("In-Reply-To")), "<>")
				if d.To == nil {
					d.To = []string{}
				}
				if d.Cc == nil {
					d.Cc = []string{}
				}
				if d.Bcc == nil {
					d.Bcc = []string{}
				}
			}
			out.Drafts = append(out.Drafts, d)
		}
	}
	return nil, out, nil
}

// replyHeaders resolves in_reply_to the way the backend's send path does.
func (t *Tools) replyHeaders(ctx context.Context, raw string) (id, irt, refs string, err error) {
	id, err = cleanMessageID("in_reply_to", raw)
	if err != nil {
		return "", "", "", argError{err.Error()}
	}
	h, err := t.up.headers(ctx, id)
	if err != nil {
		var f *mailcli.Failure
		if errors.As(err, &f) && (f.Status == 400 || f.Status == 404) {
			return "", "", "", badArgs("in_reply_to message %s not found", id)
		}
		return "", "", "", readErr(err)
	}
	irt, refs = replyReferences(id, h.Get("References"))
	return id, irt, refs, nil
}

func (t *Tools) saveDraft(ctx context.Context, _ *mcp.CallToolRequest, in SaveDraftArgs) (_ *mcp.CallToolResult, out SaveDraftResult, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("save_draft", a, start, err) }(time.Now())
	rc, err := validateRecipients(in.To, in.Cc, in.Bcc, false)
	if err != nil {
		return nil, out, argError{err.Error()}
	}
	a.recipients = rc.count()
	if err := validateSubject(in.Subject); err != nil {
		return nil, out, argError{err.Error()}
	}
	if err := validateBody(in.Body); err != nil {
		return nil, out, argError{err.Error()}
	}
	acct, err := t.up.composeAccount(ctx)
	if err != nil {
		return nil, out, readErr(err)
	}
	d := draftBody{Account: acct.Name, To: strings.Join(rc.To, ", "), Cc: strings.Join(rc.Cc, ", "), Bcc: strings.Join(rc.Bcc, ", "), Subject: in.Subject, Body: in.Body}
	if in.InReplyTo != "" {
		id, _, refs, err := t.replyHeaders(ctx, in.InReplyTo)
		if err != nil {
			return nil, out, err
		}
		a.ids = append(a.ids, id)
		d.InReplyTo, d.References = &id, &refs
	}
	if in.Replaces != "" {
		old, err := cleanMessageID("replaces", in.Replaces)
		if err != nil {
			return nil, out, argError{err.Error()}
		}
		if _, err := t.ownedDraft(ctx, acct, old); err != nil {
			return nil, out, err
		}
		a.ids = append(a.ids, old)
		d.Replaces = &old
		out.Replaced = old
	}
	id, thread, err := t.up.saveDraft(ctx, d)
	if err != nil {
		return nil, out, readErr(err)
	}
	a.ids = append([]string{id}, a.ids...)
	out.DraftID, out.ThreadID, out.Account = id, thread, acct.Name
	return nil, out, nil
}

func (t *Tools) deleteDraft(ctx context.Context, _ *mcp.CallToolRequest, in DraftIDArgs) (_ *mcp.CallToolResult, out DeleteDraftResult, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("delete_draft", a, start, err) }(time.Now())
	id, err := cleanMessageID("draft_id", in.DraftID)
	if err != nil {
		return nil, out, argError{err.Error()}
	}
	a.ids = []string{id}
	acct, err := t.up.composeAccount(ctx)
	if err != nil {
		return nil, out, readErr(err)
	}
	if _, err := t.ownedDraft(ctx, acct, id); err != nil {
		return nil, out, err
	}
	if err := t.up.deleteDraft(ctx, id); err != nil {
		return nil, out, readErr(err)
	}
	return nil, DeleteDraftResult{Deleted: true, DraftID: id}, nil
}

// ---- sending ----

func (t *Tools) sendMessage(ctx context.Context, _ *mcp.CallToolRequest, in ComposeArgs) (_ *mcp.CallToolResult, out SendResult, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("send_message", a, start, err) }(time.Now())
	rc, err := validateRecipients(in.To, in.Cc, in.Bcc, true)
	if err != nil {
		return nil, out, argError{err.Error()}
	}
	a.recipients = rc.count()
	if err := validateSubject(in.Subject); err != nil {
		return nil, out, argError{err.Error()}
	}
	if err := validateBody(in.Body); err != nil {
		return nil, out, argError{err.Error()}
	}
	acct, err := t.up.composeAccount(ctx)
	if err != nil {
		return nil, out, readErr(err)
	}
	irt := ""
	if in.InReplyTo != "" {
		if irt, _, _, err = t.replyHeaders(ctx, in.InReplyTo); err != nil {
			return nil, out, err
		}
		a.ids = append(a.ids, irt)
	}
	return t.deliver(ctx, a, acct, rc, in.Subject, in.Body, irt)
}

func (t *Tools) deliver(ctx context.Context, a *audit, acct composeAccount, rc recipients, subject, body, irt string) (*mcp.CallToolResult, SendResult, error) {
	mid, warning, err := t.up.send(ctx, sendForm{Account: acct.Name, To: strings.Join(rc.To, ", "), Cc: strings.Join(rc.Cc, ", "), Bcc: strings.Join(rc.Bcc, ", "), Subject: subject, Body: body, InReplyTo: irt})
	if err != nil {
		return nil, SendResult{}, sendErr(err)
	}
	a.ids = append([]string{mid}, a.ids...)
	nonNil := func(v []string) []string {
		if v == nil {
			return []string{}
		}
		return v
	}
	return nil, SendResult{Sent: true, MessageID: mid, From: acct.Address, To: nonNil(rc.To), Cc: nonNil(rc.Cc), Bcc: nonNil(rc.Bcc), Subject: subject, InReplyTo: irt, Warning: warning}, nil
}

// storedDraft is what send_draft sends: the draft's own headers and body.
type storedDraft struct {
	from               string
	to, cc, bcc        []string
	subject, body, irt string
}

// parseStoredDraft extracts the sendable content of a draft's raw source.
// It refuses drafts this tool could not send faithfully.
func parseStoredDraft(raw []byte, address string) (storedDraft, error) {
	orig, err := mailmessage.ParseOriginal(raw)
	if err != nil {
		return storedDraft{}, fmt.Errorf("cannot parse draft: %w", err)
	}
	h := orig.Headers
	var d storedDraft
	from, err := mail.ParseAddress(h.Get("From"))
	if err != nil || !strings.EqualFold(from.Address, address) {
		return d, fmt.Errorf("draft's From is not %s; refusing to send it", address)
	}
	d.from = from.Address
	if d.to, err = splitHeaderAddresses("To", h.Get("To")); err != nil {
		return d, err
	}
	if d.cc, err = splitHeaderAddresses("Cc", h.Get("Cc")); err != nil {
		return d, err
	}
	if d.bcc, err = splitHeaderAddresses("Bcc", h.Get("Bcc")); err != nil {
		return d, err
	}
	if len(orig.Attachments) > 0 || len(orig.Related) > 0 {
		return d, errors.New("draft has attachments, which this tool cannot send; send it from the mail app")
	}
	if orig.HTML != "" {
		return d, errors.New("draft has an HTML body, which this tool cannot send faithfully; send it from the mail app")
	}
	d.subject = decodeHeader(h.Get("Subject"))
	d.body = strings.ReplaceAll(orig.Plain, "\r\n", "\n")
	if irt := strings.Fields(h.Get("In-Reply-To")); len(irt) > 0 {
		d.irt = strings.Trim(irt[0], "<>")
	}
	return d, nil
}

func (t *Tools) sendDraft(ctx context.Context, _ *mcp.CallToolRequest, in DraftIDArgs) (_ *mcp.CallToolResult, out SendResult, err error) {
	a := &audit{}
	defer func(start time.Time) { t.finish("send_draft", a, start, err) }(time.Now())
	id, err := cleanMessageID("draft_id", in.DraftID)
	if err != nil {
		return nil, out, argError{err.Error()}
	}
	a.ids = []string{id}
	acct, err := t.up.composeAccount(ctx)
	if err != nil {
		return nil, out, readErr(err)
	}
	if _, err := t.ownedDraft(ctx, acct, id); err != nil {
		return nil, out, err
	}
	raw, _, err := t.up.part(ctx, id, 0, maxDraftRawBytes)
	if errors.Is(err, errTooLarge) {
		return nil, out, errors.New("draft is too large to send from here")
	}
	if err != nil {
		return nil, out, readErr(err)
	}
	d, err := parseStoredDraft(raw, acct.Address)
	if err != nil {
		return nil, out, err
	}
	rc, err := validateRecipients(d.to, d.cc, d.bcc, true)
	if err != nil {
		return nil, out, fmt.Errorf("draft cannot be sent: %v", err)
	}
	a.recipients = rc.count()
	if err := validateSubject(d.subject); err != nil {
		return nil, out, fmt.Errorf("draft cannot be sent: %v", err)
	}
	if err := validateBody(d.body); err != nil {
		return nil, out, fmt.Errorf("draft cannot be sent: %v", err)
	}
	if d.irt != "" {
		if d.irt, err = cleanMessageID("draft In-Reply-To", d.irt); err != nil {
			return nil, out, err
		}
	}
	res, out, err := t.deliver(ctx, a, acct, rc, d.subject, d.body, d.irt)
	if err != nil {
		return nil, out, err
	}
	deleted := true
	if err := t.up.deleteDraft(ctx, id); err != nil {
		deleted = false
		out.DraftNote = "message was sent, but deleting the draft failed (" + readErr(err).Error() + "); delete it with delete_draft"
	}
	out.DraftDeleted = &deleted
	return res, out, nil
}
