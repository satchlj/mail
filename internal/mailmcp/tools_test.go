package mailmcp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/satchlj/mail/internal/mailcli"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func mustUpstream(t *testing.T, base string) *Upstream {
	t.Helper()
	u, err := NewUpstream(base, 5*time.Second, "migadu")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type fakeMsg struct {
	json map[string]any
	raw  string
}

// fakeBackend imitates the unified-mail API endpoints the tools use.
type fakeBackend struct {
	mu        sync.Mutex
	msgs      map[string]fakeMsg
	threads   map[string][]string
	queries   []string
	drafts    []map[string]any
	deleted   []string
	sends     []url.Values
	sendMode  string // "", "502", "hangup"
	noMigadu  bool
	newDraftN int
}

func newFakeBackend() *fakeBackend {
	b := &fakeBackend{msgs: map[string]fakeMsg{}, threads: map[string][]string{}}
	b.add("00000000000000a1", "orig@example.com", []string{"inbox", "migadu"}, "From: Ann <ann@example.com>\r\nTo: alice@example.net\r\nSubject: Hello\r\nMessage-ID: <orig@example.com>\r\nReferences: <root@example.com>\r\n\r\nhi\r\n")
	b.add("00000000000000a1", "d1@example.net", []string{"draft", "migadu"}, storedDraftRaw("d1@example.net", "<orig@example.com>"))
	b.add("00000000000000a2", "gd@gmail.com", []string{"draft", "gmail"}, "From: alice@gmail.com\r\nTo: x@example.com\r\nSubject: g\r\n\r\nx\r\n")
	return b
}

func storedDraftRaw(id, irt string) string {
	s := "From: alice@example.net\r\nTo: Alice <alice@example.net>\r\nBcc: hidden@example.net\r\nSubject: Re: Hello\r\nMessage-ID: <" + id + ">\r\n"
	if irt != "" {
		s += "In-Reply-To: " + irt + "\r\nReferences: <root@example.com> " + irt + "\r\n"
	}
	return s + "X-Unified-Mail-Draft: 1\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nDraft body\r\n"
}

func (b *fakeBackend) add(thread, id string, tags []string, raw string) {
	subject := "Hello"
	b.msgs[id] = fakeMsg{raw: raw, json: map[string]any{"id": id, "timestamp": 1761400000, "tags": tags, "from": "Ann <ann@example.com>",
		"to": "alice@example.net", "cc": nil, "reply_to": nil, "subject": subject, "date": "Sat, 25 Oct 2025 10:00:00 +0000",
		"attachments": []map[string]any{{"part": 2, "filename": "notes.txt", "content_type": "text/plain", "size": 5}, {"part": 3, "filename": "a.pdf", "content_type": "application/pdf", "size": 4}},
		"body_html":   nil, "body_text": "body of " + id, "depth": 0, "unsubscribe": nil}}
	b.threads[thread] = append(b.threads[thread], id)
}

func (b *fakeBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	path := r.URL.EscapedPath()
	jsonOut := func(v any) { w.Header().Set("Content-Type", "application/json"); _ = json.NewEncoder(w).Encode(v) }
	switch {
	case path == "/api/config":
		accounts := []map[string]any{{"name": "gmail", "tag": "gmail", "kind": "lieer", "address": "alice@gmail.com"}}
		if !b.noMigadu {
			accounts = append(accounts, map[string]any{"name": "migadu", "tag": "migadu", "kind": "mbsync", "address": "alice@example.net"})
		}
		jsonOut(map[string]any{"instance": "alice", "accounts": accounts})
	case path == "/api/queries":
		jsonOut(map[string]map[string]string{
			"unified": {"inbox": "tag:inbox", "all": "*", "sent": "tag:sent"},
			"migadu":  {"inbox": "tag:migadu and tag:inbox", "drafts": "tag:migadu and folder:account.migadu/Drafts", "sent": "tag:migadu and folder:account.migadu/Sent", "all": "tag:migadu"},
			"gmail":   {"inbox": "tag:gmail and tag:inbox", "all": "tag:gmail"},
		})
	case path == "/api/search":
		q := r.URL.Query().Get("q")
		b.queries = append(b.queries, q)
		rows := []map[string]any{}
		if strings.Contains(q, "Drafts") {
			rows = append(rows, map[string]any{"thread": "00000000000000a1", "timestamp": 1761400000, "subject": "Hello", "authors": "Ann", "matched": 1, "total": 2, "tags": []string{"draft"}, "in_inbox": true})
		} else {
			for i := 0; i < 3; i++ {
				rows = append(rows, map[string]any{"thread": "00000000000000a1", "timestamp": 1761400000, "date_relative": "today", "subject": "Hello", "authors": "Ann", "matched": 1, "total": 2, "tags": []string{"inbox"}, "in_inbox": true})
			}
		}
		jsonOut(rows)
	case strings.HasPrefix(path, "/api/thread/"):
		ids := b.threads[strings.TrimPrefix(path, "/api/thread/")]
		if len(ids) == 0 {
			w.WriteHeader(404)
			jsonOut(map[string]any{"detail": "thread not found"})
			return
		}
		msgs := []map[string]any{}
		for _, id := range ids {
			msgs = append(msgs, b.msgs[id].json)
		}
		jsonOut(map[string]any{"thread_id": strings.TrimPrefix(path, "/api/thread/"), "messages": msgs, "in_inbox": true})
	case strings.HasPrefix(path, "/api/message/"):
		rest, _ := url.PathUnescape(strings.TrimPrefix(path, "/api/message/"))
		id, part, hasPart := strings.Cut(rest, "/part/")
		m, ok := b.msgs[id]
		if !ok {
			w.WriteHeader(404)
			jsonOut(map[string]any{"detail": "message not found"})
			return
		}
		if !hasPart {
			jsonOut(m.json)
			return
		}
		switch part {
		case "0":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, m.raw)
		case "2":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "notes")
		case "3":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, "%PDF")
		}
	case path == "/api/draft" && r.Method == "POST":
		var d map[string]any
		_ = json.NewDecoder(r.Body).Decode(&d)
		b.drafts = append(b.drafts, d)
		b.newDraftN++
		jsonOut(map[string]any{"id": "new" + string(rune('0'+b.newDraftN)) + "@example.net", "thread": "00000000000000a1"})
	case strings.HasPrefix(path, "/api/draft/") && r.Method == "DELETE":
		id, _ := url.PathUnescape(strings.TrimPrefix(path, "/api/draft/"))
		b.deleted = append(b.deleted, id)
		jsonOut(map[string]any{"ok": true})
	case path == "/api/send" && r.Method == "POST":
		_ = r.ParseForm()
		b.sends = append(b.sends, r.PostForm)
		switch b.sendMode {
		case "502":
			w.WriteHeader(502)
			jsonOut(map[string]any{"detail": "send failed: smtp timeout"})
		case "hangup":
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		default:
			jsonOut(map[string]any{"ok": true, "message_id": "<sent1@example.net>"})
		}
	default:
		w.WriteHeader(404)
	}
}

// connect starts the real HTTP handler (dev mode) and an MCP client over
// Streamable HTTP.
func connect(t *testing.T, b *fakeBackend) *mcp.ClientSession {
	t.Helper()
	backend := httptest.NewServer(b)
	t.Cleanup(backend.Close)
	h := NewHandler(HTTPConfig{Upstream: mustUpstream(t, backend.URL), Logger: discardLogger(), Version: "test"})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, map[string]any, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error %v", name, err)
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	var out map[string]any
	if res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(raw, &out)
	}
	return res, out, text
}

func TestToolList(t *testing.T) {
	cs := connect(t, newFakeBackend())
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"search_threads": "ro", "list_inbox": "ro", "read_thread": "ro", "read_message": "ro", "get_attachment": "ro", "list_drafts": "ro",
		"save_draft": "write", "delete_draft": "destructive", "send_message": "send", "send_draft": "send"}
	if len(res.Tools) != len(want) {
		t.Fatalf("got %d tools", len(res.Tools))
	}
	for _, tool := range res.Tools {
		a := tool.Annotations
		switch want[tool.Name] {
		case "ro":
			if !a.ReadOnlyHint {
				t.Errorf("%s not read-only", tool.Name)
			}
		case "destructive":
			if a.ReadOnlyHint || !*a.DestructiveHint || *a.OpenWorldHint {
				t.Errorf("%s annotations %+v", tool.Name, a)
			}
		case "send":
			if a.ReadOnlyHint || !*a.DestructiveHint || !*a.OpenWorldHint {
				t.Errorf("%s annotations %+v", tool.Name, a)
			}
		case "write":
			if a.ReadOnlyHint || *a.DestructiveHint {
				t.Errorf("%s annotations %+v", tool.Name, a)
			}
		default:
			t.Errorf("unexpected tool %s", tool.Name)
		}
	}
}

func TestReadTools(t *testing.T) {
	b := newFakeBackend()
	cs := connect(t, b)
	res, out, _ := call(t, cs, "search_threads", map[string]any{"query": "from:ann", "folder": "inbox", "limit": 3})
	if res.IsError || len(out["threads"].([]any)) != 3 || out["has_more"] != true {
		t.Fatalf("search: %v %v", res.IsError, out)
	}
	if got := b.queries[len(b.queries)-1]; got != "(tag:inbox) and (from:ann)" {
		t.Fatalf("query = %q", got)
	}
	call(t, cs, "search_threads", map[string]any{"query": "x", "account": "migadu"})
	if got := b.queries[len(b.queries)-1]; got != "(tag:migadu) and (x)" {
		t.Fatalf("account-scoped query = %q", got)
	}
	if res, _, text := call(t, cs, "search_threads", map[string]any{"folder": "bogus"}); !res.IsError || !strings.Contains(text, "unknown folder") {
		t.Fatalf("bogus folder: %s", text)
	}
	if res, _, _ := call(t, cs, "search_threads", map[string]any{"query": "x", "limit": 1000}); !res.IsError {
		t.Fatal("limit 1000 accepted")
	}
	if res, _, _ := call(t, cs, "list_inbox", map[string]any{"account": "gmail"}); res.IsError || b.queries[len(b.queries)-1] != "tag:gmail and tag:inbox" {
		t.Fatalf("list_inbox: %v", b.queries)
	}
	_, out, _ = call(t, cs, "read_thread", map[string]any{"thread_id": "00000000000000a1"})
	msgs := out["messages"].([]any)
	m0 := msgs[0].(map[string]any)
	if len(msgs) != 2 || m0["message_id"] != "orig@example.com" || m0["body"] != "body of orig@example.com" || len(m0["attachments"].([]any)) != 2 {
		t.Fatalf("read_thread: %v", out)
	}
	_, out, _ = call(t, cs, "read_message", map[string]any{"message_id": "<orig@example.com>"})
	if out["references"] != "<root@example.com>" || out["subject"] != "Hello" {
		t.Fatalf("read_message: %v", out)
	}
	res, _, _ = call(t, cs, "get_attachment", map[string]any{"message_id": "orig@example.com", "part": 2})
	if res.IsError || len(res.Content) != 2 || res.Content[1].(*mcp.TextContent).Text != "notes" {
		t.Fatalf("text attachment: %+v", res.Content)
	}
	res, _, _ = call(t, cs, "get_attachment", map[string]any{"message_id": "orig@example.com", "part": 3})
	er, ok := res.Content[1].(*mcp.EmbeddedResource)
	if res.IsError || !ok || string(er.Resource.Blob) != "%PDF" || er.Resource.MIMEType != "application/pdf" {
		t.Fatalf("binary attachment: %+v", res.Content)
	}
	if res, _, text := call(t, cs, "get_attachment", map[string]any{"message_id": "orig@example.com", "part": 9}); !res.IsError || !strings.Contains(text, "no attachment") {
		t.Fatalf("missing part: %s", text)
	}
	res, out, text := call(t, cs, "list_drafts", nil)
	if res.IsError {
		t.Fatalf("list_drafts: %s", text)
	}
	drafts := out["drafts"].([]any)
	d0 := drafts[0].(map[string]any)
	if len(drafts) != 1 || d0["draft_id"] != "d1@example.net" || d0["bcc"].([]any)[0] != "hidden@example.net" || d0["in_reply_to"] != "orig@example.com" {
		t.Fatalf("list_drafts: %v", out)
	}
	if len(b.sends)+len(b.drafts)+len(b.deleted) != 0 {
		t.Fatal("read tools mutated")
	}
}

func TestSaveDraftReferencesAndPinning(t *testing.T) {
	b := newFakeBackend()
	cs := connect(t, b)
	res, out, text := call(t, cs, "save_draft", map[string]any{"to": []string{"alice@example.net"}, "subject": "Re: Hello", "body": "x", "in_reply_to": "orig@example.com"})
	if res.IsError {
		t.Fatal(text)
	}
	d := b.drafts[0]
	if d["account"] != "migadu" || d["in_reply_to"] != "orig@example.com" || d["references"] != "<root@example.com> <orig@example.com>" || d["to"] != "alice@example.net" {
		t.Fatalf("draft request = %v", d)
	}
	if out["draft_id"] != "new1@example.net" || out["thread_id"] != "00000000000000a1" || out["account"] != "migadu" {
		t.Fatalf("result = %v", out)
	}
	// replaces must name a draft of the pinned account.
	call(t, cs, "save_draft", map[string]any{"subject": "s", "body": "b", "replaces": "d1@example.net"})
	if b.drafts[1]["replaces"] != "d1@example.net" {
		t.Fatalf("replaces not forwarded: %v", b.drafts[1])
	}
	for _, bad := range []string{"gd@gmail.com", "orig@example.com"} {
		if res, _, _ := call(t, cs, "save_draft", map[string]any{"subject": "s", "body": "b", "replaces": bad}); !res.IsError {
			t.Errorf("replaces %s accepted", bad)
		}
	}
	if res, _, text := call(t, cs, "save_draft", map[string]any{"subject": "s", "body": "b", "in_reply_to": "missing@x"}); !res.IsError || !strings.Contains(text, "not found") {
		t.Fatalf("missing original: %s", text)
	}
	if len(b.drafts) != 2 {
		t.Fatalf("unexpected draft writes: %d", len(b.drafts))
	}
	// Deleting: only migadu drafts.
	if res, _, _ := call(t, cs, "delete_draft", map[string]any{"draft_id": "gd@gmail.com"}); !res.IsError {
		t.Fatal("deleted a gmail draft")
	}
	if res, _, _ := call(t, cs, "delete_draft", map[string]any{"draft_id": "orig@example.com"}); !res.IsError {
		t.Fatal("deleted a non-draft")
	}
	if res, _, _ := call(t, cs, "delete_draft", map[string]any{"draft_id": "d1@example.net"}); res.IsError || len(b.deleted) != 1 {
		t.Fatal("delete_draft failed")
	}
}

func TestPinnedAccountMissing(t *testing.T) {
	b := newFakeBackend()
	b.noMigadu = true
	cs := connect(t, b)
	for _, tool := range []string{"save_draft", "send_message"} {
		res, _, text := call(t, cs, tool, map[string]any{"to": []string{"a@example.com"}, "subject": "s", "body": "b"})
		if !res.IsError || !strings.Contains(text, `"migadu" is not configured`) {
			t.Errorf("%s: %s", tool, text)
		}
	}
	if len(b.sends)+len(b.drafts) != 0 {
		t.Fatal("wrote without the pinned account")
	}
}

func TestUpstreamRefusesOtherAccounts(t *testing.T) {
	u := mustUpstream(t, "http://127.0.0.1:1")
	if _, _, err := u.send(context.Background(), sendForm{Account: "gmail", To: "a@b.c"}); err == nil || !strings.Contains(err.Error(), "refusing account") {
		t.Fatalf("send: %v", err)
	}
	if _, _, err := u.saveDraft(context.Background(), draftBody{Account: "gmail"}); err == nil || !strings.Contains(err.Error(), "refusing account") {
		t.Fatalf("draft: %v", err)
	}
}

func TestSendMessage(t *testing.T) {
	b := newFakeBackend()
	cs := connect(t, b)
	for name, args := range map[string]map[string]any{
		"no to":         {"to": []string{}, "cc": []string{"a@example.com"}, "subject": "s", "body": "b"},
		"bad address":   {"to": []string{"nope"}, "subject": "s", "body": "b"},
		"two per entry": {"to": []string{"a@example.com, b@example.com"}, "subject": "s", "body": "b"},
		"too many":      {"to": make21(), "subject": "s", "body": "b"},
		"subject crlf":  {"to": []string{"a@example.com"}, "subject": "s\r\nBcc: x@y.z", "body": "b"},
	} {
		if res, _, _ := call(t, cs, "send_message", args); !res.IsError {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(b.sends) != 0 {
		t.Fatal("invalid sends reached the backend")
	}
	res, out, text := call(t, cs, "send_message", map[string]any{"to": []string{"Alice <alice@example.net>"}, "bcc": []string{"b@example.com"}, "subject": "Hi", "body": "Body", "in_reply_to": "orig@example.com"})
	if res.IsError {
		t.Fatal(text)
	}
	f := b.sends[0]
	if f.Get("account") != "migadu" || f.Get("to") != `"Alice" <alice@example.net>` || f.Get("bcc") != "b@example.com" || f.Get("cc") != "" || f.Get("in_reply_to") != "orig@example.com" || f.Get("body") != "Body" {
		t.Fatalf("send form = %v", f)
	}
	if out["message_id"] != "sent1@example.net" || out["from"] != "alice@example.net" || out["sent"] != true {
		t.Fatalf("result = %v", out)
	}
}

func TestSendFailuresAreNotRetried(t *testing.T) {
	for mode, want := range map[string]string{"502": "DELIVERY STATE UNKNOWN", "hangup": "DELIVERY STATE UNKNOWN"} {
		b := newFakeBackend()
		b.sendMode = mode
		cs := connect(t, b)
		res, _, text := call(t, cs, "send_message", map[string]any{"to": []string{"alice@example.net"}, "subject": "s", "body": "b"})
		if !res.IsError || !strings.Contains(text, want) {
			t.Errorf("%s: %s", mode, text)
		}
		b.mu.Lock()
		if len(b.sends) != 1 {
			t.Errorf("%s: %d send attempts", mode, len(b.sends))
		}
		b.mu.Unlock()
	}
}

func TestSendDraft(t *testing.T) {
	b := newFakeBackend()
	cs := connect(t, b)
	res, out, text := call(t, cs, "send_draft", map[string]any{"draft_id": "d1@example.net"})
	if res.IsError {
		t.Fatal(text)
	}
	f := b.sends[0]
	if f.Get("account") != "migadu" || f.Get("to") != `"Alice" <alice@example.net>` || f.Get("bcc") != "hidden@example.net" || f.Get("subject") != "Re: Hello" || f.Get("body") != "Draft body\n" || f.Get("in_reply_to") != "orig@example.com" {
		t.Fatalf("send form = %v", f)
	}
	if len(b.deleted) != 1 || b.deleted[0] != "d1@example.net" || out["draft_deleted"] != true || out["message_id"] != "sent1@example.net" {
		t.Fatalf("after send: deleted=%v out=%v", b.deleted, out)
	}
	// Another account's draft, and a non-draft, are refused before sending.
	for _, id := range []string{"gd@gmail.com", "orig@example.com", "missing@x"} {
		if res, _, _ := call(t, cs, "send_draft", map[string]any{"draft_id": id}); !res.IsError {
			t.Errorf("send_draft %s accepted", id)
		}
	}
	if len(b.sends) != 1 {
		t.Fatalf("%d sends", len(b.sends))
	}
	// A failed send keeps the draft.
	b2 := newFakeBackend()
	b2.sendMode = "502"
	cs2 := connect(t, b2)
	if res, _, _ := call(t, cs2, "send_draft", map[string]any{"draft_id": "d1@example.net"}); !res.IsError || len(b2.deleted) != 0 {
		t.Fatalf("draft deleted after failed send: %v", b2.deleted)
	}
}

func TestAuditOutcomes(t *testing.T) {
	var buf strings.Builder
	tl := &Tools{log: slog.New(slog.NewJSONHandler(&buf, nil))}
	cases := []struct {
		err  error
		want string
	}{
		{nil, `"outcome":"ok"`},
		{badArgs("x"), `"outcome":"invalid_arguments"`},
		{sendErr(&mailcli.Failure{Kind: "api", Message: "send failed: x", Status: 502, Ambiguous: true}), `"outcome":"delivery_unknown"`},
		{sendErr(&mailcli.Failure{Kind: "transport", Message: "request failed", Ambiguous: true}), `"outcome":"delivery_unknown"`},
		{readErr(&mailcli.Failure{Kind: "api", Message: "thread not found", Status: 404}), `"outcome":"upstream_api"`},
	}
	for _, c := range cases {
		buf.Reset()
		tl.finish("x", &audit{ids: []string{"id@x"}, recipients: 2}, time.Now(), c.err)
		if !strings.Contains(buf.String(), c.want) || strings.Contains(buf.String(), "send failed") {
			t.Errorf("err %v: log %s", c.err, buf.String())
		}
	}
}
