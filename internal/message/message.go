// Package message builds and parses RFC 5322/MIME messages used by the mail API.
package message

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"path/filepath"
	"strings"
	"time"
)

// Attachment is a decoded MIME attachment or related resource.
type Attachment struct {
	MediaType string
	Data      []byte
	Filename  string
	ContentID string
}

// Headers are the common outgoing message headers.
type Headers struct {
	From, To, Cc, Bcc, Subject string
	Date                       time.Time
	MessageID                  string
	InReplyTo                  string
	References                 string
	Draft                      bool
}

// Original is the forwarding-relevant semantic content of a parsed message.
type Original struct {
	Headers     mail.Header
	Plain       string
	HTML        string
	Related     []Attachment
	Attachments []Attachment
}

// NewMessageID returns a bracketed Message-ID in domain.
func NewMessageID(domain string, now time.Time) (string, error) {
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("<%d.%x@%s>", now.UnixNano(), token[:], domain), nil
}

// GuessMediaType applies browser-provided type first, then filename guessing.
func GuessMediaType(filename, supplied string) string {
	if strings.Contains(supplied, "/") {
		if base, _, err := mime.ParseMediaType(supplied); err == nil && strings.Contains(base, "/") {
			return base
		}
	}
	if guessed := mime.TypeByExtension(filepath.Ext(filename)); guessed != "" {
		if base, _, err := mime.ParseMediaType(guessed); err == nil {
			return base
		}
	}
	return "application/octet-stream"
}

func textEntity(mediaType, body string) []byte {
	var out bytes.Buffer
	fmt.Fprintf(&out, "Content-Type: %s; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", mediaType)
	qw := quotedprintable.NewWriter(&out)
	_, _ = io.WriteString(qw, strings.ReplaceAll(body, "\r\n", "\n"))
	_ = qw.Close()
	return out.Bytes()
}

func binaryEntity(a Attachment, related bool) []byte {
	var out bytes.Buffer
	mediaType := a.MediaType
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	params := map[string]string{}
	if a.Filename != "" {
		params["name"] = a.Filename
	}
	fmt.Fprintf(&out, "Content-Type: %s\r\n", mime.FormatMediaType(mediaType, params))
	fmt.Fprint(&out, "Content-Transfer-Encoding: base64\r\n")
	if a.ContentID != "" {
		cid := a.ContentID
		if !strings.HasPrefix(cid, "<") {
			cid = "<" + cid + ">"
		}
		fmt.Fprintf(&out, "Content-ID: %s\r\n", cid)
	}
	disp := "attachment"
	if related {
		disp = "inline"
	}
	dispParams := map[string]string{}
	if a.Filename != "" {
		dispParams["filename"] = a.Filename
	}
	fmt.Fprintf(&out, "Content-Disposition: %s\r\n\r\n", mime.FormatMediaType(disp, dispParams))
	enc := base64.NewEncoder(base64.StdEncoding, newBase64LineWriter(&out))
	_, _ = enc.Write(a.Data)
	_ = enc.Close()
	fmt.Fprint(&out, "\r\n")
	return out.Bytes()
}

type base64LineWriter struct {
	w io.Writer
	n int
}

func newBase64LineWriter(w io.Writer) *base64LineWriter { return &base64LineWriter{w: w} }
func (w *base64LineWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		room := 76 - w.n
		if room == 0 {
			if _, err := io.WriteString(w.w, "\r\n"); err != nil {
				return written, err
			}
			w.n = 0
			room = 76
		}
		n := min(room, len(p))
		if _, err := w.w.Write(p[:n]); err != nil {
			return written, err
		}
		w.n += n
		written += n
		p = p[n:]
	}
	return written, nil
}

func multipartEntity(subtype string, parts [][]byte) ([]byte, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, raw := range parts {
		h := textproto.MIMEHeader{}
		head, content, ok := bytes.Cut(raw, []byte("\r\n\r\n"))
		if !ok {
			return nil, fmt.Errorf("invalid MIME entity")
		}
		for _, line := range bytes.Split(head, []byte("\r\n")) {
			key, value, found := bytes.Cut(line, []byte(":"))
			if found {
				h.Add(string(key), strings.TrimSpace(string(value)))
			}
		}
		part, err := mw.CreatePart(h)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(content); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Content-Type: multipart/%s; boundary=%q\r\n\r\n", subtype, mw.Boundary())
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

func isASCIIHeader(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func writeHeaders(out *bytes.Buffer, h Headers) {
	for _, item := range [][2]string{{"From", h.From}, {"To", h.To}, {"Cc", h.Cc}, {"Bcc", h.Bcc}, {"Subject", h.Subject}, {"Date", h.Date.Format(time.RFC1123Z)}, {"Message-ID", h.MessageID}, {"In-Reply-To", h.InReplyTo}, {"References", h.References}} {
		if item[1] != "" || item[0] == "To" || item[0] == "Subject" {
			val := strings.ReplaceAll(strings.ReplaceAll(item[1], "\r", ""), "\n", "")
			if item[0] == "Subject" && val != "" && !isASCIIHeader(val) {
				val = mime.QEncoding.Encode("utf-8", val)
			}
			fmt.Fprintf(out, "%s: %s\r\n", item[0], val)
		}
	}
	if h.Draft {
		fmt.Fprint(out, "X-Unified-Mail-Draft: 1\r\n")
	}
	fmt.Fprint(out, "MIME-Version: 1.0\r\n")
}

// Build creates a plain message with optional attachments.
func Build(h Headers, body string, attachments []Attachment) ([]byte, error) {
	entity := textEntity("text/plain", body)
	if len(attachments) > 0 {
		parts := [][]byte{entity}
		for _, a := range attachments {
			parts = append(parts, binaryEntity(a, false))
		}
		var err error
		entity, err = multipartEntity("mixed", parts)
		if err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	writeHeaders(&out, h)
	out.Write(entity)
	return out.Bytes(), nil
}

func forwardAttribution(h mail.Header) string {
	return "---------- Forwarded message ----------\n" +
		"From: " + h.Get("From") + "\n" +
		"Date: " + h.Get("Date") + "\n" +
		"Subject: " + h.Get("Subject") + "\n" +
		"To: " + h.Get("To") + "\n"
}

func escapeHTMLText(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&#39;", "\n", "<br>\n")
	return r.Replace(s)
}

// BuildForward creates the inline-forward MIME tree used by the Python API.
func BuildForward(h Headers, note string, original Original, extra []Attachment) ([]byte, error) {
	attrib := forwardAttribution(original.Headers)
	plain := attrib + "\n" + original.Plain + "\n"
	if note != "" {
		plain = note + "\n\n" + plain
	}
	var entity []byte
	var err error
	if original.HTML != "" {
		prefix := "<div>" + escapeHTMLText(attrib) + "</div>\n"
		if note != "" {
			prefix = "<div>" + escapeHTMLText(note) + "</div><br>\n" + prefix
		}
		relatedParts := [][]byte{textEntity("text/html", prefix+original.HTML)}
		for _, a := range original.Related {
			relatedParts = append(relatedParts, binaryEntity(a, true))
		}
		related, e := multipartEntity("related", relatedParts)
		if e != nil {
			return nil, e
		}
		alt, e := multipartEntity("alternative", [][]byte{textEntity("text/plain", plain), related})
		if e != nil {
			return nil, e
		}
		parts := [][]byte{alt}
		for _, a := range append(append([]Attachment(nil), original.Attachments...), extra...) {
			parts = append(parts, binaryEntity(a, false))
		}
		entity, err = multipartEntity("mixed", parts)
	} else {
		all := append(append([]Attachment(nil), original.Attachments...), extra...)
		entity = textEntity("text/plain", plain)
		if len(all) > 0 {
			parts := [][]byte{entity}
			for _, a := range all {
				parts = append(parts, binaryEntity(a, false))
			}
			entity, err = multipartEntity("mixed", parts)
		}
	}
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	writeHeaders(&out, h)
	out.Write(entity)
	return out.Bytes(), nil
}
