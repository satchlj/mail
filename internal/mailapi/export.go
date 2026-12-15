package mailapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Export downloads: GET /api/thread/{id}/export and /api/message/{id}/export.
// Every rendered format (html, md, pdf) is self-contained: nothing in it
// points back at this server or at the sender's hosts.

var exportContentTypes = map[string]string{
	"pdf":  "application/pdf",
	"html": "text/html; charset=utf-8",
	"md":   "text/markdown; charset=utf-8",
	"mbox": "application/mbox",
	"eml":  "message/rfc822",
}

var (
	threadExportFormats  = []string{"pdf", "html", "md", "mbox"}
	messageExportFormats = []string{"pdf", "html", "md", "eml"}
)

func exportFormatParam(w http.ResponseWriter, r *http.Request, allowed []string, kind string) (string, bool) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	want := strings.Join(allowed, ", ")
	if format == "" {
		jsonError(w, 400, "format is required (one of "+want+")")
		return "", false
	}
	for _, f := range allowed {
		if f == format {
			return format, true
		}
	}
	jsonError(w, 400, fmt.Sprintf("unsupported %s export format %q (want one of %s)", kind, format, want))
	return "", false
}

func (s *Server) exportThread(w http.ResponseWriter, r *http.Request) {
	format, ok := exportFormatParam(w, r, threadExportFormats, "thread")
	if !ok {
		return
	}
	id := pathParam(r, "threadID")
	raw, err := reindexOnMissing(r.Context(), s, func() (json.RawMessage, error) { return s.Notmuch.ShowThread(r.Context(), id) })
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	forest, err := parseForest(raw)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	msgs := allMessages(forest)
	if len(msgs) == 0 {
		jsonError(w, 404, "thread not found")
		return
	}
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].Timestamp < msgs[j].Timestamp })
	s.serveExport(w, r, msgs, format, true)
}

func (s *Server) exportMessage(w http.ResponseWriter, r *http.Request) {
	format, ok := exportFormatParam(w, r, messageExportFormats, "message")
	if !ok {
		return
	}
	id := pathParam(r, "messageID")
	raw, err := reindexOnMissing(r.Context(), s, func() (json.RawMessage, error) { return s.Notmuch.ShowMessage(r.Context(), id, format != "eml") })
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	forest, err := parseForest(raw)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	msgs := allMessages(forest)
	if len(msgs) == 0 {
		jsonError(w, 404, "message not found")
		return
	}
	s.serveExport(w, r, msgs[:1], format, false)
}

func (s *Server) serveExport(w http.ResponseWriter, r *http.Request, msgs []*NMMessage, format string, thread bool) {
	ctx := r.Context()
	var body []byte
	switch format {
	case "eml":
		data, err := s.exportRawMessage(ctx, msgs[0])
		if err != nil {
			jsonError(w, 500, "read message: "+err.Error())
			return
		}
		body = data
	case "mbox":
		var buf bytes.Buffer
		for _, msg := range msgs {
			data, err := s.exportRawMessage(ctx, msg)
			if err != nil {
				jsonError(w, 500, "read message: "+err.Error())
				return
			}
			writeMboxrd(&buf, msg, data)
		}
		body = buf.Bytes()
	case "md":
		body = []byte(buildMarkdownExport(msgs, thread))
	case "html":
		body = []byte(s.buildHTMLExport(ctx, msgs, thread))
	case "pdf":
		browser, err := findPDFBrowser(s.PDFBrowser)
		if err != nil {
			jsonError(w, 503, err.Error())
			return
		}
		doc := s.buildHTMLExport(ctx, msgs, thread)
		started := time.Now()
		data, err := renderPDF(ctx, browser, []byte(doc))
		switch {
		case err == nil:
			body = data
		case ctx.Err() != nil:
			return // the client went away; there is nobody to answer
		case errors.Is(err, errPDFTimeout):
			jsonError(w, 504, err.Error())
			return
		default:
			log.Printf("pdf_export_failed browser=%q after=%s: %v", browser, time.Since(started).Round(time.Millisecond), err)
			jsonError(w, 500, "PDF rendering failed: "+err.Error())
			return
		}
	}
	w.Header().Set("Content-Type", exportContentTypes[format])
	w.Header().Set("Content-Disposition", exportDisposition(exportFilename(msgs, format)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(200)
	_, _ = w.Write(body)
}

// exportRawMessage returns the message file's bytes exactly as stored: the
// first of the message's files that still exists, else whatever notmuch now
// says the file is (reindexing once if the index has gone stale).
func (s *Server) exportRawMessage(ctx context.Context, msg *NMMessage) ([]byte, error) {
	for _, path := range msg.Filenames {
		data, err := os.ReadFile(path)
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return reindexOnMissing(ctx, s, func() ([]byte, error) { return s.Notmuch.RawMessage(ctx, msg.ID) })
}

// ---- filenames ----

var replyPrefix = regexp.MustCompile(`(?i)^\s*(?:re|fwd?)\s*(?:\[\d+\])?\s*:\s*`)

func stripReplyPrefixes(subject string) string {
	for {
		next := replyPrefix.ReplaceAllString(subject, "")
		if next == subject {
			return strings.TrimSpace(subject)
		}
		subject = next
	}
}

// exportSlug keeps letters, digits and combining marks of the subject (minus
// reply/forward prefixes), lowercased, with every other run collapsed to "-".
func exportSlug(subject string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(stripReplyPrefixes(subject)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if runes := []rune(slug); len(runes) > 60 {
		slug = strings.TrimRight(string(runes[:60]), "-")
	}
	if slug == "" {
		return "email"
	}
	return slug
}

func exportFilename(msgs []*NMMessage, format string) string {
	newest := msgs[0].Timestamp
	for _, m := range msgs {
		if m.Timestamp > newest {
			newest = m.Timestamp
		}
	}
	date := time.Unix(newest, 0).In(time.Local).Format("2006-01-02")
	return exportSlug(msgs[0].Headers["Subject"]) + "-" + date + "." + format
}

// exportDisposition is RFC 6266: a plain-ASCII filename for old clients and
// the exact UTF-8 name in filename*.
func exportDisposition(name string) string {
	stem, ext := name, ""
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		stem, ext = name[:i], name[i:]
	}
	var ascii strings.Builder
	dash, letter := false, false
	for _, r := range stem {
		switch {
		case r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			ascii.WriteRune(r)
			dash = false
			letter = letter || unicode.IsLetter(r)
		case !dash && ascii.Len() > 0:
			ascii.WriteByte('-')
			dash = true
		}
	}
	fallback := strings.Trim(ascii.String(), "-")
	if !letter {
		// A wholly non-Latin subject leaves only the date: say what it is.
		fallback = strings.TrimSuffix("email-"+fallback, "-")
	}
	return `attachment; filename="` + fallback + ext + `"; filename*=UTF-8''` + rfc5987Escape(name)
}

func rfc5987Escape(s string) string {
	const attrChars = "!#$&+-.^_`|~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < utf8.RuneSelf && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(attrChars, c) >= 0) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

var angleAddress = regexp.MustCompile(`<([^<>\s]+@[^<>\s]+)>`)

func senderAddress(from string) string {
	if a, err := mail.ParseAddress(from); err == nil {
		return a.Address
	}
	if m := angleAddress.FindStringSubmatch(from); m != nil {
		return m[1]
	}
	for _, field := range strings.Fields(from) {
		if strings.Contains(field, "@") {
			return strings.Trim(field, `<>"',;`)
		}
	}
	return ""
}

// senderParts splits a From header into display name and address for headings.
func senderParts(from string) (name, address string) {
	if a, err := mail.ParseAddress(from); err == nil {
		return strings.TrimSpace(a.Name), a.Address
	}
	address = senderAddress(from)
	name = strings.TrimSpace(strings.Trim(strings.Replace(from, "<"+address+">", "", 1), ` "`))
	if name == address {
		name = ""
	}
	return name, address
}

func senderLabel(from string) string {
	name, address := senderParts(from)
	switch {
	case name != "":
		return name
	case address != "":
		return address
	case strings.TrimSpace(from) != "":
		return strings.TrimSpace(from)
	}
	return "Unknown sender"
}

func exportDate(ts int64) string {
	return time.Unix(ts, 0).In(time.Local).Format("Mon, Jan 2, 2006, 3:04 PM MST")
}

func humanSize(n int64) string {
	const unit = 1024
	switch {
	case n < unit:
		return fmt.Sprintf("%d B", n)
	case n < unit*unit:
		v := float64(n) / unit
		if v < 10 {
			return fmt.Sprintf("%.1f KB", v)
		}
		return fmt.Sprintf("%.0f KB", v)
	case n < unit*unit*unit:
		return fmt.Sprintf("%.1f MB", float64(n)/(unit*unit))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(unit*unit*unit))
}

func exportSubject(msgs []*NMMessage) string {
	if s := strings.TrimSpace(msgs[0].Headers["Subject"]); s != "" {
		return s
	}
	return "(no subject)"
}

// exportSources mirrors simplifyMessage's choice of bodies: an HTML document
// sent as text/plain counts as HTML.
func exportSources(msg *NMMessage) (text, src string, col collected) {
	col = collectMessage(msg)
	text, src = col.Text, col.HTML
	if htmlish.MatchString(text) {
		if src == "" {
			src = text
		}
		text = ""
	}
	return text, src, col
}

func visibleAttachments(col collected) []attachment {
	out := []attachment{}
	for _, a := range col.Attachments {
		if !col.InlineCIDParts[a.Part] {
			out = append(out, a)
		}
	}
	return out
}

// parseBodyFragment parses sanitizeHTML output under a synthetic root.
func parseBodyFragment(sanitized string) *html.Node {
	root := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(strings.NewReader(sanitized), &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body})
	if err != nil {
		root.AppendChild(&html.Node{Type: html.TextNode, Data: htmlToText(sanitized)})
		return root
	}
	for _, n := range nodes {
		root.AppendChild(n)
	}
	return root
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func setAttr(n *html.Node, key, val string) {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: val})
}

func removeAttrs(n *html.Node, keys ...string) {
	kept := n.Attr[:0]
outer:
	for _, a := range n.Attr {
		for _, k := range keys {
			if a.Key == k {
				continue outer
			}
		}
		kept = append(kept, a)
	}
	n.Attr = kept
}

func hasClass(n *html.Node, class string) bool {
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}
