package mailmcp

import (
	"strings"
	"testing"
)

func TestValidateRecipients(t *testing.T) {
	r, err := validateRecipients([]string{"Ann <ann@example.com>", "bob@example.org"}, []string{`"Doe, Jo" <jo@example.com>`}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.To, ", "); got != `"Ann" <ann@example.com>, bob@example.org` {
		t.Fatalf("to = %q", got)
	}
	// A display name with a comma would be re-split by the backend: keep the address only.
	if r.Cc[0] != "jo@example.com" || r.count() != 3 {
		t.Fatalf("cc = %v count = %d", r.Cc, r.count())
	}
	bad := []struct {
		name        string
		to, cc, bcc []string
		requireTo   bool
		want        string
	}{
		{"no to", nil, []string{"a@example.com"}, nil, true, "at least one To"},
		{"two in one entry", []string{"a@example.com, b@example.com"}, nil, nil, true, "not a valid"},
		{"garbage", []string{"not an address"}, nil, nil, true, "not a valid"},
		{"header injection", []string{"a@example.com\r\nBcc: evil@example.com"}, nil, nil, true, "line break"},
		{"empty entry", []string{" "}, nil, nil, true, "empty"},
		{"too many", make21(), nil, nil, true, "too many"},
		{"too many split", make21()[:10], make21()[:6], make21()[:5], true, "too many"},
	}
	for _, c := range bad {
		if _, err := validateRecipients(c.to, c.cc, c.bcc, c.requireTo); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := validateRecipients(nil, nil, nil, false); err != nil {
		t.Errorf("draft without recipients: %v", err)
	}
}

func make21() []string {
	out := make([]string, 21)
	for i := range out {
		out[i] = "u" + string(rune('a'+i)) + "@example.com"
	}
	return out
}

func TestSubjectBodyIDs(t *testing.T) {
	if validateSubject("ok") != nil || validateSubject("a\nb") == nil || validateSubject(strings.Repeat("x", 999)) == nil {
		t.Fatal("subject validation")
	}
	if validateBody("hi\n") != nil || validateBody(strings.Repeat("x", maxBodyBytes+1)) == nil || validateBody("\xff") == nil {
		t.Fatal("body validation")
	}
	if id, err := cleanMessageID("x", " <abc@d.e> "); err != nil || id != "abc@d.e" {
		t.Fatalf("id = %q %v", id, err)
	}
	for _, bad := range []string{"", "<>", `a"b@c`, "a\nb@c", strings.Repeat("a", 999)} {
		if _, err := cleanMessageID("x", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if id, err := cleanThreadID("thread:00000000000058f8"); err != nil || id != "00000000000058f8" {
		t.Fatalf("thread = %q %v", id, err)
	}
	for _, bad := range []string{"", "XYZ", "id:abc", strings.Repeat("a", 65)} {
		if _, err := cleanThreadID(bad); err == nil {
			t.Errorf("accepted thread %q", bad)
		}
	}
}

func TestReplyReferencesMatchesBackend(t *testing.T) {
	irt, refs := replyReferences("orig@x", "")
	if irt != "<orig@x>" || refs != "<orig@x>" {
		t.Fatalf("no refs: %q %q", irt, refs)
	}
	_, refs = replyReferences("orig@x", "  <a@x>\n\t<b@x> ")
	if refs != "<a@x> <b@x> <orig@x>" {
		t.Fatalf("refs = %q", refs)
	}
}

const storedDraft1 = "From: alice@example.net\r\nTo: Ann <ann@example.com>, bob@example.org\r\nBcc: hidden@example.net\r\nSubject: =?utf-8?q?caf=C3=A9?=\r\nDate: Sun, 25 Oct 2026 10:00:00 +0000\r\nMessage-ID: <d1@example.net>\r\nIn-Reply-To: <orig@x>\r\nReferences: <a@x> <orig@x>\r\nX-Unified-Mail-Draft: 1\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nline one=\r\n still one\r\nline two=20\r\n"

func TestParseStoredDraft(t *testing.T) {
	d, err := parseStoredDraft([]byte(storedDraft1), "Alice@Example.net")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.to, "|") != `"Ann" <ann@example.com>|bob@example.org` || len(d.cc) != 0 || strings.Join(d.bcc, "|") != "hidden@example.net" {
		t.Fatalf("recipients %v %v %v", d.to, d.cc, d.bcc)
	}
	if d.subject != "café" || d.irt != "orig@x" || d.body != "line one still one\nline two \n" {
		t.Fatalf("subject %q irt %q body %q", d.subject, d.irt, d.body)
	}
	if _, err := parseStoredDraft([]byte(storedDraft1), "someone@else.org"); err == nil {
		t.Fatal("accepted a draft from another sender")
	}
	multi := "From: alice@example.net\r\nTo: a@b.c\r\nSubject: x\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n--B\r\nContent-Type: text/plain\r\n\r\nhi\r\n--B\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=a.pdf\r\n\r\n%PDF\r\n--B--\r\n"
	if _, err := parseStoredDraft([]byte(multi), "alice@example.net"); err == nil || !strings.Contains(err.Error(), "attachments") {
		t.Fatalf("draft with attachment: %v", err)
	}
}
