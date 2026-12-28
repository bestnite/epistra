package notifications

import (
	stdhtml "html"
	"net/url"
	"strings"
	"unicode"

	xhtml "golang.org/x/net/html"
)

// Tags whose entire subtree is dropped before Telegram rendering. This keeps
// scripts, styles, forms, embedded media, SVG/MathML and other active or
// layout-only constructs out of the summary entirely.
var telegramDropTags = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "meta": true,
	"link": true, "base": true, "iframe": true, "frame": true, "frameset": true,
	"object": true, "embed": true, "applet": true, "svg": true, "math": true,
	"template": true, "noscript": true, "noembed": true, "noframes": true,
	"xmp": true, "plaintext": true, "form": true, "input": true, "button": true,
	"select": true, "option": true, "optgroup": true, "textarea": true,
	"video": true, "audio": true, "source": true, "track": true, "canvas": true,
	"map": true, "area": true, "param": true, "keygen": true, "dialog": true,
	"portal": true, "fencedframe": true, "bgsound": true, "marquee": true,
	"menuitem": true, "slot": true, "img": true, "picture": true,
}

// Telegram-supported inline tags and their canonical output names.
var telegramInlineTags = map[string]string{
	"b": "b", "strong": "b",
	"i": "i", "em": "i",
	"u": "u", "ins": "u",
	"s": "s", "strike": "s", "del": "s",
	"code": "code",
}

// Block-level tags that only create line boundaries in a Telegram summary.
var telegramBlockTags = map[string]bool{
	"p": true, "div": true, "h1": true, "h2": true, "h3": true, "h4": true,
	"h5": true, "h6": true, "ul": true, "ol": true, "dl": true, "dt": true,
	"dd": true, "table": true, "thead": true, "tbody": true, "tfoot": true,
	"tr": true, "section": true, "article": true, "header": true, "footer": true,
	"main": true, "aside": true, "nav": true, "figure": true, "figcaption": true,
	"address": true, "center": true,
}

type telegramHTMLWriter struct {
	b                strings.Builder
	limit            int
	runes            int
	truncated        bool
	hasText          bool
	pendingSpace     bool
	trailingNewlines int
	preDepth         int
	anchorDepth      int
	stack            []string // closing tags for currently open Telegram markup
}

// reserveRoom keeps one rune free for the ellipsis appended when output is
// truncated, so the returned fragment never exceeds the configured bound.
func (w *telegramHTMLWriter) reserveRoom(n int) bool {
	if w.limit <= 0 || w.runes+n > w.limit-1 {
		w.truncated = true
		return false
	}
	return true
}

func (w *telegramHTMLWriter) emitRune(r rune) bool {
	if !w.reserveRoom(1) {
		return false
	}
	switch r {
	case '&':
		w.b.WriteString("&amp;")
	case '<':
		w.b.WriteString("&lt;")
	case '>':
		w.b.WriteString("&gt;")
	default:
		w.b.WriteRune(r)
	}
	w.runes++
	w.hasText = true
	w.trailingNewlines = 0
	return true
}

func (w *telegramHTMLWriter) emitNewline() bool {
	if !w.reserveRoom(1) {
		return false
	}
	w.b.WriteByte('\n')
	w.runes++
	w.trailingNewlines++
	return true
}

// lineBreak separates blocks with a single newline, collapsing consecutive
// boundaries and never emitting leading or trailing blank lines.
func (w *telegramHTMLWriter) lineBreak() {
	if w.truncated {
		return
	}
	w.pendingSpace = false
	if !w.hasText || w.trailingNewlines > 0 {
		return
	}
	w.emitNewline()
}

func (w *telegramHTMLWriter) text(s string) {
	if w.truncated {
		return
	}
	if w.preDepth > 0 {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
		for _, r := range s {
			if r == '\t' {
				r = ' '
			}
			if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
				continue
			}
			if r == '\n' {
				w.pendingSpace = false
				if !w.emitNewline() {
					return
				}
				continue
			}
			if !w.emitRune(r) {
				return
			}
		}
		return
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r == '\u2028' || r == '\u2029' {
			if w.hasText {
				w.pendingSpace = true
			}
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if w.pendingSpace {
			if w.hasText && w.trailingNewlines == 0 {
				if !w.emitRune(' ') {
					return
				}
			}
			w.pendingSpace = false
		}
		if !w.emitRune(r) {
			return
		}
	}
}

func (w *telegramHTMLWriter) bullet() {
	if w.truncated {
		return
	}
	w.pendingSpace = false
	if w.hasText && w.trailingNewlines == 0 {
		if !w.emitNewline() {
			return
		}
	}
	if !w.reserveRoom(2) {
		return
	}
	w.b.WriteString("• ")
	w.runes += 2
	w.hasText = true
	w.trailingNewlines = 0
}

func (w *telegramHTMLWriter) flushSpace() {
	if !w.pendingSpace {
		return
	}
	if w.hasText && w.trailingNewlines == 0 {
		if !w.emitRune(' ') {
			w.pendingSpace = false
			return
		}
	}
	w.pendingSpace = false
}

func (w *telegramHTMLWriter) openTag(closeTag string, open string) {
	if w.truncated {
		return
	}
	w.flushSpace()
	if w.truncated {
		return
	}
	w.b.WriteString(open)
	w.stack = append(w.stack, closeTag)
}

// closeTag closes the most recently opened Telegram tag if it is still open.
func (w *telegramHTMLWriter) closeTag(tag string) {
	if w.truncated || len(w.stack) == 0 {
		return
	}
	last := w.stack[len(w.stack)-1]
	if last != "</"+tag+">" {
		return
	}
	w.stack = w.stack[:len(w.stack)-1]
	w.b.WriteString(last)
}

func (w *telegramHTMLWriter) finish() string {
	out := strings.TrimRight(w.b.String(), "\n ")
	if w.truncated {
		out += "…"
	}
	// Close any markup left open by truncation or malformed input.
	for i := len(w.stack) - 1; i >= 0; i-- {
		out += w.stack[i]
	}
	return out
}

func telegramAttr(n *xhtml.Node, name string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val, true
		}
	}
	return "", false
}

// cleanTelegramHref accepts only absolute http/https links without credentials
// or control characters.
func cleanTelegramHref(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 2000 {
		return "", false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", false
		}
	}
	u, err := url.Parse(s)
	if err != nil || u == nil || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return s, true
	}
	return "", false
}

const (
	maxTelegramHTMLInputBytes = 256 << 10
	maxTelegramHTMLTokens     = 50000
	maxTelegramHTMLDepth      = 128
)

// boundTelegramHTML truncates raw mail HTML before parsing so a large or
// tag-dense body cannot build an unbounded DOM for a short notification.
func boundTelegramHTML(raw string) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) > maxTelegramHTMLInputBytes {
		raw = raw[:maxTelegramHTMLInputBytes]
	}
	z := xhtml.NewTokenizer(strings.NewReader(raw))
	consumed := 0
	tokens := 0
	for {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			return raw
		}
		rawTok := z.Raw()
		if tokens >= maxTelegramHTMLTokens || consumed+len(rawTok) > maxTelegramHTMLInputBytes {
			return raw[:consumed]
		}
		tokens++
		consumed += len(rawTok)
	}
}

func (w *telegramHTMLWriter) children(n *xhtml.Node, depth int) {
	if depth > maxTelegramHTMLDepth {
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if w.truncated {
			return
		}
		w.node(c, depth)
	}
}

func (w *telegramHTMLWriter) node(n *xhtml.Node, depth int) {
	if w.truncated || n == nil || depth > maxTelegramHTMLDepth {
		return
	}
	switch n.Type {
	case xhtml.TextNode:
		w.text(n.Data)
		return
	case xhtml.DocumentNode:
		w.children(n, depth)
		return
	case xhtml.ElementNode:
	default:
		return
	}
	tag := strings.ToLower(n.Data)
	if telegramDropTags[tag] {
		return
	}
	if out, ok := telegramInlineTags[tag]; ok {
		if w.truncated {
			return
		}
		w.openTag("</"+out+">", "<"+out+">")
		w.children(n, depth+1)
		if w.truncated {
			return
		}
		w.closeTag(out)
		return
	}
	switch tag {
	case "br":
		w.lineBreak()
	case "hr":
		w.lineBreak()
	case "li":
		w.bullet()
		w.children(n, depth+1)
		w.lineBreak()
	case "td", "th":
		w.children(n, depth+1)
		w.pendingSpace = w.hasText
	case "blockquote", "pre":
		w.lineBreak()
		if w.truncated {
			return
		}
		w.openTag("</"+tag+">", "<"+tag+">")
		if tag == "pre" {
			w.preDepth++
		}
		w.children(n, depth+1)
		if tag == "pre" {
			w.preDepth--
		}
		if w.truncated {
			return
		}
		w.closeTag(tag)
		w.lineBreak()
	case "a":
		href, ok := telegramAttr(n, "href")
		clean, valid := cleanTelegramHref(href)
		if !ok || !valid || w.anchorDepth > 0 {
			w.children(n, depth+1)
			return
		}
		if w.truncated {
			return
		}
		w.anchorDepth++
		w.openTag("</a>", `<a href="`+stdhtml.EscapeString(clean)+`">`)
		w.children(n, depth+1)
		w.anchorDepth--
		if w.truncated {
			return
		}
		w.closeTag("a")
	default:
		if telegramBlockTags[tag] {
			w.lineBreak()
			w.children(n, depth+1)
			w.lineBreak()
			return
		}
		// Unknown inline/structural elements keep their readable children.
		w.children(n, depth+1)
	}
}

func findTelegramBody(doc *xhtml.Node) *xhtml.Node {
	var body *xhtml.Node
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if body != nil || n == nil {
			return
		}
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "body") {
			body = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if body == nil {
		return doc
	}
	return body
}

// sanitizeTelegramHTML rebuilds a bounded summary fragment from arbitrary mail
// HTML. Only a small whitelist of Telegram-supported tags survives; all text
// and attribute values are escaped by the writer, block tags become line
// breaks and every other attribute or element is dropped.
func sanitizeTelegramHTML(raw string, maxRunes int) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = maxTelegramBodyExcerptRunes
	}
	raw = boundTelegramHTML(raw)
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	doc, err := xhtml.Parse(strings.NewReader(raw))
	if err != nil {
		return ""
	}
	w := &telegramHTMLWriter{limit: maxRunes}
	w.children(findTelegramBody(doc), 0)
	return w.finish()
}
