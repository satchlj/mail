package mailapi

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// buildMarkdownExport renders messages oldest-first as one Markdown document.
func buildMarkdownExport(msgs []*NMMessage, thread bool) string {
	var b strings.Builder
	b.WriteString("# " + mdEscapeInline(singleLine(exportSubject(msgs))) + "\n\n")
	for i, msg := range msgs {
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		h := msg.Headers
		b.WriteString("## " + mdEscapeInline(singleLine(senderLabel(h["From"]))) + "\n\n")
		var meta []string
		for _, f := range []struct{ label, value string }{{"From", h["From"]}, {"To", h["To"]}, {"Cc", h["Cc"]}, {"Date", exportDate(msg.Timestamp)}} {
			if v := strings.TrimSpace(singleLine(f.value)); v != "" {
				meta = append(meta, "**"+f.label+":** "+mdEscapeInline(v))
			}
		}
		b.WriteString(strings.Join(meta, "  \n") + "\n\n")
		text, src, col := exportSources(msg)
		if atts := visibleAttachments(col); len(atts) > 0 {
			b.WriteString("**Attachments:**\n\n")
			for _, a := range atts {
				line := "- " + mdEscapeInline(singleLine(a.Filename))
				if a.Size != nil {
					line += " (" + humanSize(*a.Size) + ")"
				}
				b.WriteString(line + "\n")
			}
			b.WriteString("\n")
		}
		var body string
		switch {
		case strings.TrimSpace(text) != "":
			if thread {
				text = trimTextQuote(text)
			}
			body = textToMarkdown(text)
		case src != "":
			root := parseBodyFragment(sanitizeHTML(src, nil))
			if thread {
				trimTrailingHTMLQuote(root)
			}
			body = htmlToMarkdown(root)
		}
		if body != "" {
			b.WriteString(body + "\n")
		}
	}
	return normalizeMarkdown(b.String()) + "\n"
}

func singleLine(s string) string { return strings.Join(strings.Fields(s), " ") }

var mdInlineSpecial = strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`, "#", `\#`, "|", `\|`)

// mdEscapeInline escapes a header value or label completely.
func mdEscapeInline(s string) string { return mdInlineSpecial.Replace(s) }

var mdTextSpecial = strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "<", `\<`)

// mdEscapeText escapes body text from HTML, leaving bare URLs intact so
// Markdown renderers still autolink them.
func mdEscapeText(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range textURL.FindAllStringIndex(s, -1) {
		b.WriteString(mdTextSpecial.Replace(s[last:m[0]]))
		b.WriteString(s[m[0]:m[1]])
		last = m[1]
	}
	b.WriteString(mdTextSpecial.Replace(s[last:]))
	return b.String()
}

var (
	setextLine  = regexp.MustCompile(`^\s*(?:=+|-+)\s*$`)
	headingLine = regexp.MustCompile(`^\s{0,3}#`)
)

// textToMarkdown keeps a plain-text body's lines as they were: hard line
// breaks, and escapes for the few line shapes Markdown would reinterpret.
func textToMarkdown(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(strings.Trim(text, "\n"), "\n")
	for i, l := range lines {
		l = strings.TrimRight(l, " \t")
		if setextLine.MatchString(l) || headingLine.MatchString(l) {
			l = `\` + strings.TrimLeft(l, " ")
		}
		lines[i] = l
	}
	for i := range lines {
		if lines[i] != "" && i+1 < len(lines) && lines[i+1] != "" {
			lines[i] += "  "
		}
	}
	return strings.Join(lines, "\n")
}

var (
	blankRuns = regexp.MustCompile(`\n{3,}`)
	// blockStart is a line that begins its own block, which a hard break
	// before it would only clutter.
	blockStart = regexp.MustCompile(`^(?:[-*+] |\d+\. |#{1,6} |\x60\x60\x60|\| |---$)`)
)

func normalizeMarkdown(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		trimmed := strings.TrimRight(l, " \t")
		if trimmed == "" {
			lines[i] = ""
			continue
		}
		hard := strings.HasSuffix(l, "  ")
		next := ""
		if i+1 < len(lines) {
			next = strings.TrimSpace(lines[i+1])
		}
		if hard && next != "" && !blockStart.MatchString(next) {
			trimmed += "  "
		}
		lines[i] = trimmed
	}
	return strings.Trim(blankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"), "\n")
}

// ---- HTML to Markdown ----

// mdWriter streams Markdown with a stack of line prefixes ("> " for quotes,
// indentation for list items) and pending block breaks: 1 is a line break,
// 2 a blank line between blocks.
type mdWriter struct {
	out          strings.Builder
	prefixes     []string
	markers      []string // first-line replacement per prefix level ("- ", "1. ")
	atLineStart  bool
	pendingSpace bool
	pendingBreak int
	empty        bool
	// fresh is set by push: nothing has been written inside the new prefix
	// yet, so a block break owes no separator line ("> " then a <p>).
	fresh bool
}

func newMDWriter() *mdWriter { return &mdWriter{atLineStart: true, empty: true} }

func (w *mdWriter) block(n int) {
	if n > w.pendingBreak {
		w.pendingBreak = n
	}
	w.pendingSpace = false
}

func (w *mdWriter) continuation() string { return strings.Join(w.prefixes, "") }

func (w *mdWriter) takePrefix() string {
	var b strings.Builder
	for i, p := range w.prefixes {
		if w.markers[i] != "" {
			b.WriteString(w.markers[i])
			w.markers[i] = ""
		} else {
			b.WriteString(p)
		}
	}
	return b.String()
}

func (w *mdWriter) flushBreak() {
	if w.pendingBreak == 0 {
		return
	}
	if !w.empty {
		if !w.atLineStart {
			if w.pendingBreak == 1 {
				w.out.WriteString("  ")
			}
			w.out.WriteByte('\n')
			w.atLineStart = true
		}
		if w.pendingBreak >= 2 && !w.fresh {
			w.out.WriteString(strings.TrimRight(w.continuation(), " ") + "\n")
		}
	}
	w.pendingBreak = 0
}

func (w *mdWriter) push(prefix, marker string) {
	w.flushBreak()
	w.prefixes = append(w.prefixes, prefix)
	w.markers = append(w.markers, marker)
	w.fresh = true
}

func (w *mdWriter) pop() {
	w.prefixes = w.prefixes[:len(w.prefixes)-1]
	w.markers = w.markers[:len(w.markers)-1]
}

// text writes one line's worth of escaped, whitespace-collapsed inline text.
func (w *mdWriter) text(s string) {
	if s == "" {
		return
	}
	core := strings.Trim(s, " ")
	if core == "" {
		w.pendingSpace = !w.atLineStart
		return
	}
	if s[0] == ' ' {
		w.pendingSpace = true
	}
	w.flushBreak()
	if w.atLineStart {
		w.out.WriteString(w.takePrefix())
		w.atLineStart = false
	} else if w.pendingSpace {
		w.out.WriteByte(' ')
	}
	w.out.WriteString(core)
	w.empty, w.fresh = false, false
	w.pendingSpace = s[len(s)-1] == ' '
}

// inline writes inline Markdown in which "\n" marks a hard line break.
func (w *mdWriter) inline(s string) {
	for i, piece := range strings.Split(s, "\n") {
		if i > 0 {
			w.hardBreak()
		}
		w.text(piece)
	}
}

func (w *mdWriter) hardBreak() {
	switch {
	case w.empty:
	case w.atLineStart || w.pendingBreak > 0:
		w.block(2) // <br><br>, or Gmail's <div><br></div>: a paragraph gap
	default:
		w.out.WriteString("  \n")
		w.atLineStart = true
		w.pendingSpace = false
	}
}

// rawLines writes preformatted lines (code fences, tables) verbatim.
func (w *mdWriter) rawLines(lines []string) {
	w.flushBreak()
	if !w.atLineStart {
		w.out.WriteByte('\n')
		w.atLineStart = true
	}
	for _, l := range lines {
		prefix := w.takePrefix()
		if l == "" {
			prefix = strings.TrimRight(prefix, " ")
		}
		w.out.WriteString(prefix + l + "\n")
	}
	w.empty, w.fresh = false, false
	w.pendingSpace = false
}

var mdBlockTags = map[string]bool{
	"p": true, "div": true, "section": true, "article": true, "header": true, "footer": true, "main": true,
	"aside": true, "nav": true, "center": true, "address": true, "figure": true, "figcaption": true,
	"form": true, "fieldset": true, "details": true, "summary": true, "dl": true, "dt": true, "dd": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "ul": true, "ol": true,
	"li": true, "blockquote": true, "pre": true, "hr": true, "table": true, "thead": true, "tbody": true,
	"tfoot": true, "tr": true, "td": true, "th": true, "caption": true,
}

var mdSkipTags = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "meta": true, "link": true,
	"template": true, "noscript": true, "input": true, "button": true, "select": true, "textarea": true,
}

type mdConverter struct {
	w         *mdWriter
	listDepth int
}

func htmlToMarkdown(root *html.Node) string {
	c := &mdConverter{w: newMDWriter()}
	c.children(root)
	return normalizeMarkdown(c.w.out.String())
}

func (c *mdConverter) children(n *html.Node) {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.node(ch)
	}
}

func (c *mdConverter) node(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		c.w.inline(mdEscapeText(collapseSpace(n.Data)))
	case html.ElementNode:
		c.element(n)
	case html.DocumentNode:
		c.children(n)
	}
}

func (c *mdConverter) element(n *html.Node) {
	tag := n.Data
	switch {
	case mdSkipTags[tag]:
		return
	case tag == "br":
		c.w.hardBreak()
	case tag == "hr":
		c.w.block(2)
		c.w.rawLines([]string{"---"})
		c.w.block(2)
	case len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6':
		text := strings.TrimSpace(singleLine(strings.ReplaceAll(c.inlineString(n), "\n", " ")))
		c.w.block(2)
		if text != "" {
			c.w.text(strings.Repeat("#", int(tag[1]-'0')) + " " + text)
		}
		c.w.block(2)
	case tag == "p":
		c.w.block(2)
		c.children(n)
		c.w.block(2)
	case tag == "ul" || tag == "ol":
		c.list(n, tag == "ol")
	case tag == "li": // stray, outside a list
		c.w.block(1)
		c.w.push("  ", "- ")
		c.children(n)
		c.w.pop()
		c.w.block(1)
	case tag == "blockquote":
		c.w.block(2)
		c.w.push("> ", "")
		c.children(n)
		c.w.pop()
		c.w.block(2)
	case tag == "pre":
		c.pre(n)
	case tag == "table":
		c.table(n)
	case mdBlockTags[tag]:
		c.w.block(1)
		c.children(n)
		c.w.block(1)
	default:
		if !hasBlockDescendant(n) {
			c.w.inline(c.inlineNode(n))
			return
		}
		// An inline element wrapped around blocks (a linked banner, say):
		// keep the content, and the link target after it.
		c.children(n)
		if tag == "a" {
			if href := strings.TrimSpace(attr(n, "href")); allowedExportLink(href) {
				c.w.inline(" ([link](" + mdDestination(href) + "))")
			}
		}
	}
}

func (c *mdConverter) list(n *html.Node, ordered bool) {
	if c.listDepth > 0 {
		c.w.block(1)
	} else {
		c.w.block(2)
	}
	c.listDepth++
	index := 1
	if ordered {
		if v, err := strconv.Atoi(attr(n, "start")); err == nil && v >= 0 {
			index = v
		}
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type != html.ElementNode || ch.Data != "li" {
			c.node(ch)
			continue
		}
		marker := "- "
		if ordered {
			marker = strconv.Itoa(index) + ". "
			index++
		}
		c.w.block(1)
		c.w.push(strings.Repeat(" ", len(marker)), marker)
		c.children(ch)
		c.w.pop()
	}
	c.listDepth--
	if c.listDepth > 0 {
		c.w.block(1)
	} else {
		c.w.block(2)
	}
}

func (c *mdConverter) pre(n *html.Node) {
	text := strings.ReplaceAll(textContent(n), "\r\n", "\n")
	text = strings.TrimPrefix(text, "\n")
	text = strings.TrimRight(text, "\n ")
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	lines := append([]string{fence}, strings.Split(text, "\n")...)
	c.w.block(2)
	c.w.rawLines(append(lines, fence))
	c.w.block(2)
}

// table renders a small grid of inline cells as a GFM table; anything else
// (the nested layout tables of most HTML mail) is treated as stacked blocks.
func (c *mdConverter) table(n *html.Node) {
	rows := tableRows(n)
	cols := 0
	data := len(rows) >= 2
	for _, row := range rows {
		if len(row) > cols {
			cols = len(row)
		}
		for _, cell := range row {
			if hasBlockDescendant(cell) {
				data = false
			}
		}
	}
	if !data || cols < 2 || cols > 12 {
		c.w.block(1)
		c.children(n)
		c.w.block(1)
		return
	}
	var lines []string
	for i, row := range rows {
		cells := make([]string, cols)
		for j := range cells {
			cells[j] = " "
			if j < len(row) {
				v := strings.TrimSpace(singleLine(strings.ReplaceAll(c.inlineString(row[j]), "\n", " ")))
				if v != "" {
					cells[j] = strings.ReplaceAll(v, "|", `\|`)
				}
			}
		}
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
		if i == 0 {
			lines = append(lines, "|"+strings.Repeat(" --- |", cols))
		}
	}
	c.w.block(2)
	c.w.rawLines(lines)
	c.w.block(2)
}

func tableRows(table *html.Node) [][]*html.Node {
	var rows [][]*html.Node
	var addRow func(*html.Node)
	addRow = func(tr *html.Node) {
		var cells []*html.Node
		for td := tr.FirstChild; td != nil; td = td.NextSibling {
			if td.Type == html.ElementNode && (td.Data == "td" || td.Data == "th") {
				cells = append(cells, td)
			}
		}
		rows = append(rows, cells)
	}
	for ch := table.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type != html.ElementNode {
			continue
		}
		switch ch.Data {
		case "tr":
			addRow(ch)
		case "thead", "tbody", "tfoot":
			for tr := ch.FirstChild; tr != nil; tr = tr.NextSibling {
				if tr.Type == html.ElementNode && tr.Data == "tr" {
					addRow(tr)
				}
			}
		}
	}
	return rows
}

func hasBlockDescendant(n *html.Node) bool {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == html.ElementNode && (mdBlockTags[ch.Data] || hasBlockDescendant(ch)) {
			return true
		}
	}
	return false
}

// inlineString flattens n's children to inline Markdown; "\n" is a hard break.
func (c *mdConverter) inlineString(n *html.Node) string {
	var b strings.Builder
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		b.WriteString(c.inlineNode(ch))
	}
	return b.String()
}

func (c *mdConverter) inlineNode(n *html.Node) string {
	if n.Type == html.TextNode {
		return mdEscapeText(collapseSpace(n.Data))
	}
	if n.Type != html.ElementNode || mdSkipTags[n.Data] {
		return ""
	}
	switch n.Data {
	case "br":
		return "\n"
	case "img":
		return mdImage(n)
	case "strong", "b":
		return wrapEmphasis("**", c.inlineString(n))
	case "em", "i", "cite":
		return wrapEmphasis("*", c.inlineString(n))
	case "del", "s", "strike":
		return wrapEmphasis("~~", c.inlineString(n))
	case "code", "kbd", "samp", "tt":
		return mdCode(collapseSpace(textContent(n)))
	case "a":
		return mdLink(n, c.inlineString(n))
	}
	inner := c.inlineString(n)
	if mdBlockTags[n.Data] {
		return " " + inner + " "
	}
	return inner
}

func wrapEmphasis(marker, s string) string {
	core := strings.Trim(s, " \n")
	if core == "" {
		return s
	}
	lead := s[:strings.Index(s, core)]
	trail := s[strings.Index(s, core)+len(core):]
	return lead + marker + core + marker + trail
}

func mdCode(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

var mdDestinationEscapes = strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "<", "%3C", ">", "%3E")

func mdDestination(href string) string { return mdDestinationEscapes.Replace(href) }

func mdLink(n *html.Node, text string) string {
	href := strings.TrimSpace(attr(n, "href"))
	if href == "" || !allowedExportLink(href) {
		return text
	}
	core := strings.Trim(text, " \n")
	if core == "" {
		if strings.HasPrefix(strings.ToLower(href), "http") {
			return " " + href + " "
		}
		return text
	}
	plain := strings.TrimSpace(collapseSpace(textContent(n)))
	if plain == href || "mailto:"+plain == href || strings.TrimSuffix(plain, "/") == strings.TrimSuffix(href, "/") {
		if strings.HasPrefix(strings.ToLower(href), "mailto:") {
			return mdEscapeText(plain)
		}
		return href
	}
	lead := text[:strings.Index(text, core)]
	trail := text[strings.Index(text, core)+len(core):]
	return lead + "[" + core + "](" + mdDestination(href) + ")" + trail
}

func mdImage(n *html.Node) string {
	src := strings.TrimSpace(attr(n, "src"))
	if src == "" {
		src = strings.TrimSpace(attr(n, "data-remote-src"))
	}
	alt := mdEscapeText(singleLine(attr(n, "alt")))
	lower := strings.ToLower(src)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return fmt.Sprintf("![%s](%s)", alt, mdDestination(src))
	}
	return alt
}

func collapseSpace(s string) string {
	s = strings.ReplaceAll(s, " ", " ")
	var b strings.Builder
	space := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

func textContent(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == html.ElementNode && ch.Data == "br" {
			b.WriteByte('\n')
			continue
		}
		b.WriteString(textContent(ch))
	}
	return b.String()
}
