package mailapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	htmlstd "html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

const (
	exportImageMaxBytes  = 5 << 20
	exportImageMaxCount  = 150
	exportImageParallel  = 8
	exportImageFetchTime = 12 * time.Second
	exportImageRedirects = 5
	exportUserAgent      = "Mozilla/5.0 (compatible; unified-mail export)"
)

type exportArticle struct {
	msg         *NMMessage
	body        *html.Node // sanitized HTML body, or nil for a text body
	text        string
	attachments []attachment
}

// imageBudget caps how many images (inline and remote) one export embeds.
type imageBudget struct {
	mu   sync.Mutex
	left int
}

func (b *imageBudget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left <= 0 {
		return false
	}
	b.left--
	return true
}

var imageMediaType = regexp.MustCompile(`^image/[a-z0-9][a-z0-9.+-]*$`)

// embeddableImageType returns the media type to put in a data: URI, or "" if
// the bytes are not an image by either their declared type or their content.
func embeddableImageType(declared string, data []byte) string {
	base, _, err := mime.ParseMediaType(declared)
	if err != nil {
		base = strings.TrimSpace(strings.Split(declared, ";")[0])
	}
	base = strings.ToLower(base)
	if imageMediaType.MatchString(base) {
		return base
	}
	sniffed, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	if imageMediaType.MatchString(sniffed) {
		return sniffed
	}
	return ""
}

func dataURI(mediaType string, data []byte) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// cidDataURIs resolves cid: references to data: URIs from the message's own
// parts, so the export needs no /api/message/<id>/part/<n> URL.
func (s *Server) cidDataURIs(ctx context.Context, msg *NMMessage, col collected, budget *imageBudget) func(string) string {
	cache := map[string]string{}
	return func(cid string) string {
		if v, ok := cache[cid]; ok {
			return v
		}
		v := ""
		if partID, ok := col.CIDs[cid]; ok && budget.take() {
			data, err := reindexOnMissing(ctx, s, func() ([]byte, error) { return s.Notmuch.GetPart(ctx, msg.ID, partID) })
			if err == nil && len(data) > 0 && len(data) <= exportImageMaxBytes {
				declared := ""
				if p, found := findPart(msg.Body, partID); found {
					declared = p.ContentType
				}
				if mt := embeddableImageType(declared, data); mt != "" {
					v = dataURI(mt, data)
				}
			}
		}
		cache[cid] = v
		return v
	}
}

func (s *Server) exportArticles(ctx context.Context, msgs []*NMMessage, thread bool) []exportArticle {
	budget := &imageBudget{left: exportImageMaxCount}
	articles := make([]exportArticle, 0, len(msgs))
	for _, msg := range msgs {
		text, src, col := exportSources(msg)
		a := exportArticle{msg: msg, attachments: visibleAttachments(col)}
		if src != "" {
			a.body = parseBodyFragment(sanitizeHTML(src, s.cidDataURIs(ctx, msg, col, budget)))
			if thread {
				trimTrailingHTMLQuote(a.body)
			}
		} else {
			a.text = text
			if thread {
				a.text = trimTextQuote(text)
			}
		}
		articles = append(articles, a)
	}
	s.inlineExportImages(ctx, articles, budget)
	return articles
}

// inlineExportImages finishes every HTML body for a standalone document: cid
// images are already data: URIs, remote images are fetched server-side and
// embedded, and anything that cannot be embedded becomes its alt text.
func (s *Server) inlineExportImages(ctx context.Context, articles []exportArticle, budget *imageBudget) {
	remote := map[string][]*html.Node{}
	var order []string
	var drop []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type != html.ElementNode {
			return
		}
		for _, key := range []string{"srcset", "background", "poster", "lowsrc", "dynsrc", "action", "formaction", "xlink:href"} {
			removeAttrs(n, key)
		}
		if n.Data == "a" {
			if href := strings.TrimSpace(attr(n, "href")); href != "" && !allowedExportLink(href) {
				removeAttrs(n, "href", "rel")
			}
		}
		if src := attr(n, "src"); src != "" && !strings.HasPrefix(src, "data:") {
			removeAttrs(n, "src")
		}
		if n.Data != "img" {
			return
		}
		if strings.HasPrefix(attr(n, "src"), "data:") {
			return
		}
		target := strings.TrimSpace(attr(n, "data-remote-src"))
		if u, err := url.Parse(target); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			if _, seen := remote[target]; !seen {
				order = append(order, target)
			}
			remote[target] = append(remote[target], n)
			return
		}
		drop = append(drop, n)
	}
	for _, a := range articles {
		if a.body != nil {
			walk(a.body)
		}
	}
	var wanted []string
	for _, u := range order {
		if budget.take() {
			wanted = append(wanted, u)
		} else {
			drop = append(drop, remote[u]...)
		}
	}
	fetched := s.fetchExportImages(ctx, wanted)
	for _, u := range wanted {
		for _, n := range remote[u] {
			if d, ok := fetched[u]; ok {
				removeAttrs(n, "data-remote-src")
				setAttr(n, "src", d)
			} else {
				drop = append(drop, n)
			}
		}
	}
	for _, n := range drop {
		replaceWithAlt(n)
	}
	var clean func(*html.Node)
	clean = func(n *html.Node) {
		if n.Type == html.ElementNode {
			removeAttrs(n, "data-remote-src", "data-missing-cid")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			clean(c)
		}
	}
	for _, a := range articles {
		if a.body != nil {
			clean(a.body)
		}
	}
}

func allowedExportLink(href string) bool {
	u, err := url.Parse(href)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.Host != ""
	case "mailto", "tel":
		return true
	}
	return false
}

func replaceWithAlt(n *html.Node) {
	if n.Parent == nil {
		return
	}
	if alt := strings.TrimSpace(attr(n, "alt")); alt != "" {
		n.Parent.InsertBefore(&html.Node{Type: html.TextNode, Data: alt}, n)
	}
	n.Parent.RemoveChild(n)
}

func (s *Server) exportImageClient() *http.Client {
	return newPublicClient(publicClientConfig{
		Timeout:       exportImageFetchTime,
		Control:       s.exportDialControl,
		KeepAlives:    true,
		CheckRedirect: checkExportImageRedirect,
	})
}

func checkExportImageRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > exportImageRedirects {
		return fmt.Errorf("more than %d redirects", exportImageRedirects)
	}
	if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
		return fmt.Errorf("redirect to %s URL refused", req.URL.Scheme)
	}
	return nil
}

// fetchExportImages downloads remote images through the guarded public client.
func (s *Server) fetchExportImages(ctx context.Context, urls []string) map[string]string {
	out := map[string]string{}
	if len(urls) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, exportImageFetchTime)
	defer cancel()
	client := s.exportImageClient()
	defer client.CloseIdleConnections()
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, exportImageParallel)
	for _, u := range urls {
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			if d, err := fetchExportImage(ctx, client, u); err == nil {
				mu.Lock()
				out[u] = d
				mu.Unlock()
			}
		}(u)
	}
	wg.Wait()
	return out
}

func fetchExportImage(ctx context.Context, client *http.Client, target string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", exportUserAgent)
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/svg+xml,image/*;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("image answered %s", resp.Status)
	}
	declared := resp.Header.Get("Content-Type")
	base, _, _ := mime.ParseMediaType(declared)
	if base != "" && !strings.HasPrefix(strings.ToLower(base), "image/") && base != "application/octet-stream" {
		return "", fmt.Errorf("not an image: %s", base)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, exportImageMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > exportImageMaxBytes {
		return "", errors.New("image too large")
	}
	if len(data) == 0 {
		return "", errors.New("empty image")
	}
	mt := embeddableImageType(declared, data)
	if mt == "" {
		return "", errors.New("not an image")
	}
	return dataURI(mt, data), nil
}

var textURL = regexp.MustCompile(`https?://[^\s<>"]+`)

// textBodyHTML escapes a plain-text body, linking bare URLs.
func textBodyHTML(text string) string {
	var b strings.Builder
	last := 0
	for _, m := range textURL.FindAllStringIndex(text, -1) {
		u := strings.TrimRight(text[m[0]:m[1]], ".,;:!?)]}'")
		end := m[0] + len(u)
		b.WriteString(htmlstd.EscapeString(text[last:m[0]]))
		esc := htmlstd.EscapeString(u)
		b.WriteString(`<a href="` + esc + `">` + esc + `</a>`)
		last = end
	}
	b.WriteString(htmlstd.EscapeString(text[last:]))
	return b.String()
}

const exportCSS = `:root{color-scheme:light}
*{box-sizing:border-box}
html{-webkit-text-size-adjust:100%;text-size-adjust:100%}
body{margin:0;background:#fff;color:#161616;font:16px/1.6 "IBM Plex Serif",Georgia,serif}
main{max-width:760px;margin:0 auto;padding:40px 24px 64px}
a{color:#161616}
.doc-title{font:600 1.65rem/1.25 "IBM Plex Sans",system-ui,sans-serif;letter-spacing:-.01em;margin:0 0 4px;overflow-wrap:anywhere}
.doc-sub{font:.82rem/1.4 "IBM Plex Sans",system-ui,sans-serif;color:#6f6f6f;margin:0 0 28px}
article{border-top:1px solid #d6d6d6;padding:22px 0 10px}
.meta{font:.8rem/1.45 "IBM Plex Sans",system-ui,sans-serif;color:#525252;margin:0 0 18px;break-after:avoid;page-break-after:avoid;break-inside:avoid}
.meta .from{font-size:.95rem;color:#161616;font-weight:600;margin:0 0 4px;overflow-wrap:anywhere}
.meta table{border-collapse:collapse}
.meta th{text-align:left;font-weight:500;color:#8d8d8d;padding:0 12px 1px 0;vertical-align:top;white-space:nowrap}
.meta td{padding:0 0 1px;overflow-wrap:anywhere}
.attachments{font:.8rem/1.45 "IBM Plex Sans",system-ui,sans-serif;color:#525252;margin:0 0 18px;padding:8px 12px;border:1px solid #e0e0e0;border-radius:4px;list-style:none;break-inside:avoid}
.attachments .label{font-weight:600;color:#161616;margin-bottom:2px}
.attachments li{overflow-wrap:anywhere}
.attachments .size{color:#8d8d8d}
.body{overflow-wrap:break-word;word-wrap:break-word}
.body img{max-width:100%!important;height:auto!important}
.body table{max-width:100%}
.body pre{white-space:pre-wrap;overflow-wrap:anywhere}
.body blockquote{margin:0 0 0 .6em;padding-left:.8em;border-left:2px solid #c6c6c6;color:#393939}
.text-body{white-space:pre-wrap;overflow-wrap:anywhere}
@page{margin:16mm 15mm}
@media print{
body{font-size:11pt}
main{max-width:none;margin:0;padding:0}
article{break-inside:auto;page-break-inside:auto}
.doc-title,.meta{break-after:avoid;page-break-after:avoid}
img{break-inside:avoid}
}
`

func (s *Server) buildHTMLExport(ctx context.Context, msgs []*NMMessage, thread bool) string {
	articles := s.exportArticles(ctx, msgs, thread)
	subject := exportSubject(msgs)
	var b strings.Builder
	esc := htmlstd.EscapeString
	b.WriteString("<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n")
	b.WriteString(`<meta name="viewport" content="width=device-width, initial-scale=1">` + "\n")
	b.WriteString(`<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:; style-src 'unsafe-inline'; font-src data:">` + "\n")
	b.WriteString(`<meta name="referrer" content="no-referrer">` + "\n")
	b.WriteString("<title>" + esc(subject) + "</title>\n<style>\n" + exportCSS + "</style>\n</head>\n<body>\n<main>\n")
	b.WriteString(`<h1 class="doc-title">` + esc(subject) + "</h1>\n")
	if thread {
		sub := fmt.Sprintf("%d messages", len(msgs))
		if len(msgs) == 1 {
			sub = "1 message"
		}
		b.WriteString(`<p class="doc-sub">` + sub + "</p>\n")
	} else {
		b.WriteString(`<p class="doc-sub"></p>` + "\n")
	}
	for _, a := range articles {
		h := a.msg.Headers
		b.WriteString("<article>\n<header class=\"meta\">\n")
		b.WriteString(`<div class="from">` + esc(senderLabel(h["From"])))
		b.WriteString("</div>\n<table>\n")
		row := func(label, value string) {
			if strings.TrimSpace(value) != "" {
				b.WriteString("<tr><th>" + label + "</th><td>" + esc(value) + "</td></tr>\n")
			}
		}
		row("From", h["From"])
		row("To", h["To"])
		row("Cc", h["Cc"])
		row("Date", exportDate(a.msg.Timestamp))
		b.WriteString("</table>\n</header>\n")
		if len(a.attachments) > 0 {
			b.WriteString(`<ul class="attachments"><li class="label">Attachments</li>` + "\n")
			for _, att := range a.attachments {
				b.WriteString("<li>" + esc(att.Filename))
				if att.Size != nil {
					b.WriteString(` <span class="size">(` + humanSize(*att.Size) + `)</span>`)
				}
				b.WriteString("</li>\n")
			}
			b.WriteString("</ul>\n")
		}
		if a.body != nil {
			b.WriteString(`<div class="body">` + renderHTML(a.body) + "</div>\n")
		} else {
			b.WriteString(`<div class="body text-body" style="white-space:pre-wrap">` + textBodyHTML(a.text) + "</div>\n")
		}
		b.WriteString("</article>\n")
	}
	b.WriteString("</main>\n</body>\n</html>\n")
	return b.String()
}
