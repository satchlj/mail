package mailapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSanitizePolicyAndCIDRewriting(t *testing.T) {
	src := `<script>alert(1)</script><div class="gmail_quote evil um-quote-folded" id="bad" style="color:red;background:url(https://evil)">quoted</div><blockquote type="cite">old</blockquote><img src="CID:photo"><img src="https://tracker/x"><a href="javascript:alert(1)">x</a><a href="https://safe.test">safe</a>`
	got := sanitizeHTML(src, func(cid string) string {
		if cid == "photo" {
			return "/api/message/m/part/2"
		}
		return ""
	})
	for _, bad := range []string{"<script", "alert(1)", " evil", "um-quote-folded", `id="bad"`, `url(`} {
		if strings.Contains(got, bad) {
			t.Fatalf("unsafe %q survived: %s", bad, got)
		}
	}
	for _, want := range []string{`class="gmail_quote"`, `type="cite"`, `src="/api/message/m/part/2"`, `data-remote-src="https://tracker/x"`, `rel="noopener noreferrer"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}

func TestSanitizeDropsEscapedStyleAndMissingCID(t *testing.T) {
	got := sanitizeHTML(`<p style="color:red;\\75 rl(x)">x</p><img src="cid:nope">`, func(string) string { return "" })
	if strings.Contains(got, "style=") {
		t.Fatalf("style survived: %s", got)
	}
	if !strings.Contains(got, `data-missing-cid="1"`) {
		t.Fatalf("missing cid marker: %s", got)
	}
}

func TestTreeRenderingAttachmentsHTMLTextAndDepth(t *testing.T) {
	raw := `[[[{"id":"m1","timestamp":1,"tags":["inbox"],"headers":{"From":"A","Subject":"S"},"body":[{"id":1,"content-type":"multipart/related","content":[{"id":2,"content-type":"text/html","content":"<p>Hello <b>world</b><img src=\"cid:pic\"></p>"},{"id":3,"content-type":"image/png","content-disposition":"inline","content-id":"<pic>","filename":"inline.png","content":null,"content-length":4},{"id":4,"content-type":"application/pdf","content-disposition":"attachment","content-id":"<gmail-attachment>","filename":"doc.pdf","content":null,"content-length":9}]}]},[[{"id":"m2","timestamp":2,"tags":[],"headers":{},"body":[{"id":1,"content-type":"text/plain","content":"reply"}]},[]]]]]]`
	forest, err := parseForest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	var got []simplifiedMessage
	for _, tree := range forest {
		flatten(tree, 0, &got)
	}
	if len(got) != 2 || got[0].Depth != 0 || got[1].Depth != 1 {
		t.Fatalf("messages=%+v", got)
	}
	if got[0].BodyText == nil || *got[0].BodyText != "Hello world" {
		t.Fatalf("body text=%v", got[0].BodyText)
	}
	if got[0].BodyHTML == nil || !strings.Contains(*got[0].BodyHTML, "/api/message/m1/part/3") {
		t.Fatalf("body html=%v", got[0].BodyHTML)
	}
	if len(got[0].Attachments) != 1 || got[0].Attachments[0].Filename != "doc.pdf" {
		b, _ := json.Marshal(got[0])
		t.Fatalf("attachments: %s", b)
	}
}

func TestHTMLToTextAndSnippet(t *testing.T) {
	text := htmlToText(`<head><style>x</style></head><div>Hello&nbsp; world</div><p>Next<br>line</p><script>bad</script>`)
	if text != "Hello world\nNext\nline" {
		t.Fatalf("text=%q", text)
	}
	msg := &NMMessage{Body: []Part{{ID: 1, ContentType: "text/plain", Content: json.RawMessage(`"On Monday wrote:\n> old\nMy answer https://example.test/x"`)}}}
	if got := extractSnippet(msg); got != "My answer" {
		t.Fatalf("snippet=%q", got)
	}
}
