package mailapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	htmlstd "html"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/net/html"
)

type Part struct {
	ID                 int             `json:"id"`
	ContentType        string          `json:"content-type"`
	ContentDisposition string          `json:"content-disposition"`
	ContentID          string          `json:"content-id"`
	Filename           string          `json:"filename"`
	ContentLength      *int64          `json:"content-length"`
	Content            json.RawMessage `json:"content"`
}

type NMMessage struct {
	ID        string            `json:"id"`
	Timestamp int64             `json:"timestamp"`
	Tags      []string          `json:"tags"`
	Headers   map[string]string `json:"headers"`
	Body      []Part            `json:"body"`
	Filenames filenames         `json:"filename"`
}

// filenames is notmuch's per-message "filename": a list of every file holding
// the message, or a single string from notmuch releases before 0.30.
type filenames []string

func (f *filenames) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*f = filenames{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*f = many
	return nil
}

type Node struct {
	Message  *NMMessage
	Children []Node
}

func (n *Node) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil || len(pair) != 2 {
		if err == nil {
			err = fmt.Errorf("notmuch node has %d elements", len(pair))
		}
		return err
	}
	if string(pair[0]) != "null" {
		var msg NMMessage
		if err := json.Unmarshal(pair[0], &msg); err != nil {
			return err
		}
		n.Message = &msg
	}
	return json.Unmarshal(pair[1], &n.Children)
}

type Forest [][]Node

func parseForest(raw []byte) (Forest, error) {
	var forest Forest
	if err := json.Unmarshal(raw, &forest); err != nil {
		return nil, fmt.Errorf("decode notmuch show JSON: %w", err)
	}
	return forest, nil
}

type attachment struct {
	Part        int    `json:"part"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        *int64 `json:"size"`
}

type collected struct {
	Text, HTML     string
	CIDs           map[string]int
	InlineCIDParts map[int]bool
	Attachments    []attachment
}

func rawString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func childParts(raw json.RawMessage) []Part {
	var parts []Part
	_ = json.Unmarshal(raw, &parts)
	return parts
}

func messageBodies(raw json.RawMessage) [][]Part {
	var msgs []struct {
		Body []Part `json:"body"`
	}
	if json.Unmarshal(raw, &msgs) != nil {
		return nil
	}
	out := make([][]Part, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Body)
	}
	return out
}

func walkPart(part Part, out *collected) {
	ctype := strings.ToLower(part.ContentType)
	if strings.HasPrefix(ctype, "multipart/") {
		for _, child := range childParts(part.Content) {
			walkPart(child, out)
		}
		return
	}
	if ctype == "message/rfc822" {
		for _, body := range messageBodies(part.Content) {
			for _, child := range body {
				walkPart(child, out)
			}
		}
		return
	}
	cid := strings.Trim(part.ContentID, "<>")
	disposition := strings.ToLower(strings.TrimSpace(part.ContentDisposition))
	if cid != "" {
		out.CIDs[cid] = part.ID
		// Gmail gives some regular attachments a Content-ID. Only CID parts not
		// explicitly marked as attachments should be hidden as inline resources.
		if disposition != "attachment" {
			out.InlineCIDParts[part.ID] = true
		}
	}
	content, isString := rawString(part.Content)
	bodyCandidate := isString && part.Filename == "" && disposition != "attachment"
	switch {
	case ctype == "text/html" && bodyCandidate && out.HTML == "":
		out.HTML = content
	case ctype == "text/plain" && bodyCandidate && out.Text == "":
		out.Text = content
	case disposition == "attachment" || part.Filename != "" || len(part.Content) == 0 || string(part.Content) == "null":
		name := part.Filename
		if name == "" {
			name = fmt.Sprintf("part-%d", part.ID)
		}
		out.Attachments = append(out.Attachments, attachment{part.ID, name, ctype, part.ContentLength})
	}
}

var htmlish = regexp.MustCompile(`(?i)^\s*(?:<!doctype\s|<html[\s>])`)
var quoteLine = regexp.MustCompile(`(?m)^\s*(>|On .{0,120} wrote:)`)
var bareURL = regexp.MustCompile(`https?://\S+`)
var whitespace = regexp.MustCompile(`\s+`)

func collectMessage(msg *NMMessage) collected {
	out := collected{CIDs: map[string]int{}, InlineCIDParts: map[int]bool{}}
	for _, part := range msg.Body {
		walkPart(part, &out)
	}
	return out
}

func htmlToText(src string) string {
	root, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return strings.TrimSpace(htmlstd.UnescapeString(regexp.MustCompile(`<[^>]+>`).ReplaceAllString(src, " ")))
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
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimSpace(strings.Join(strings.Fields(strings.ReplaceAll(line, " ", " ")), " "))
		if line == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
				blank = true
			}
			continue
		}
		out = append(out, line)
		blank = false
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func extractSnippet(msg *NMMessage) string {
	out := collectMessage(msg)
	text := out.Text
	if htmlish.MatchString(text) {
		text = ""
	}
	if text == "" && out.HTML != "" {
		text = htmlToText(out.HTML)
	}
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !quoteLine.MatchString(line) {
			kept = append(kept, line)
		}
	}
	candidate := strings.TrimSpace(strings.Join(kept, "\n"))
	if candidate == "" {
		candidate = text
	}
	candidate = bareURL.ReplaceAllString(candidate, "")
	candidate = whitespace.ReplaceAllString(candidate, " ")
	candidate = strings.TrimSpace(candidate)
	r := []rune(candidate)
	if len(r) > 200 {
		candidate = string(r[:200])
	}
	return candidate
}

type simplifiedMessage struct {
	ID          string           `json:"id"`
	Timestamp   int64            `json:"timestamp"`
	Tags        []string         `json:"tags"`
	From        *string          `json:"from"`
	ReplyTo     *string          `json:"reply_to"`
	To          *string          `json:"to"`
	CC          *string          `json:"cc"`
	Subject     *string          `json:"subject"`
	Date        *string          `json:"date"`
	Attachments []attachment     `json:"attachments"`
	BodyHTML    *string          `json:"body_html"`
	BodyText    *string          `json:"body_text"`
	Depth       int              `json:"depth"`
	Unsubscribe *unsubscribeView `json:"unsubscribe"`
}

func strptr(m map[string]string, key string) *string {
	if v, ok := m[key]; ok {
		return &v
	}
	return nil
}
func simplifyMessage(msg *NMMessage) simplifiedMessage {
	out := collectMessage(msg)
	text, src := out.Text, out.HTML
	if htmlish.MatchString(text) {
		if src == "" {
			src = text
		}
		text = ""
	}
	if text == "" && src != "" {
		text = htmlToText(src)
	}
	var bodyHTML, bodyText *string
	if src != "" {
		s := sanitizeHTML(src, func(cid string) string {
			if p, ok := out.CIDs[cid]; ok {
				return fmt.Sprintf("/api/message/%s/part/%d", url.PathEscape(msg.ID), p)
			}
			return ""
		})
		bodyHTML = &s
	}
	if text != "" {
		bodyText = &text
	}
	attachments := make([]attachment, 0, len(out.Attachments))
	for _, a := range out.Attachments {
		if !out.InlineCIDParts[a.Part] {
			attachments = append(attachments, a)
		}
	}
	if attachments == nil {
		attachments = []attachment{}
	}
	return simplifiedMessage{ID: msg.ID, Timestamp: msg.Timestamp, Tags: nonNil(msg.Tags), From: strptr(msg.Headers, "From"), ReplyTo: strptr(msg.Headers, "Reply-To"), To: strptr(msg.Headers, "To"), CC: strptr(msg.Headers, "Cc"), Subject: strptr(msg.Headers, "Subject"), Date: strptr(msg.Headers, "Date"), Attachments: attachments, BodyHTML: bodyHTML, BodyText: bodyText, Unsubscribe: readUnsubscribe(msg.Filenames).view()}
}
func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func flatten(nodes []Node, depth int, out *[]simplifiedMessage) {
	for _, node := range nodes {
		if node.Message != nil {
			m := simplifyMessage(node.Message)
			m.Depth = depth
			*out = append(*out, m)
		}
		flatten(node.Children, depth+1, out)
	}
}
func allMessages(f Forest) []*NMMessage {
	var out []*NMMessage
	var walk func([]Node)
	walk = func(ns []Node) {
		for _, n := range ns {
			if n.Message != nil {
				out = append(out, n.Message)
			}
			walk(n.Children)
		}
	}
	for _, t := range f {
		walk(t)
	}
	return out
}

func findPart(parts []Part, id int) (Part, bool) {
	for _, p := range parts {
		if p.ID == id {
			return p, true
		}
		if q, ok := findPart(childParts(p.Content), id); ok {
			return q, true
		}
		for _, body := range messageBodies(p.Content) {
			if q, ok := findPart(body, id); ok {
				return q, true
			}
		}
	}
	return Part{}, false
}

func newestMessage(f Forest) *NMMessage {
	msgs := allMessages(f)
	if len(msgs) == 0 {
		return nil
	}
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].Timestamp > msgs[j].Timestamp })
	return msgs[0]
}

func renderHTML(root *html.Node) string {
	var b bytes.Buffer
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		_ = html.Render(&b, c)
	}
	return b.String()
}
