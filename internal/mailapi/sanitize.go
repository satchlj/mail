package mailapi

import (
	"regexp"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/net/html"
)

var (
	cssComment     = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	cssFetch       = regexp.MustCompile(`(?i)(?:url|(?:-webkit-)?image-set|expression)\s*\([^)]*\)`)
	cssUnsafe      = regexp.MustCompile(`(?i)(?:@import|(?:url|(?:-webkit-)?image-set|expression)\s*\()`)
	markerClasses  = map[string]bool{"gmail_quote_container": true, "gmail_quote": true, "moz-cite-prefix": true, "yahoo_quoted": true}
	emailSanitizer = buildSanitizerPolicy()
)

func buildSanitizerPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.AllowAttrs("style", "width", "height", "align", "valign", "bgcolor", "border", "cellpadding", "cellspacing", "class", "id").Globally()
	p.AllowAttrs("type").OnElements("blockquote")
	p.AllowAttrs("src", "alt", "title").OnElements("img")
	p.AllowURLSchemes("http", "https", "mailto", "cid")
	return p
}

func sanitizeInlineStyle(val string) (string, bool) {
	if strings.Contains(val, "\\") {
		return "", false
	}
	// Strip CSS comments first so tricks like u/**/rl(...) or @im/**/port
	// cannot sneak past function detection.
	cleaned := cssComment.ReplaceAllString(val, "")
	if strings.Contains(cleaned, "\\") {
		return "", false
	}
	cleaned = cssFetch.ReplaceAllString(cleaned, "")
	if cssUnsafe.MatchString(cleaned) {
		return "", false
	}
	return cleaned, true
}

func sanitizeHTML(src string, cidURL func(string) string) string {
	cleaned := emailSanitizer.Sanitize(src)
	doc, err := html.Parse(strings.NewReader(cleaned))
	if err != nil {
		return cleaned
	}
	wrapper := &html.Node{Type: html.ElementNode, Data: "div"}
	var body *html.Node
	var findBody func(*html.Node)
	findBody = func(n *html.Node) {
		if body != nil {
			return
		}
		if n.Type == html.ElementNode && n.Data == "body" {
			body = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			findBody(c)
		}
	}
	findBody(doc)
	if body == nil {
		return cleaned
	}
	for body.FirstChild != nil {
		child := body.FirstChild
		body.RemoveChild(child)
		wrapper.AppendChild(child)
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			attrs := n.Attr[:0]
			hasHref := false
			for _, a := range n.Attr {
				switch a.Key {
				case "class":
					kept := []string{}
					for _, c := range strings.Fields(a.Val) {
						if markerClasses[c] {
							kept = append(kept, c)
						}
					}
					if len(kept) > 0 {
						a.Val = strings.Join(kept, " ")
						attrs = append(attrs, a)
					}
				case "id":
					if a.Val == "divRplyFwdMsg" {
						attrs = append(attrs, a)
					}
				case "type":
					if n.Data == "blockquote" && a.Val == "cite" {
						attrs = append(attrs, a)
					}
				case "style":
					if cleanStyle, ok := sanitizeInlineStyle(a.Val); ok {
						a.Val = cleanStyle
						attrs = append(attrs, a)
					}
				case "href":
					hasHref = true
					attrs = append(attrs, a)
				case "rel":
					// nh3's link_rel replaces sender-controlled relationship tokens.
				case "src":
					if n.Data != "img" {
						attrs = append(attrs, a)
						break
					}
					v := strings.TrimSpace(a.Val)
					if strings.HasPrefix(strings.ToLower(v), "cid:") && cidURL != nil {
						if u := cidURL(v[4:]); u != "" {
							attrs = append(attrs, html.Attribute{Key: "src", Val: u})
						} else {
							attrs = append(attrs, html.Attribute{Key: "data-missing-cid", Val: "1"})
						}
					} else {
						attrs = append(attrs, html.Attribute{Key: "data-remote-src", Val: v})
					}
				default:
					attrs = append(attrs, a)
				}
			}
			if n.Data == "a" && hasHref {
				attrs = append(attrs, html.Attribute{Key: "rel", Val: "noopener noreferrer"})
			}
			n.Attr = attrs
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(wrapper)
	return renderHTML(wrapper)
}
