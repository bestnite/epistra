package compose

import (
	"bytes"
	"regexp"
	"strings"
	"sync"

	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var (
	uploadIDAttrRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	styleColorRe   = regexp.MustCompile(`^(#[0-9a-f]{3,8}|rgb\([0-9 ,.%]+\)|rgba\([0-9 ,.%]+\)|hsl\([0-9 ,.%deg]+\)|hsla\([0-9 ,.%deg]+\)|[a-z]{3,20})$`)
	styleSizeRe    = regexp.MustCompile(`^[0-9]{1,3}(px|pt|em|rem|%)$`)
	styleWeightRe  = regexp.MustCompile(`^(normal|bold|bolder|lighter|[1-9]00)$`)
	styleFontRe    = regexp.MustCompile(`^(normal|italic|oblique)$`)
	styleDecoRe    = regexp.MustCompile(`^(none|underline|line-through|overline)(\s+(underline|line-through|overline))*$`)
	styleAlignRe   = regexp.MustCompile(`^(left|right|center|justify)$`)
)

var (
	htmlPolicyOnce sync.Once
	htmlPolicy     *bluemonday.Policy
)

// allowedElements is the outgoing/quote HTML allowlist. Anything else is
// stripped (with active/remote containers removed together with their content).
var allowedElements = []string{
	"p", "br", "h1", "h2", "h3", "h4", "h5", "h6",
	"strong", "b", "em", "i", "u", "s", "strike", "del",
	"blockquote", "ul", "ol", "li",
	"a", "table", "thead", "tbody", "tfoot", "tr", "th", "td", "caption", "colgroup", "col",
	"span", "div", "pre", "code", "hr", "sub", "sup", "img",
}

var styledElements = []string{"p", "span", "div", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "ul", "ol", "li", "a", "table", "th", "td", "tr"}

func outgoingPolicy() *bluemonday.Policy {
	htmlPolicyOnce.Do(func() {
		p := bluemonday.NewPolicy()
		p.RequireParseableURLs(true)
		p.AllowRelativeURLs(false)
		p.AllowURLSchemes("http", "https", "mailto")
		p.AllowElements(allowedElements...)
		p.AllowAttrs("href").OnElements("a")
		p.AllowAttrs("alt").OnElements("img")
		p.AllowAttrs("data-upload-id").Matching(uploadIDAttrRe).OnElements("img")
		p.AllowAttrs("colspan", "rowspan").Matching(regexp.MustCompile(`^[1-9][0-9]?$`)).OnElements("td", "th")
		for _, el := range styledElements {
			p.AllowStyles("color", "background-color").MatchingHandler(func(v string) bool { return styleColorRe.MatchString(v) }).OnElements(el)
			p.AllowStyles("font-size").MatchingHandler(func(v string) bool { return styleSizeRe.MatchString(v) }).OnElements(el)
			p.AllowStyles("font-weight").MatchingHandler(func(v string) bool { return styleWeightRe.MatchString(v) }).OnElements(el)
			p.AllowStyles("font-style").MatchingHandler(func(v string) bool { return styleFontRe.MatchString(v) }).OnElements(el)
			p.AllowStyles("text-decoration").MatchingHandler(func(v string) bool { return styleDecoRe.MatchString(v) }).OnElements(el)
			p.AllowStyles("text-align").MatchingHandler(func(v string) bool { return styleAlignRe.MatchString(v) }).OnElements(el)
		}
		// Remove active or remote-loading containers together with their content.
		p.SkipElementsContent("script", "style", "noscript", "template", "svg", "math", "iframe", "object", "embed", "form", "button", "select", "textarea", "head", "title", "meta", "link", "base", "audio", "video", "source", "canvas")
		htmlPolicy = p
	})
	return htmlPolicy
}

// sanitizeRichHTML applies the strict server-side allowlist. Scripts, styles,
// forms, remote resources, event handlers and arbitrary CSS are removed; only
// safe formatting, links with http/https/mailto destinations, tables, lists
// and img tags carrying alt + data-upload-id survive.
func sanitizeRichHTML(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	out := outgoingPolicy().Sanitize(raw)
	return strings.TrimSpace(out)
}

// parseHTMLFragment parses an HTML fragment under a div context.
func parseHTMLFragment(fragment string) (*html.Node, error) {
	root := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(strings.NewReader(fragment), root)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		root.AppendChild(n)
	}
	return root, nil
}

func renderNodeChildren(n *html.Node) (string, error) {
	var buf bytes.Buffer
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&buf, c); err != nil {
			return "", err
		}
	}
	return buf.String(), nil
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Key == key {
			return true
		}
	}
	return false
}

func setAttr(n *html.Node, key, val string) {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: val})
}

func removeAttr(n *html.Node, key string) {
	out := n.Attr[:0]
	for _, a := range n.Attr {
		if a.Key != key {
			out = append(out, a)
		}
	}
	n.Attr = out
}

func walkHTML(n *html.Node, fn func(*html.Node)) {
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkHTML(c, fn)
	}
}

// htmlUploadIDs extracts distinct data-upload-id values from img elements in
// document order.
func htmlUploadIDs(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	root, err := parseHTMLFragment(raw)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	walkHTML(root, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "img" {
			return
		}
		id := strings.TrimSpace(getAttr(n, "data-upload-id"))
		if id == "" || seen[id] || !uploadIDAttrRe.MatchString(id) {
			return
		}
		seen[id] = true
		out = append(out, id)
	})
	return out
}

// replaceNodeWithText replaces n with a text node (or removes it when text is
// empty).
func replaceNodeWithText(n *html.Node, text string) {
	parent := n.Parent
	if parent == nil {
		return
	}
	if text != "" {
		parent.InsertBefore(&html.Node{Type: html.TextNode, Data: text}, n)
	}
	parent.RemoveChild(n)
}

// prependInlineText inserts text before n's first child.
func prependInlineText(n *html.Node, text string) {
	if text == "" {
		return
	}
	first := n.FirstChild
	t := &html.Node{Type: html.TextNode, Data: text}
	if first != nil {
		n.InsertBefore(t, first)
	} else {
		n.AppendChild(t)
	}
}
