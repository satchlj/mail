package message

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

type parsedEntity struct {
	Type, Filename, CID string
	Body                []byte
	Children            []parsedEntity
}

func parseEntity(t *testing.T, h textproto.MIMEHeader, r io.Reader) parsedEntity {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	entity := parsedEntity{Type: mediaType, CID: h.Get("Content-ID")}
	_, disposition, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	entity.Filename = disposition["filename"]
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(r, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			entity.Children = append(entity.Children, parseEntity(t, part.Header, part))
		}
		return entity
	}
	body, err := decodeBody(h, r)
	if err != nil {
		t.Fatal(err)
	}
	entity.Body = body
	return entity
}

func parseMessage(t *testing.T, raw []byte) (*mail.Message, parsedEntity) {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return msg, parseEntity(t, textproto.MIMEHeader(msg.Header), msg.Body)
}

func TestBuildMessageHeadersRecipientsAndAttachment(t *testing.T) {
	h := Headers{From: "Sender <a@example.com>", To: "one@example.com, two@example.com", Cc: "cc@example.com", Bcc: "hidden@example.com", Subject: "hello", Date: time.Unix(1700000000, 0), MessageID: "<m@example.com>", InReplyTo: "<old@example.com>", References: "<first@example.com> <old@example.com>"}
	raw, err := Build(h, "plain body", []Attachment{{MediaType: "application/octet-stream", Filename: "data.bin", Data: []byte{0, 1, 2}}})
	if err != nil {
		t.Fatal(err)
	}
	msg, root := parseMessage(t, raw)
	if msg.Header.Get("Bcc") != "hidden@example.com" || msg.Header.Get("In-Reply-To") != "<old@example.com>" || msg.Header.Get("References") != h.References {
		t.Fatalf("headers=%v", msg.Header)
	}
	if root.Type != "multipart/mixed" || len(root.Children) != 2 || root.Children[0].Type != "text/plain" || string(root.Children[0].Body) != "plain body" {
		t.Fatalf("root=%+v", root)
	}
	if root.Children[1].Filename != "data.bin" || !bytes.Equal(root.Children[1].Body, []byte{0, 1, 2}) {
		t.Fatalf("attachment=%+v", root.Children[1])
	}
}

func TestForwardMIMESemanticsAndOrdering(t *testing.T) {
	originalRaw := []byte("From: Original <o@example.com>\r\nTo: You <y@example.com>\r\nDate: Tue, 2 Jan 2024 03:04:05 +0000\r\nSubject: Original subject\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=outer\r\n\r\n--outer\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nReadable original\r\n--alt\r\nContent-Type: multipart/related; boundary=rel\r\n\r\n--rel\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><b>VERBATIM</b><img src=\"cid:pic\"></body></html>\r\n--rel\r\nContent-Type: image/png\r\nContent-ID: <pic>\r\nContent-Disposition: inline; filename=\"pic.png\"\r\nContent-Transfer-Encoding: base64\r\n\r\nUE5H\r\n--rel--\r\n--alt--\r\n--outer\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"old.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\nUERG\r\n--outer--\r\n")
	original, err := ParseOriginal(originalRaw)
	if err != nil {
		t.Fatal(err)
	}
	if original.Plain != "Readable original" && original.Plain != "Readable original\r\n" {
		t.Fatalf("plain=%q", original.Plain)
	}
	if len(original.Related) != 1 || len(original.Attachments) != 1 {
		t.Fatalf("original=%+v", original)
	}
	raw, err := BuildForward(Headers{From: "a@example.com", To: "b@example.com", Subject: "Fwd", Date: time.Unix(1700000000, 0), MessageID: "<new@example.com>"}, "My note <safe>", original, []Attachment{{MediaType: "text/plain", Filename: "new.txt", Data: []byte("NEW")}})
	if err != nil {
		t.Fatal(err)
	}
	_, root := parseMessage(t, raw)
	if root.Type != "multipart/mixed" || len(root.Children) != 3 {
		t.Fatalf("root=%+v", root)
	}
	alt := root.Children[0]
	if alt.Type != "multipart/alternative" || len(alt.Children) != 2 {
		t.Fatalf("alt=%+v", alt)
	}
	if !strings.Contains(string(alt.Children[0].Body), "Forwarded message") || !strings.Contains(string(alt.Children[0].Body), "Readable original") {
		t.Fatalf("plain forward=%q", alt.Children[0].Body)
	}
	related := alt.Children[1]
	if related.Type != "multipart/related" || len(related.Children) != 2 || related.Children[1].CID != "<pic>" || related.Children[1].Filename != "pic.png" {
		t.Fatalf("related=%+v", related)
	}
	html := string(related.Children[0].Body)
	if !strings.Contains(html, "My note &lt;safe&gt;") || !strings.Contains(html, `<html><body><b>VERBATIM</b><img src="cid:pic"></body></html>`) {
		t.Fatalf("html=%q", html)
	}
	if root.Children[1].Filename != "old.pdf" || string(root.Children[1].Body) != "PDF" || root.Children[2].Filename != "new.txt" || string(root.Children[2].Body) != "NEW" {
		t.Fatalf("attachment order=%+v", root.Children)
	}
}

func TestPlainForwardAvoidsHTMLAlternative(t *testing.T) {
	original, err := ParseOriginal([]byte("From: a@example.com\r\nTo: b@example.com\r\nSubject: plain\r\nContent-Type: text/plain\r\n\r\nbody"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := BuildForward(Headers{From: "a@example.com", To: "b@example.com", Date: time.Now(), MessageID: "<x@example.com>"}, "", original, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, root := parseMessage(t, raw)
	if root.Type != "text/plain" || !strings.Contains(string(root.Body), "body") {
		t.Fatalf("root=%+v", root)
	}
}

func TestBuildEncodesNonASCIISubject(t *testing.T) {
	asciiRaw, err := Build(Headers{
		From:      "a@example.com",
		To:        "b@example.com",
		Subject:   "Plain ASCII Subject",
		Date:      time.Unix(1700000000, 0),
		MessageID: "<ascii@example.com>",
	}, "hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(asciiRaw, []byte("Subject: Plain ASCII Subject\r\n")) {
		t.Fatalf("ASCII subject unexpectedly altered:\n%s", asciiRaw)
	}

	want := "Café — 日本語 ✉️"
	utf8Raw, err := Build(Headers{
		From:      "a@example.com",
		To:        "b@example.com",
		Subject:   want,
		Date:      time.Unix(1700000000, 0),
		MessageID: "<utf8@example.com>",
	}, "hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := parseMessage(t, utf8Raw)
	rawSubj := msg.Header.Get("Subject")
	if !strings.Contains(strings.ToLower(rawSubj), "=?utf-8?q?") {
		t.Fatalf("expected RFC 2047 Q-encoded subject, got %q", rawSubj)
	}
	for i := 0; i < len(rawSubj); i++ {
		if rawSubj[i] >= 0x80 {
			t.Fatalf("encoded subject contains non-ASCII byte %x: %q", rawSubj[i], rawSubj)
		}
	}
	decoded, err := (&mime.WordDecoder{}).DecodeHeader(rawSubj)
	if err != nil {
		t.Fatalf("DecodeHeader(%q): %v", rawSubj, err)
	}
	if decoded != want {
		t.Fatalf("decoded subject = %q, want %q", decoded, want)
	}
}
