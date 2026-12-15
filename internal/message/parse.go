package message

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

type leaf struct {
	mediaType, disposition, filename, cid string
	data                                  []byte
}

func decodeBody(h textproto.MIMEHeader, r io.Reader) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))) {
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		r = quotedprintable.NewReader(r)
	}
	return io.ReadAll(r)
}

func walkMIME(h textproto.MIMEHeader, r io.Reader, out *[]leaf) error {
	mediaType, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || mediaType == "" {
		mediaType = "text/plain"
	}
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(r, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := walkMIME(part.Header, part, out); err != nil {
				return err
			}
		}
	}
	data, err := decodeBody(h, r)
	if err != nil {
		return err
	}
	if strings.HasPrefix(mediaType, "text/") && params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") && !strings.EqualFold(params["charset"], "us-ascii") {
		decoded, decodeErr := charset.NewReaderLabel(params["charset"], bytes.NewReader(data))
		if decodeErr == nil {
			if converted, readErr := io.ReadAll(decoded); readErr == nil {
				data = converted
			}
		}
	}
	disp, dispParams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	filename := dispParams["filename"]
	if filename == "" {
		filename = params["name"]
	}
	*out = append(*out, leaf{mediaType: mediaType, disposition: strings.ToLower(disp), filename: filename, cid: h.Get("Content-ID"), data: data})
	return nil
}

func looksLikeHTML(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(s, "<!doctype ") || strings.HasPrefix(s, "<html")
}

func htmlText(src string) string {
	root, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return src
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "script" || n.Data == "style" || n.Data == "head") {
			return
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "br", "p", "div", "tr", "li", "h1", "h2", "h3", "h4", "h5", "h6", "table", "blockquote":
				b.WriteByte('\n')
			}
		}
	}
	walk(root)
	lines := strings.Split(b.String(), "\n")
	clean := make([]string, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(strings.Join(strings.Fields(line), " ")); line != "" {
			clean = append(clean, line)
		}
	}
	return strings.Join(clean, "\n")
}

// ParseOriginal decodes an RFC 5322 message for semantic inline forwarding.
func ParseOriginal(raw []byte) (Original, error) {
	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		return Original{}, fmt.Errorf("parse original message: %w", err)
	}
	var leaves []leaf
	if err := walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, &leaves); err != nil {
		return Original{}, fmt.Errorf("parse original MIME: %w", err)
	}
	out := Original{Headers: msg.Header}
	bodyPlain := -1
	bodyHTML := -1
	for i, part := range leaves {
		bodyCandidate := part.disposition != "attachment" && part.filename == "" && part.cid == ""
		if bodyCandidate && part.mediaType == "text/plain" && bodyPlain < 0 {
			bodyPlain = i
		}
		if bodyCandidate && part.mediaType == "text/html" && bodyHTML < 0 {
			bodyHTML = i
		}
	}
	if bodyHTML >= 0 {
		out.HTML = string(leaves[bodyHTML].data)
	}
	if bodyPlain >= 0 && !looksLikeHTML(string(leaves[bodyPlain].data)) {
		out.Plain = string(leaves[bodyPlain].data)
	} else if out.HTML != "" {
		out.Plain = htmlText(out.HTML)
	} else if bodyPlain >= 0 {
		out.Plain = htmlText(string(leaves[bodyPlain].data))
	}
	for i, part := range leaves {
		if i == bodyPlain || i == bodyHTML {
			continue
		}
		attachment := Attachment{MediaType: part.mediaType, Data: part.data, Filename: part.filename, ContentID: part.cid}
		if part.cid != "" {
			out.Related = append(out.Related, attachment)
		} else {
			if attachment.Filename == "" {
				_, subtype, _ := strings.Cut(part.mediaType, "/")
				if subtype == "" {
					subtype = "octet-stream"
				}
				attachment.Filename = "attachment." + subtype
			}
			out.Attachments = append(out.Attachments, attachment)
		}
	}
	return out, nil
}
