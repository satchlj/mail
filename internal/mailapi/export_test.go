package mailapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/html"
)

// A 1x1 PNG.
var testPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")

type exportFixture struct {
	s          *Server
	h          http.Handler
	raw        map[string][]byte
	imageHits  *atomic.Int32
	imageBase  string
	imageClose func()
}

// exportServer fakes a three-message thread "abc": m1 plain text, m2 HTML with
// a cid image, two remote images and a Gmail quote, m3 a top-posted plain-text
// reply quoting m2. Message files exist on disk so raw formats read them.
func exportServer(t *testing.T) *exportFixture {
	t.Helper()
	s, _ := testServer(t, ModeNormal)
	dir := t.TempDir()
	hits := &atomic.Int32{}
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/pic.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPNG)
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>not an image</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(images.Close)

	raw := map[string][]byte{
		"m1": []byte("From: Alice Example <alice@example.com>\r\nTo: Bob <bob@example.com>\r\nSubject: Re: Fwd: Café plans / Q3!\r\n\r\nHello Bob,\r\nFrom here on we plan.\r\n>From the archive\r\n>>From deeper\r\nNot From at start"),
		"m2": []byte("From: Bob <bob@example.com>\nSubject: Re: Café plans / Q3!\n\nhtml body\n"),
		"m3": []byte("From: alice@example.com\nSubject: Re: Café plans / Q3!\n\nThanks!\n"),
	}
	files := map[string]string{}
	for id, data := range raw {
		path := filepath.Join(dir, id+".eml")
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		files[id] = path
	}
	part := func(id int, ctype string, extra map[string]any) map[string]any {
		p := map[string]any{"id": id, "content-type": ctype}
		for k, v := range extra {
			p[k] = v
		}
		return p
	}
	htmlBody := `<div dir="ltr"><p>Sounds <b>good</b>, see <a href="https://example.org/plan">the plan</a> and <a href="https://example.org/raw">https://example.org/raw</a>.</p>` +
		`<ul><li>first</li><li>second<ul><li>nested</li></ul></li></ul>` +
		`<blockquote>inline quote</blockquote>` +
		`<img src="cid:logo" alt="Logo">` +
		`<img src="` + images.URL + `/pic.png" alt="Remote pic">` +
		`<img src="` + images.URL + `/page" alt="Not an image">` +
		`<img src="cid:nope" alt="Missing cid">` +
		`<script>alert(1)</script><a href="/api/thread/x">in-app</a></div>` +
		`<div class="gmail_quote gmail_quote_container"><div class="gmail_attr">On Mon, Alice wrote:</div><blockquote class="gmail_quote">Hello Bob, OLDQUOTE-HTML</blockquote></div>`
	msgs := map[string]map[string]any{
		"m1": {"id": "m1", "timestamp": 1000, "tags": []string{"inbox"}, "filename": []string{files["m1"]},
			"headers": map[string]string{"From": "Alice Example <alice@example.com>", "To": "Bob <bob@example.com>", "Subject": "Re: Fwd: Café plans / Q3!", "Date": "x"},
			"body":    []any{part(1, "text/plain", map[string]any{"content": "Hello Bob,\nFrom here on we plan.\n---\n# not a heading"})}},
		"m2": {"id": "m2", "timestamp": 2000, "tags": []string{"inbox"}, "filename": []string{files["m2"]},
			"headers": map[string]string{"From": "Bob <bob@example.com>", "To": "Alice Example <alice@example.com>", "Cc": "Carol <carol@example.com>", "Subject": "Re: Café plans / Q3!", "Date": "x"},
			"body": []any{part(1, "multipart/related", map[string]any{"content": []any{
				part(2, "text/html", map[string]any{"content": htmlBody}),
				part(3, "image/png", map[string]any{"content-id": "<logo>", "content": nil, "content-length": len(testPNG)}),
				part(4, "application/pdf", map[string]any{"filename": "doc.pdf", "content": nil, "content-length": 2048}),
			}})}},
		"m3": {"id": "m3", "timestamp": 1700000000, "tags": []string{"inbox"}, "filename": []string{files["m3"]},
			"headers": map[string]string{"From": "alice@example.com", "To": "Bob <bob@example.com>", "Subject": "Re: Café plans / Q3!", "Date": "x"},
			"body":    []any{part(1, "text/plain", map[string]any{"content": "Thanks!\n\nOn Tue, Bob wrote:\n> Sounds good\n> OLDQUOTE-TEXT\n"})}},
	}
	write := func(name string, v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// Thread order in notmuch's forest is not chronological here on purpose.
	thread := write("thread.json", []any{[]any{[]any{msgs["m1"], []any{[]any{msgs["m3"], []any{}}, []any{msgs["m2"], []any{}}}}}})
	single := map[string]string{}
	for id, m := range msgs {
		single[id] = write(id+".json", []any{[]any{[]any{m, []any{}}}})
	}
	_ = os.WriteFile(filepath.Join(dir, "logo.png"), testPNG, 0o644)
	installNotmuchScript(t, s, `
case "$*" in
  *--part=3*) cat '`+filepath.Join(dir, "logo.png")+`'; exit 0 ;;
  *'thread:"abc"'*) cat '`+thread+`'; exit 0 ;;
  *'thread:'*) printf '[]'; exit 0 ;;
  *'id:"m1"'*) cat '`+single["m1"]+`'; exit 0 ;;
  *'id:"m2"'*) cat '`+single["m2"]+`'; exit 0 ;;
  *'id:"m3"'*) cat '`+single["m3"]+`'; exit 0 ;;
  *'id:'*) printf '[]'; exit 0 ;;
esac
echo "unexpected $*" >&2; exit 9
`)
	// The production guard refuses loopback; let the test reach its own server
	// through an otherwise production client.
	s.exportDialControl = func(string, string, syscall.RawConn) error { return nil }
	return &exportFixture{s: s, h: s.Handler(), raw: raw, imageHits: hits, imageBase: images.URL}
}

func (f *exportFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, f.h, "GET", path, nil, nil)
}

func (f *exportFixture) ok(t *testing.T, path string) string {
	t.Helper()
	w := f.get(t, path)
	if w.Code != 200 {
		t.Fatalf("%s = %d %s", path, w.Code, w.Body.String())
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("%s: missing nosniff", path)
	}
	return w.Body.String()
}

func TestExportValidatesFormatAndExistence(t *testing.T) {
	f := exportServer(t)
	for path, want := range map[string]int{
		"/api/thread/abc/export":               400,
		"/api/thread/abc/export?format=":       400,
		"/api/thread/abc/export?format=docx":   400,
		"/api/thread/abc/export?format=eml":    400,
		"/api/message/m1/export?format=mbox":   400,
		"/api/message/m1/export":               400,
		"/api/thread/missing/export?format=md": 404,
		"/api/message/nope/export?format=eml":  404,
		"/api/message/nope/export?format=html": 404,
	} {
		w := f.get(t, path)
		if w.Code != want {
			t.Errorf("%s = %d %s, want %d", path, w.Code, w.Body.String(), want)
			continue
		}
		if _, ok := decodeMap(t, w)["detail"].(string); !ok {
			t.Errorf("%s: error body %s", path, w.Body.String())
		}
	}
	// Formats are case-insensitive and every allowed one answers with its type.
	for path, ctype := range map[string]string{
		"/api/thread/abc/export?format=MD":   "text/markdown; charset=utf-8",
		"/api/thread/abc/export?format=html": "text/html; charset=utf-8",
		"/api/thread/abc/export?format=mbox": "application/mbox",
		"/api/message/m2/export?format=eml":  "message/rfc822",
		"/api/message/m2/export?format=md":   "text/markdown; charset=utf-8",
		"/api/message/m2/export?format=html": "text/html; charset=utf-8",
	} {
		w := f.get(t, path)
		if w.Code != 200 || w.Header().Get("Content-Type") != ctype {
			t.Errorf("%s = %d %q", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestExportFilenameAndDisposition(t *testing.T) {
	for subject, want := range map[string]string{
		"Re: Fwd: RE: fw: Café plans / Q3!": "café-plans-q3",
		"FWD:Re:  hello   world":            "hello-world",
		"Re[2]: Status":                     "status",
		"":                                  "email",
		"Re: !!! ???":                       "email",
		"日本語の件名":                            "日本語の件名",
		"Not a Re: prefix":                  "not-a-re-prefix",
	} {
		if got := exportSlug(subject); got != want {
			t.Errorf("exportSlug(%q) = %q, want %q", subject, got, want)
		}
	}
	long := exportSlug(strings.Repeat("word ", 40))
	if n := len([]rune(long)); n > 60 || strings.HasSuffix(long, "-") {
		t.Errorf("long slug %q (%d runes)", long, n)
	}

	f := exportServer(t)
	date := time.Unix(1700000000, 0).In(time.Local).Format("2006-01-02")
	w := f.get(t, "/api/thread/abc/export?format=md")
	want := `attachment; filename="caf-plans-q3-` + date + `.md"; filename*=UTF-8''caf%C3%A9-plans-q3-` + date + `.md`
	if got := w.Header().Get("Content-Disposition"); got != want {
		t.Fatalf("thread disposition = %q, want %q", got, want)
	}
	m1date := time.Unix(1000, 0).In(time.Local).Format("2006-01-02")
	w = f.get(t, "/api/message/m1/export?format=eml")
	if got := w.Header().Get("Content-Disposition"); !strings.Contains(got, `filename*=UTF-8''caf%C3%A9-plans-q3-`+m1date+`.eml`) {
		t.Fatalf("message disposition = %q", got)
	}
	if got := exportDisposition("日本語-2026-01-02.pdf"); !strings.HasPrefix(got, `attachment; filename="email-2026-01-02.pdf"; filename*=UTF-8''%E6%97%A5`) {
		t.Fatalf("non-latin disposition = %q", got)
	}
}

func TestExportEMLIsByteExact(t *testing.T) {
	f := exportServer(t)
	for _, id := range []string{"m1", "m2"} {
		if got := f.ok(t, "/api/message/"+id+"/export?format=eml"); got != string(f.raw[id]) {
			t.Fatalf("%s eml = %q", id, got)
		}
	}
}

func TestExportMboxrdOrdersAndEscapes(t *testing.T) {
	f := exportServer(t)
	got := f.ok(t, "/api/thread/abc/export?format=mbox")
	want := "From alice@example.com " + time.Unix(1000, 0).UTC().Format(time.ANSIC) + "\n" +
		"From: Alice Example <alice@example.com>\r\nTo: Bob <bob@example.com>\r\nSubject: Re: Fwd: Café plans / Q3!\r\n\r\nHello Bob,\r\n>From here on we plan.\r\n>>From the archive\r\n>>>From deeper\r\nNot From at start\n\n" +
		"From bob@example.com " + time.Unix(2000, 0).UTC().Format(time.ANSIC) + "\n" + string(f.raw["m2"]) + "\n" +
		"From alice@example.com " + time.Unix(1700000000, 0).UTC().Format(time.ANSIC) + "\n" + string(f.raw["m3"]) + "\n"
	if got != want {
		t.Fatalf("mbox =\n%q\nwant\n%q", got, want)
	}
	var buf bytes.Buffer
	writeMboxrd(&buf, &NMMessage{Timestamp: 0, Headers: map[string]string{"From": "Nobody"}}, []byte("x"))
	if buf.String() != "From MAILER-DAEMON Thu Jan  1 00:00:00 1970\nx\n\n" {
		t.Fatalf("daemon mbox = %q", buf.String())
	}
}

func TestExportMarkdownThreadAndMessage(t *testing.T) {
	f := exportServer(t)
	md := f.ok(t, "/api/thread/abc/export?format=md")
	for _, want := range []string{
		"# Re: Fwd: Café plans / Q3!\n\n## Alice Example\n\n**From:** Alice Example \\<alice@example.com\\>  \n**To:** Bob \\<bob@example.com\\>  \n**Date:** ",
		"Hello Bob,  \nFrom here on we plan.  \n\\---  \n\\# not a heading",
		"\n---\n\n## Bob\n",
		"**Cc:** Carol \\<carol@example.com\\>",
		"**Attachments:**\n\n- doc.pdf (2.0 KB)\n",
		"Sounds **good**, see [the plan](https://example.org/plan) and https://example.org/raw.",
		"- first\n- second\n  - nested",
		"> inline quote",
		"![Remote pic](" + f.imageBase + "/pic.png)",
		"## alice@example.com",
		"Thanks!",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("thread markdown missing %q in:\n%s", want, md)
		}
	}
	for _, unwanted := range []string{"OLDQUOTE-HTML", "OLDQUOTE-TEXT", "On Tue, Bob wrote", "alert(1)", "/api/", "\n\n\n"} {
		if strings.Contains(md, unwanted) {
			t.Errorf("thread markdown contains %q:\n%s", unwanted, md)
		}
	}
	// Oldest first, whatever order notmuch's forest had.
	if a, b, c := strings.Index(md, "## Alice Example"), strings.Index(md, "## Bob"), strings.Index(md, "## alice@example.com"); !(a < b && b < c) {
		t.Errorf("markdown order %d %d %d", a, b, c)
	}
	if f.imageHits.Load() != 0 {
		t.Errorf("markdown export fetched %d images", f.imageHits.Load())
	}
	// A single message keeps its quoted history.
	for id, want := range map[string]string{"m3": "> OLDQUOTE-TEXT", "m2": "OLDQUOTE-HTML"} {
		if md := f.ok(t, "/api/message/"+id+"/export?format=md"); !strings.Contains(md, want) {
			t.Errorf("message %s markdown lost its quote:\n%s", id, md)
		}
	}
}

func TestHTMLToMarkdownShapes(t *testing.T) {
	convert := func(src string) string { return htmlToMarkdown(parseBodyFragment(sanitizeHTML(src, nil))) }
	for src, want := range map[string]string{
		`<h2>Title</h2><p>One<br>Two</p><p>Three</p>`:                                  "## Title\n\nOne  \nTwo\n\nThree",
		`<div>a</div><div><br></div><div>b</div>`:                                      "a\n\nb",
		`<ol><li>x</li><li><p>y</p><p>z</p></li></ol>`:                                 "1. x\n2. y\n\n   z",
		`<pre>code  here\n  indented</pre>`:                                            "```\ncode  here\\n  indented\n```",
		`<p>use <code>go test</code> and <i>care</i></p>`:                              "use `go test` and *care*",
		`<table><tr><th>A</th><th>B</th></tr><tr><td>1</td><td>2|3</td></tr></table>`:  "| A | B |\n| --- | --- |\n| 1 | 2\\|3 |",
		`<table><tr><td><p>layout</p></td></tr><tr><td><p>cells</p></td></tr></table>`: "layout\n\ncells",
		`<a href="https://x.test/"><img src="https://x.test/i.png" alt="logo"></a>`:    "[![logo](https://x.test/i.png)](https://x.test/)",
		`<img src="cid:abc" alt="inline">`:                                             "inline",
		`<a href="mailto:a@b.test">a@b.test</a>`:                                       "a@b.test",
		`<p>a_b *c*</p><hr><blockquote><p>q1</p><p>q2</p></blockquote>`:                "a\\_b \\*c\\*\n\n---\n\n> q1\n>\n> q2",
	} {
		if got := convert(src); got != want {
			t.Errorf("htmlToMarkdown(%s) =\n%q\nwant\n%q", src, got, want)
		}
	}
}

func TestExportHTMLIsSelfContained(t *testing.T) {
	f := exportServer(t)
	doc := f.ok(t, "/api/thread/abc/export?format=html")
	if !strings.HasPrefix(doc, "<!DOCTYPE html>") || !strings.Contains(doc, `<meta charset="utf-8">`) || !strings.Contains(doc, "<title>Re: Fwd: Café plans / Q3!</title>") {
		t.Fatalf("not a standalone document:\n%.400s", doc)
	}
	lower := strings.ToLower(doc)
	for _, unwanted := range []string{"<script", "/api/", "data-remote-src", "data-missing-cid", "<link", "@import", "oldquote-html", "oldquote-text"} {
		if strings.Contains(lower, unwanted) {
			t.Errorf("html export contains %q", unwanted)
		}
	}
	if regexp.MustCompile(`(?i)\s(src|srcset|background)\s*=\s*["']?\s*(https?:|//)`).MatchString(doc) {
		t.Errorf("html export references a remote resource")
	}
	logo := `src="` + dataURI("image/png", testPNG) + `" alt="Logo"`
	remote := `alt="Remote pic" src="` + dataURI("image/png", testPNG) + `"`
	for _, want := range []string{logo, remote, "Not an image", "Missing cid", "<article>", "doc.pdf", "(2.0 KB)", `style="white-space:pre-wrap"`, "Thanks!", "Carol &lt;carol@example.com&gt;", `<a href="https://example.org/plan"`} {
		if !strings.Contains(doc, want) {
			t.Errorf("html export missing %q", want)
		}
	}
	if strings.Count(doc, "<img") != 2 {
		t.Errorf("want only the two embeddable images, got %d", strings.Count(doc, "<img"))
	}
	// Single-message export keeps the quote.
	if doc := f.ok(t, "/api/message/m2/export?format=html"); !strings.Contains(doc, "OLDQUOTE-HTML") {
		t.Errorf("message html export lost its quote")
	}
	if doc := f.ok(t, "/api/message/m3/export?format=html"); !strings.Contains(doc, "OLDQUOTE-TEXT") {
		t.Errorf("message html export lost its text quote")
	}
}

func TestExportHTMLRefusesPrivateImageHostsByDefault(t *testing.T) {
	f := exportServer(t)
	f.s.exportDialControl = nil // the production guard
	doc := f.ok(t, "/api/thread/abc/export?format=html")
	if f.imageHits.Load() != 0 {
		t.Fatalf("guarded fetch reached the loopback server %d times", f.imageHits.Load())
	}
	if strings.Contains(doc, f.imageBase) || !strings.Contains(doc, "Remote pic") {
		t.Fatalf("refused image not reduced to its alt text")
	}
	if !strings.Contains(doc, dataURI("image/png", testPNG)) {
		t.Fatalf("cid image should still be inlined")
	}
}

func TestTrailingQuoteTrimming(t *testing.T) {
	for in, want := range map[string]string{
		"Fresh\n\nOn Mon, X wrote:\n> old\n> older\n":   "Fresh",
		"Top\n-----Original Message-----\nFrom: a\n> q": "Top",
		"Mine\n> theirs\nmy interleaved answer\n> more": "Mine\n> theirs\nmy interleaved answer\n> more",
		"> only quotes\n> here":                         "> only quotes\n> here",
		"No quotes at all":                              "No quotes at all",
		"Reply\n\n-- \nSig\n> q":                        "Reply\n\n-- \nSig",
	} {
		if got := trimTextQuote(in); got != want {
			t.Errorf("trimTextQuote(%q) = %q, want %q", in, got, want)
		}
	}
	trim := func(src string) string {
		root := parseBodyFragment(sanitizeHTML(src, nil))
		trimTrailingHTMLQuote(root)
		var b strings.Builder
		for c := root.FirstChild; c != nil; c = c.NextSibling {
			_ = html.Render(&b, c)
		}
		return htmlToText(b.String())
	}
	for src, want := range map[string]string{
		`<p>New</p><div class="moz-cite-prefix">On X wrote:</div><blockquote type="cite">old</blockquote>`: "New",
		`<p>New</p><hr><div id="divRplyFwdMsg">From: X</div><div>old body</div>`:                           "New",
		`<p>New</p><blockquote type="cite">old</blockquote><p>interleaved</p>`:                             "New\nold\ninterleaved",
		`<div class="gmail_quote">only a quote</div>`:                                                      "only a quote",
	} {
		if got := trim(src); got != want {
			t.Errorf("trim(%s) = %q, want %q", src, got, want)
		}
	}
}

func TestExportPDF(t *testing.T) {
	browser, err := findPDFBrowser("")
	if err != nil {
		t.Skip("no browser for PDF export: ", err)
	}
	f := exportServer(t)
	start := time.Now()
	w := f.get(t, "/api/thread/abc/export?format=pdf")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(w.Body.Bytes(), []byte("%PDF")) {
		t.Fatalf("pdf via %s = %d %q %.200s", browser, w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	t.Logf("pdf via %s: %d bytes in %s", browser, w.Body.Len(), time.Since(start).Round(time.Millisecond))
}

func TestExportPDFWithoutBrowserIs503(t *testing.T) {
	f := exportServer(t)
	f.s.PDFBrowser = filepath.Join(t.TempDir(), "no-such-chrome")
	w := f.get(t, "/api/message/m1/export?format=pdf")
	if w.Code != 503 || !strings.Contains(decodeMap(t, w)["detail"].(string), "--pdf-browser") {
		t.Fatalf("missing browser = %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(errNoPDFBrowser.Error(), "PDF export needs Google Chrome or Chromium on the server") {
		t.Fatal(errNoPDFBrowser)
	}
}

func TestExportPDFBrowserFailureIs500(t *testing.T) {
	f := exportServer(t)
	fake := filepath.Join(t.TempDir(), "chrome")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho 'boom' >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.s.PDFBrowser = fake
	w := f.get(t, "/api/message/m1/export?format=pdf")
	if w.Code != 500 || !strings.Contains(w.Body.String(), "boom") {
		t.Fatalf("failing browser = %d %s", w.Code, w.Body.String())
	}
	// A browser that "succeeds" without writing a PDF is still a failure.
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nfor a; do case $a in --print-to-pdf=*) printf 'nope' > \"${a#--print-to-pdf=}\";; esac; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if w := f.get(t, "/api/message/m1/export?format=pdf"); w.Code != 500 {
		t.Fatalf("non-pdf output = %d %s", w.Code, w.Body.String())
	}
}

func TestExportImageFetchLimits(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(make([]byte, exportImageMaxBytes+10))
	}))
	defer big.Close()
	s, _ := testServer(t, ModeNormal)
	s.exportDialControl = func(string, string, syscall.RawConn) error { return nil }
	u, _ := url.Parse(big.URL)
	got := s.fetchExportImages(t.Context(), []string{big.URL + "/big.png", "http://" + u.Host + "/other"})
	if len(got) != 0 {
		t.Fatalf("oversized images embedded: %d", len(got))
	}
}
