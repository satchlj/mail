package mailapi

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// isQuoteContainer matches the trailing-quote markers EmailFrame.svelte folds.
func isQuoteContainer(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	switch {
	case n.Data == "div" && (hasClass(n, "gmail_quote_container") || hasClass(n, "gmail_quote") || hasClass(n, "moz-cite-prefix") || hasClass(n, "yahoo_quoted")):
		return true
	case n.Data == "blockquote" && attr(n, "type") == "cite":
		return true
	case attr(n, "id") == "divRplyFwdMsg":
		return true
	}
	return false
}

func hasVisibleText(n *html.Node) bool {
	if n.Type == html.TextNode {
		return strings.TrimSpace(n.Data) != ""
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if hasVisibleText(c) {
			return true
		}
	}
	return false
}

// trimTrailingHTMLQuote removes the trailing quoted history from a sanitized
// body, following EmailFrame.svelte's fold: the last outermost quote marker,
// plus (for Outlook and Thunderbird prefix markers) all its following
// siblings, provided no visible text follows.
func trimTrailingHTMLQuote(root *html.Node) bool {
	var last *html.Node
	var find func(*html.Node)
	find = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if isQuoteContainer(c) {
				last = c // outermost only: never descend into a quote
				continue
			}
			find(c)
		}
	}
	find(root)
	if last == nil {
		return false
	}
	// Thunderbird puts its attribution in a moz-cite-prefix div just before the
	// cited blockquote, which is then the last marker; take the two together.
	if last.Data == "blockquote" {
		prev := last.PrevSibling
		for prev != nil && prev.Type == html.TextNode && strings.TrimSpace(prev.Data) == "" {
			prev = prev.PrevSibling
		}
		if prev != nil && prev.Type == html.ElementNode && hasClass(prev, "moz-cite-prefix") {
			last = prev
		}
	}
	prefixStyle := attr(last, "id") == "divRplyFwdMsg" || hasClass(last, "moz-cite-prefix")
	boundary := last
	if prefixStyle {
		for boundary.NextSibling != nil {
			boundary = boundary.NextSibling
		}
	}
	for n := boundary; n != nil && n != root; n = n.Parent {
		for sib := n.NextSibling; sib != nil; sib = sib.NextSibling {
			if hasVisibleText(sib) {
				return false
			}
		}
	}
	var removed []*html.Node
	for n := last; n != nil; {
		next := n.NextSibling
		if n != last && !prefixStyle {
			break
		}
		removed = append(removed, n)
		n = next
	}
	parent := last.Parent
	for _, n := range removed {
		parent.RemoveChild(n)
	}
	if !hasVisibleText(root) {
		for _, n := range removed {
			parent.AppendChild(n)
		}
		return false
	}
	return true
}

var (
	textQuoteLine   = regexp.MustCompile(`^[\s\p{Zs}]*>`)
	textAttribution = []*regexp.Regexp{
		regexp.MustCompile(`^On\b.*\b(wrote|writes):?\s*$`),
		regexp.MustCompile(`(?i)^-{2,}\s*Original Message\s*-{2,}$`),
		regexp.MustCompile(`(?i)^(From|Sent|To|Cc|Subject|Date|Reply-To):\s?`),
	}
)

func isAttributionLine(line string) bool {
	t := strings.TrimSpace(line)
	for _, re := range textAttribution {
		if re.MatchString(t) {
			return true
		}
	}
	return false
}

func isSubstantiveLine(line string) bool {
	return strings.TrimSpace(line) != "" && !textQuoteLine.MatchString(line) && !isAttributionLine(line) &&
		line != "-- " && strings.TrimSpace(line) != "--"
}

// splitTrailingQuote ports web/src/lib/quote.ts: the fresh top-posted part of
// a plain-text body, or ok=false when there is no clean trailing quote.
func splitTrailingQuote(text string) (main string, ok bool) {
	lines := strings.Split(text, "\n")
	first := -1
	for i, l := range lines {
		if textQuoteLine.MatchString(l) {
			first = i
			break
		}
	}
	if first < 0 {
		return "", false
	}
	for _, l := range lines[first+1:] {
		if isSubstantiveLine(l) {
			return "", false
		}
	}
	foldStart, probe := first, first-1
	for probe >= 0 && strings.TrimSpace(lines[probe]) == "" {
		probe--
	}
	if probe >= 0 && isAttributionLine(lines[probe]) {
		for probe >= 0 && isAttributionLine(lines[probe]) {
			probe--
		}
		foldStart = probe + 1
	}
	hasMain := false
	for _, l := range lines[:foldStart] {
		if isSubstantiveLine(l) {
			hasMain = true
			break
		}
	}
	if !hasMain {
		return "", false
	}
	end := foldStart
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[:end], "\n"), true
}

func trimTextQuote(text string) string {
	if main, ok := splitTrailingQuote(text); ok {
		return main
	}
	return text
}
