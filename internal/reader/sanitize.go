package reader

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/image/webp"
	"golang.org/x/net/html"

	"mail/internal/domain"
	"mail/internal/mimeparse"
)

// sanitizeLimits bounds inline image decoding.
type sanitizeLimits struct {
	MaxInlineImageBytes  int64
	MaxInlineImagePixels int
	MaxInlineTotalBytes  int64
	MaxRemoteImages      int
	MaxLinks             int
}

// rawRemoteImage is one remote image extracted during sanitization. URL and
// Origin never enter the HTML; the policy engine decides whether URL may be
// exposed in the JSON viewer.
type rawRemoteImage struct {
	ID       int
	URL      string
	Origin   string
	Host     string
	HTTPS    bool
	UserInfo bool
	Quoted   bool
	Alt      string
}

type sanitizedMessage struct {
	HTML            string
	SimplifiedHTML  string
	PlainFromHTML   string
	Links           []Link
	Images          []rawRemoteImage
	BodyHintLinkIDs []int
}

// HTML elements whose entire subtree is always removed. This neutralizes
// scripts, frames, forms, media, external CSS/meta/preload hints, SVG/MathML
// and other active or remote-fetching constructs before anything is emitted.
var dropSubtreeTags = map[string]bool{
	"script": true, "style": true, "iframe": true, "frame": true, "frameset": true,
	"object": true, "embed": true, "applet": true, "svg": true, "math": true,
	"template": true, "noscript": true, "noembed": true, "noframes": true, "xmp": true,
	"plaintext": true, "form": true, "input": true, "button": true, "select": true,
	"option": true, "optgroup": true, "textarea": true, "title": true, "meta": true,
	"link": true, "base": true, "video": true, "audio": true, "source": true,
	"track": true, "canvas": true, "map": true, "area": true, "param": true,
	"keygen": true, "dialog": true, "portal": true, "fencedframe": true,
	"bgsound": true, "marquee": true, "menuitem": true, "slot": true,
}

var fullAllowedTags = map[string]bool{
	"div": true, "p": true, "br": true, "hr": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "li": true, "dl": true, "dt": true, "dd": true,
	"blockquote": true, "pre": true, "code": true, "kbd": true, "samp": true, "var": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true, "tr": true,
	"th": true, "td": true, "caption": true, "colgroup": true, "col": true,
	"b": true, "strong": true, "i": true, "em": true, "u": true, "s": true,
	"strike": true, "del": true, "ins": true, "sub": true, "sup": true,
	"small": true, "big": true, "span": true, "abbr": true, "cite": true, "q": true, "wbr": true,
	"center": true, "font": true,
}

var simplifiedKeepTags = map[string]bool{
	"div": true, "p": true, "br": true, "hr": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "li": true, "dl": true, "dt": true, "dd": true,
	"blockquote": true, "pre": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true, "tr": true,
	"th": true, "td": true, "caption": true,
	"b": true, "strong": true, "i": true, "em": true, "u": true, "s": true,
	"strike": true, "del": true, "ins": true, "sub": true, "sup": true,
}

var voidTags = map[string]bool{
	"br": true, "hr": true, "col": true, "wbr": true,
}

const (
	// HTML parsing and rendering budgets. A tag-dense or deeply nested body
	// within the raw-message cap must not allocate an unbounded DOM or cause
	// quadratic rendering and deep recursion.
	maxHTMLInputBytes   = 8 << 20
	maxHTMLTokens       = 250000
	maxHTMLNestingDepth = 256
	maxHTMLRenderDepth  = 128
	maxHTMLRenderNodes  = 250000
)

// boundHTMLSource truncates source at the first token that would exceed the
// input byte, token or nesting budgets. The truncated prefix is still valid
// input for html.Parse.
func boundHTMLSource(source string) string {
	if len(source) == 0 {
		return ""
	}
	if len(source) > maxHTMLInputBytes {
		source = source[:maxHTMLInputBytes]
	}
	z := html.NewTokenizer(strings.NewReader(source))
	consumed := 0
	tokens := 0
	depth := 0
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return source
		}
		raw := z.Raw()
		if tokens >= maxHTMLTokens || consumed+len(raw) > maxHTMLInputBytes {
			return source[:consumed]
		}
		if tt == html.StartTagToken || tt == html.EndTagToken || tt == html.SelfClosingTagToken {
			tok := z.Token()
			tag := strings.ToLower(tok.Data)
			if tt == html.StartTagToken && !voidTags[tag] {
				depth++
				if depth > maxHTMLNestingDepth {
					return source[:consumed]
				}
			} else if tt == html.EndTagToken {
				if depth > 0 {
					depth--
				}
			}
		}
		tokens++
		consumed += len(raw)
	}
}

var simplifiedBlockTags = map[string]bool{
	"div": true, "p": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "li": true, "dl": true, "dt": true, "dd": true,
	"blockquote": true, "table": true, "thead": true, "tbody": true, "tfoot": true,
	"tr": true, "th": true, "td": true, "caption": true,
}

// sanitizeHTML walks the parsed HTML once for the full view (collecting links,
// remote image placeholders and visible text markers) and once for the
// simplified view. It never performs I/O beyond reading this message's own
// MIME parts for cid: images.
func sanitizeHTML(parsed *mimeparse.Parsed, raw []byte, limits sanitizeLimits) *sanitizedMessage {
	out := &sanitizedMessage{Links: []Link{}, Images: []rawRemoteImage{}}
	if parsed == nil {
		return out
	}
	source := parsed.HTML
	if strings.TrimSpace(source) == "" {
		// A text/plain-only message still has readable HTML views. Build them
		// from escaped literal text; markup in the text is never interpreted.
		source = plainTextToHTML(parsed.Text)
	}
	if strings.TrimSpace(source) == "" {
		return out
	}
	source = boundHTMLSource(source)
	if strings.TrimSpace(source) == "" {
		return out
	}
	doc, err := html.Parse(strings.NewReader(source))
	if err != nil {
		return out
	}
	root := findBody(doc)
	if root == nil {
		root = doc
	}

	w := &htmlWalker{
		parsed:     parsed,
		raw:        raw,
		limits:     limits,
		collecting: true,
		cidCache:   map[string]string{},
	}
	fullHTML := w.renderChildren(root, false, false)
	if bodyAttrs := bodyWrapperAttrs(root); bodyAttrs != "" {
		fullHTML = "<div" + bodyAttrs + ">" + fullHTML + "</div>"
	}
	out.HTML = fullHTML
	out.Links = w.links
	out.Images = w.images
	out.PlainFromHTML = htmlToText(out.HTML)
	out.BodyHintLinkIDs = detectBodyHints(w.markers.String(), out.Links)

	// Simplified view reuses the anchor numbering order. Images are dropped.
	w.collecting = false
	w.simplified = true
	w.nextLinkID = 0
	w.nextImageID = 0
	w.markers.Reset()
	out.SimplifiedHTML = w.renderChildren(root, true, false)
	if out.SimplifiedHTML == out.HTML {
		// Keep the two fields independent even when identical.
		out.SimplifiedHTML = string([]byte(out.SimplifiedHTML))
	}
	return out
}

// plainTextToHTML converts plain text literally into escaped paragraphs, using
// <br> for single line breaks.
func plainTextToHTML(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if strings.TrimSpace(text) == "" {
		return ""
	}
	var b strings.Builder
	lines := strings.Split(text, "\n")
	paragraph := make([]string, 0, len(lines))
	flush := func() {
		if len(paragraph) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("<p>")
		for i, line := range paragraph {
			if i > 0 {
				b.WriteString("<br>")
			}
			b.WriteString(html.EscapeString(line))
		}
		b.WriteString("</p>")
		paragraph = paragraph[:0]
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		paragraph = append(paragraph, line)
	}
	flush()
	return b.String()
}

func findBody(doc *html.Node) *html.Node {
	if doc == nil {
		return nil
	}
	if doc.Type == html.ElementNode && strings.EqualFold(doc.Data, "body") {
		return doc
	}
	for c := doc.FirstChild; c != nil; c = c.NextSibling {
		if b := findBody(c); b != nil {
			return b
		}
	}
	return nil
}

type htmlWalker struct {
	parsed     *mimeparse.Parsed
	raw        []byte
	limits     sanitizeLimits
	collecting bool
	simplified bool

	links       []Link
	images      []rawRemoteImage
	nextLinkID  int
	nextImageID int
	inlineTotal int64
	depth       int
	nodes       int
	markers     strings.Builder
	cidCache    map[string]string
}

func (w *htmlWalker) renderChildren(n *html.Node, simp bool, quoted bool) string {
	if n == nil || w.depth >= maxHTMLRenderDepth {
		return ""
	}
	w.depth++
	defer func() { w.depth-- }()
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(w.renderNode(c, simp, quoted))
	}
	return b.String()
}

func (w *htmlWalker) renderNode(n *html.Node, simp bool, quoted bool) string {
	if n == nil {
		return ""
	}
	w.nodes++
	if w.nodes > maxHTMLRenderNodes {
		return ""
	}
	switch n.Type {
	case html.TextNode:
		if !simp && !quoted && w.collecting {
			w.markers.WriteString(n.Data)
		}
		if simp && simplifiedSpacerText(n.Data) {
			return ""
		}
		return html.EscapeString(n.Data)
	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		if dropSubtreeTags[tag] {
			return ""
		}
		if simp && simplifiedHiddenNode(n) {
			// The simplified view drops inline styles, so elements hidden only
			// by display:none/visibility:hidden would become visible. Keep
			// link numbering aligned with the full view by consuming the IDs
			// of anchors inside the hidden subtree.
			w.consumeSimplifiedLinkIDs(n)
			return ""
		}
		if tag == "img" {
			return w.renderImg(n, simp, quoted)
		}
		if tag == "a" {
			return w.renderAnchor(n, simp, quoted)
		}
		if tag == "picture" {
			// Unwrap picture so its inner img still becomes a neutralized
			// placeholder; source elements are dropped.
			return w.renderChildren(n, simp, quoted)
		}
		if !fullAllowedTags[tag] {
			return w.renderChildren(n, simp, quoted)
		}
		inner := w.renderChildren(n, simp, quoted || tag == "blockquote")
		if simp && !simplifiedKeepTags[tag] {
			return inner
		}
		attrs := structuralAttrs(n, tag)
		if !simp {
			attrs = presentationalAttrs(n, tag)
		}
		if voidTags[tag] {
			return "<" + tag + attrs + ">"
		}
		if simp {
			if simplifiedBlockTags[tag] {
				inner = tidySimplifiedBlock(inner)
			}
			if !simplifiedHasContent(inner) {
				return ""
			}
		}
		return "<" + tag + attrs + ">" + inner + "</" + tag + ">"
	default:
		// Comments, doctypes and other nodes are dropped.
		return ""
	}
}

func (w *htmlWalker) renderAnchor(n *html.Node, simp bool, quoted bool) string {
	rawHref, hasHref := attrValue(n, "href")
	var id int
	var info parsedURLInfo
	valid := false
	if hasHref {
		if pi, ok := parseURLInfo(rawHref, true); ok {
			info = pi
			valid = true
		}
	}
	if valid && w.limits.MaxLinks > 0 && w.nextLinkID >= w.limits.MaxLinks {
		valid = false
	}
	if valid {
		w.nextLinkID++
		id = w.nextLinkID
		if !simp && w.collecting {
			text := collapseText(extractNodeText(n, 300))
			displayHost := extractDisplayHost(text)
			hostMismatch := displayHost != "" && info.Host != "" && !strings.EqualFold(displayHost, info.Host)
			numeric := info.Host != "" && isNumericHost(info.Host)
			suspicious := hostMismatch || numeric || info.UserInfo
			w.links = append(w.links, Link{
				ID:           id,
				Href:         info.Clean,
				Text:         text,
				DisplayHost:  displayHost,
				ActualHost:   info.Host,
				HostMismatch: hostMismatch,
				NumericHost:  numeric,
				Suspicious:   suspicious,
				Scheme:       info.Scheme,
			})
		}
	}
	if !simp && !quoted && w.collecting && valid {
		w.markers.WriteString("\x00" + strconv.Itoa(id) + "\x00")
	}
	inner := w.renderChildren(n, simp, quoted)
	if simp && !simplifiedHasContent(inner) {
		return ""
	}
	if !valid {
		return inner
	}
	attrs := ""
	if !simp {
		attrs = presentationalAttrs(n, "a")
	}
	return `<a data-mail-link-id="` + strconv.Itoa(id) + `"` + attrs + `>` + inner + `</a>`
}

// consumeSimplifiedLinkIDs advances the simplified link counter over a subtree
// skipped by the simplified renderer, mirroring renderAnchor's validity check
// so remaining link placeholders keep the numbering assigned by the full view.
func (w *htmlWalker) consumeSimplifiedLinkIDs(n *html.Node) {
	var walk func(*html.Node, int)
	walk = func(x *html.Node, depth int) {
		if x == nil || depth > maxHTMLRenderDepth {
			return
		}
		if x.Type == html.ElementNode {
			tag := strings.ToLower(x.Data)
			if dropSubtreeTags[tag] || tag == "img" {
				return
			}
			if tag == "a" {
				if rawHref, ok := attrValue(x, "href"); ok {
					if _, valid := parseURLInfo(rawHref, true); valid &&
						(w.limits.MaxLinks <= 0 || w.nextLinkID < w.limits.MaxLinks) {
						w.nextLinkID++
					}
				}
			}
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c, depth+1)
		}
	}
	walk(n, 0)
}

// simplifiedHiddenNode reports whether a node is explicitly hidden in the
// original markup. The simplified view strips inline styles and attributes, so
// these nodes must be discarded instead of becoming visible content.
func simplifiedHiddenNode(n *html.Node) bool {
	if _, ok := attrValue(n, "hidden"); ok {
		return true
	}
	if v, ok := attrValue(n, "aria-hidden"); ok && strings.EqualFold(strings.TrimSpace(v), "true") {
		return true
	}
	if v, ok := attrValue(n, "style"); ok && styleHidesElement(v) {
		return true
	}
	return false
}

// simplifiedSpacerText reports whether a text node contains only invisible
// spacing characters (NBSP, zero-width and other format characters) that
// layout-oriented emails use to reserve blank space. Plain ASCII whitespace is
// left alone so word separation between inline elements is preserved.
func simplifiedSpacerText(s string) bool {
	hasSpacer := false
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '\f':
			continue
		}
		if unicode.IsSpace(r) || r == 0x034f || unicode.Is(unicode.Cf, r) ||
			r == 0x115f || r == 0x1160 || r == 0x3164 || r == 0xffa0 {
			hasSpacer = true
			continue
		}
		return false
	}
	return hasSpacer
}

func simplifiedVisibleRune(r rune) bool {
	if unicode.IsSpace(r) || r == 0x034f || unicode.Is(unicode.Cf, r) ||
		r == 0x115f || r == 0x1160 || r == 0x3164 || r == 0xffa0 {
		return false
	}
	return true
}

// simplifiedHasContent reports whether rendered simplified HTML carries
// visible text or a horizontal rule. Empty containers, spacer-only cells and
// image-only wrappers produce no readable content and are removed.
func simplifiedHasContent(fragment string) bool {
	for i := 0; i < len(fragment); {
		if fragment[i] == '<' {
			end := strings.IndexByte(fragment[i:], '>')
			if end < 0 {
				break
			}
			tag := fragment[i+1 : i+end]
			if strings.HasPrefix(tag, "hr") {
				return true
			}
			i += end + 1
			continue
		}
		end := strings.IndexByte(fragment[i:], '<')
		if end < 0 {
			end = len(fragment) - i
		}
		for _, r := range html.UnescapeString(fragment[i : i+end]) {
			if simplifiedVisibleRune(r) {
				return true
			}
		}
		i += end
	}
	return false
}

var simplifiedBRRunRe = regexp.MustCompile(`(?:<br>\s*){2,}`)

// tidySimplifiedBlock collapses runs of line breaks and trims leading and
// trailing breaks inside block containers so unstyled layout gaps do not turn
// into blank lines.
func tidySimplifiedBlock(inner string) string {
	inner = simplifiedBRRunRe.ReplaceAllString(inner, "<br>")
	inner = strings.TrimSpace(inner)
	for strings.HasPrefix(inner, "<br>") {
		inner = strings.TrimSpace(strings.TrimPrefix(inner, "<br>"))
	}
	for strings.HasSuffix(inner, "<br>") {
		inner = strings.TrimSpace(strings.TrimSuffix(inner, "<br>"))
	}
	return inner
}

func (w *htmlWalker) renderImg(n *html.Node, simp bool, quoted bool) string {
	if simp {
		return ""
	}
	altRaw, _ := attrValue(n, "alt")
	alt := cleanLabel(altRaw, 500)

	src, _ := attrValue(n, "src")
	src = stripControlAndTrim(src)
	extra := ""
	if !simp {
		extra = presentationalAttrs(n, "img")
	}
	if len(src) >= 4 && strings.EqualFold(src[:4], "cid:") {
		cid := strings.TrimSpace(src[4:])
		if cid != "" {
			// Only this message's own MIME parts can satisfy a cid: URL.
			if dataURI, ok := w.resolveCID(cid); ok {
				if w.limits.MaxInlineTotalBytes > 0 && w.inlineTotal+int64(len(dataURI)) > w.limits.MaxInlineTotalBytes {
					ok = false
				}
				if ok {
					w.inlineTotal += int64(len(dataURI))
					return `<img src="` + dataURI + `" alt="` + html.EscapeString(alt) + `"` + extra + `>`
				}
			}
		}
		// Missing or invalid cid: image stays missing; keep its alt text only.
		if alt != "" {
			return html.EscapeString(alt)
		}
		return ""
	}

	remoteURL := cleanRemoteImageURL(src)
	if remoteURL == "" {
		if srcset, ok := attrValue(n, "srcset"); ok {
			remoteURL = firstRemoteFromSrcset(srcset)
		}
	}
	if remoteURL == "" {
		return ""
	}
	info, ok := parseURLInfo(remoteURL, false)
	if !ok || (info.Scheme != "http" && info.Scheme != "https") {
		return ""
	}
	if w.limits.MaxRemoteImages > 0 && w.nextImageID >= w.limits.MaxRemoteImages {
		return html.EscapeString(alt)
	}
	w.nextImageID++
	id := w.nextImageID
	if w.collecting {
		w.images = append(w.images, rawRemoteImage{
			ID:       id,
			URL:      info.Clean,
			Origin:   info.Origin,
			Host:     info.Host,
			HTTPS:    info.Scheme == "https",
			UserInfo: info.UserInfo,
			Quoted:   quoted,
			Alt:      alt,
		})
	}
	return `<img data-mail-image-id="` + strconv.Itoa(id) + `" alt="` + html.EscapeString(alt) + `"` + extra + `>`
}

func (w *htmlWalker) resolveCID(rawCID string) (string, bool) {
	cid := stripControlAndTrim(rawCID)
	cid = strings.TrimPrefix(cid, "<")
	cid = strings.TrimSuffix(cid, ">")
	if u, err := url.PathUnescape(cid); err == nil {
		cid = u
	}
	cid = strings.TrimSpace(cid)
	if cid == "" {
		return "", false
	}
	key := strings.ToLower(cid)
	if v, ok := w.cidCache[key]; ok {
		return v, v != ""
	}
	// Mark as invalid first to bound repeated work.
	w.cidCache[key] = ""
	for _, part := range w.parsed.Parts {
		if part.ContentID == "" || !strings.EqualFold(part.ContentID, cid) {
			continue
		}
		declared := canonicalRasterType(part.ContentType)
		if declared == "" {
			return "", false
		}
		data, ct, _, _, err := mimeparse.PartBytes(w.raw, part.PartID)
		if err != nil {
			continue
		}
		if w.limits.MaxInlineImageBytes > 0 && int64(len(data)) > w.limits.MaxInlineImageBytes {
			continue
		}
		detected, ok := validateRasterImage(data, w.limits.MaxInlineImagePixels)
		if !ok || detected != canonicalRasterType(ct) || detected != declared {
			continue
		}
		mimeType := mimeForFormat(detected)
		if mimeType == "" {
			continue
		}
		uri := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
		w.cidCache[key] = uri
		return uri, true
	}
	return "", false
}

func structuralAttrs(n *html.Node, tag string) string {
	var b strings.Builder
	addNum := func(name string, min, max int) {
		v, ok := attrValue(n, name)
		if !ok {
			return
		}
		num, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || num < min || num > max {
			return
		}
		b.WriteString(" " + name + `="` + strconv.Itoa(num) + `"`)
	}
	switch tag {
	case "td", "th":
		addNum("colspan", 1, 1000)
		addNum("rowspan", 0, 1000)
	case "ol":
		addNum("start", -1000000, 1000000)
	}
	return b.String()
}

var (
	dimensionAttrRe = regexp.MustCompile(`^(?:[0-9]{1,4}(?:\.[0-9]+)?)(?:px|%)?$`)
	colorAttrRe     = regexp.MustCompile(`^(?:#[0-9a-fA-F]{3}|#[0-9a-fA-F]{6}|[0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[A-Za-z]{1,20})$`)
	fontFaceAttrRe  = regexp.MustCompile(`^[A-Za-z0-9 ,"'._-]{1,200}$`)
	langAttrRe      = regexp.MustCompile(`^[A-Za-z]{1,8}(?:-[A-Za-z0-9]{1,8})*$`)
)

// presentationalAttrs serializes the safe visual attributes of an element in
// the full HTML view. Script, event, identity and URL-bearing attributes are
// never copied; styles are passed through sanitizeStyle. Simplified view keeps
// only structural attributes.
func presentationalAttrs(n *html.Node, tag string) string {
	var b strings.Builder
	b.WriteString(structuralAttrs(n, tag))
	addEnum := func(name string, allowed ...string) {
		v, ok := attrValue(n, name)
		if !ok {
			return
		}
		v = strings.ToLower(strings.TrimSpace(v))
		for _, a := range allowed {
			if v == a {
				b.WriteString(" " + name + `="` + html.EscapeString(v) + `"`)
				return
			}
		}
	}
	addNum := func(name string, min, max int) {
		v, ok := attrValue(n, name)
		if !ok {
			return
		}
		num, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || num < min || num > max {
			return
		}
		b.WriteString(" " + name + `="` + strconv.Itoa(num) + `"`)
	}
	addDimension := func(name string) {
		v, ok := attrValue(n, name)
		if !ok {
			return
		}
		v = strings.TrimSpace(v)
		if !dimensionAttrRe.MatchString(v) {
			return
		}
		limit := 4096.0
		number := v
		if strings.HasSuffix(v, "%") {
			limit = 100
			number = strings.TrimSuffix(v, "%")
		} else {
			number = strings.TrimSuffix(v, "px")
		}
		var parsed float64
		if _, err := fmt.Sscanf(number, "%f", &parsed); err != nil || parsed < 0 || parsed > limit {
			return
		}
		b.WriteString(" " + name + `="` + html.EscapeString(v) + `"`)
	}
	addColor := func(name string) {
		v, ok := attrValue(n, name)
		if !ok {
			return
		}
		v = strings.TrimSpace(v)
		if colorAttrRe.MatchString(v) {
			b.WriteString(" " + name + `="` + html.EscapeString(v) + `"`)
		}
	}
	addText := func(name string, max int) {
		v, ok := attrValue(n, name)
		if !ok {
			return
		}
		if v = cleanLabel(v, max); v != "" {
			b.WriteString(" " + name + `="` + html.EscapeString(v) + `"`)
		}
	}

	if v, ok := attrValue(n, "style"); ok {
		if clean := sanitizeStyle(v); clean != "" {
			b.WriteString(` style="` + html.EscapeString(clean) + `"`)
		}
	}
	addEnum("align", "left", "right", "center", "justify", "top", "middle", "bottom", "baseline")
	addEnum("valign", "top", "middle", "bottom", "baseline")
	addEnum("dir", "ltr", "rtl", "auto")
	addEnum("clear", "left", "right", "all", "none")
	if v, ok := attrValue(n, "lang"); ok {
		v = strings.TrimSpace(v)
		if langAttrRe.MatchString(v) {
			b.WriteString(` lang="` + html.EscapeString(v) + `"`)
		}
	}
	addText("title", 500)

	switch tag {
	case "table":
		addDimension("width")
		addDimension("height")
		addColor("bgcolor")
		addNum("border", 0, 20)
		addNum("cellpadding", 0, 100)
		addNum("cellspacing", 0, 100)
	case "tr", "td", "th":
		addDimension("width")
		addDimension("height")
		addColor("bgcolor")
		if _, ok := attrValue(n, "nowrap"); ok {
			b.WriteString(` nowrap`)
		}
	case "img":
		addDimension("width")
		addDimension("height")
		addNum("border", 0, 20)
		addNum("hspace", 0, 100)
		addNum("vspace", 0, 100)
	case "hr":
		addDimension("width")
		addNum("size", 0, 100)
		addColor("color")
		if _, ok := attrValue(n, "noshade"); ok {
			b.WriteString(` noshade`)
		}
	case "font":
		addColor("color")
		if v, ok := attrValue(n, "face"); ok {
			v = strings.TrimSpace(v)
			if fontFaceAttrRe.MatchString(v) {
				b.WriteString(` face="` + html.EscapeString(v) + `"`)
			}
		}
		addEnum("size", "1", "2", "3", "4", "5", "6", "7", "+1", "+2", "+3", "+4", "+5", "+6", "+7", "-1", "-2", "-3", "-4", "-5", "-6", "-7")
	}
	return b.String()
}

// bodyWrapperAttrs translates body presentation attributes onto a wrapper div
// because the client constructs its own body element. bgcolor is converted to
// an inline background-color declaration, matching browser presentation hints.
func bodyWrapperAttrs(body *html.Node) string {
	if body == nil {
		return ""
	}
	var b strings.Builder
	style := ""
	if v, ok := attrValue(body, "style"); ok {
		style = sanitizeStyle(v)
	}
	if v, ok := attrValue(body, "bgcolor"); ok {
		v = strings.TrimSpace(v)
		if colorAttrRe.MatchString(v) {
			if style != "" {
				style += " "
			}
			style += "background-color: " + v + ";"
		}
	}
	if style != "" {
		b.WriteString(` style="` + html.EscapeString(style) + `"`)
	}
	if v, ok := attrValue(body, "dir"); ok {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "ltr" || v == "rtl" || v == "auto" {
			b.WriteString(` dir="` + v + `"`)
		}
	}
	if v, ok := attrValue(body, "lang"); ok {
		v = strings.TrimSpace(v)
		if langAttrRe.MatchString(v) {
			b.WriteString(` lang="` + html.EscapeString(v) + `"`)
		}
	}
	return b.String()
}

// canonicalRasterType maps only safe raster image media types to the decoder
// format name they must match.
func canonicalRasterType(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch ct {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpeg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		return ""
	}
}

func mimeForFormat(format string) string {
	switch format {
	case "png":
		return "image/png"
	case "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	}
	return ""
}

// validateRasterImage verifies that data decodes as one of the allowed raster
// formats within pixel limits. It never decodes pixel data beyond the header.
func validateRasterImage(data []byte, maxPixels int) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		// image.DecodeConfig may fail for WebP on older registrations; try
		// the explicit WebP config decoder.
		if c, werr := webp.DecodeConfig(bytes.NewReader(data)); werr == nil {
			cfg, format, err = c, "webp", nil
		}
	}
	if err != nil {
		return "", false
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 8192 || cfg.Height > 8192 {
		return "", false
	}
	if maxPixels > 0 && int64(cfg.Width)*int64(cfg.Height) > int64(maxPixels) {
		return "", false
	}
	switch format {
	case "png", "jpeg", "gif", "webp":
		return format, true
	default:
		return "", false
	}
}

// parsedURLInfo is a cleaned, validated external URL.
type parsedURLInfo struct {
	Clean    string
	Scheme   string
	Host     string
	Port     string
	Origin   string
	Numeric  bool
	UserInfo bool
}

// parseURLInfo accepts only http, https and (optionally) mailto URLs. It
// removes control characters before parsing (as browsers do) and rejects
// malformed hosts/ports.
func parseURLInfo(raw string, allowMailto bool) (parsedURLInfo, bool) {
	s := stripControlAndTrim(raw)
	if s == "" || len(s) > 4096 {
		return parsedURLInfo{}, false
	}
	if strings.ContainsAny(s, "\\") {
		return parsedURLInfo{}, false
	}
	if strings.HasPrefix(s, "//") {
		s = "https:" + s
	}
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return parsedURLInfo{}, false
	}
	scheme := strings.ToLower(s[:colon])
	for _, r := range scheme {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '+' && r != '-' && r != '.' {
			return parsedURLInfo{}, false
		}
	}
	switch scheme {
	case "mailto":
		if !allowMailto {
			return parsedURLInfo{}, false
		}
		rest := s[colon+1:]
		if rest == "" || strings.ContainsAny(rest, " \t\r\n") {
			return parsedURLInfo{}, false
		}
		return parsedURLInfo{Clean: s, Scheme: "mailto"}, true
	case "http", "https":
		u, err := url.Parse(s)
		if err != nil || u.Opaque != "" || u.Host == "" {
			return parsedURLInfo{}, false
		}
		host := u.Hostname()
		if host == "" {
			return parsedURLInfo{}, false
		}
		port := u.Port()
		if port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return parsedURLInfo{}, false
			}
			port = strconv.Itoa(n)
		}
		if strings.Contains(host, ":") {
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return parsedURLInfo{}, false
			}
			host = strings.ToLower(ip.String())
		} else if ip, err := netip.ParseAddr(host); err == nil {
			host = strings.ToLower(ip.String())
		} else {
			norm, err := domain.NormalizeDomain(host)
			if err != nil {
				return parsedURLInfo{}, false
			}
			host = norm
		}
		origin := formatOrigin(scheme, host, port)
		return parsedURLInfo{
			Clean:    s,
			Scheme:   scheme,
			Host:     host,
			Port:     port,
			Origin:   origin,
			Numeric:  isNumericHost(host),
			UserInfo: u.User != nil,
		}, true
	default:
		return parsedURLInfo{}, false
	}
}

func formatOrigin(scheme, host, port string) string {
	h := host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port == "" {
		return scheme + "://" + h
	}
	return scheme + "://" + h + ":" + port
}

func cleanRemoteImageURL(raw string) string {
	s := stripControlAndTrim(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") && !strings.HasPrefix(s, "//") {
		return ""
	}
	info, ok := parseURLInfo(s, false)
	if !ok || (info.Scheme != "http" && info.Scheme != "https") {
		return ""
	}
	return info.Clean
}

func firstRemoteFromSrcset(srcset string) string {
	for _, cand := range strings.Split(srcset, ",") {
		fields := strings.Fields(cand)
		if len(fields) == 0 {
			continue
		}
		if u := cleanRemoteImageURL(fields[0]); u != "" {
			return u
		}
	}
	return ""
}

func stripControlAndTrim(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func cleanLabel(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes > 0 {
		s = truncateRunes(s, maxRunes)
	}
	return s
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}

func attrValue(n *html.Node, name string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val, true
		}
	}
	return "", false
}

func extractNodeText(n *html.Node, maxRunes int) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if b.Len() > maxRunes*4+128 {
			return
		}
		switch x.Type {
		case html.TextNode:
			b.WriteString(x.Data)
		case html.ElementNode:
			t := strings.ToLower(x.Data)
			if dropSubtreeTags[t] || t == "img" {
				return
			}
			for c := x.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c)
	}
	return truncateRunes(b.String(), maxRunes)
}

func collapseText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

var (
	hostInTextRe    = regexp.MustCompile(`(?i)(?:https?://)?(?:[\p{L}0-9](?:[\p{L}0-9-]{0,61}[\p{L}0-9])?\.)+[\p{L}]{2,63}`)
	ipv4InTextRe    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	bracketV6TextRe = regexp.MustCompile(`\[[0-9A-Fa-f:]{2,45}\]`)
)

// extractDisplayHost finds a host named in visible link text. Email addresses
// are ignored so "user@example.com" is not mistaken for a displayed URL.
func extractDisplayHost(text string) string {
	if text == "" {
		return ""
	}
	for _, loc := range hostInTextRe.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if start > 0 {
			prev := text[start-1]
			if prev == '@' || prev == '.' || prev == '_' || (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') {
				continue
			}
		}
		if end < len(text) {
			next := text[end]
			if next == '@' || next == '-' || next == '_' || (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9') {
				continue
			}
		}
		rawMatch := text[start:end]
		low := strings.ToLower(rawMatch)
		switch {
		case strings.HasPrefix(low, "https://"):
			cand := rawMatch[len("https://"):]
			cand = strings.TrimSuffix(cand, ".")
			if norm, err := domain.NormalizeDomain(cand); err == nil {
				return norm
			}
			continue
		case strings.HasPrefix(low, "http://"):
			cand := rawMatch[len("http://"):]
			cand = strings.TrimSuffix(cand, ".")
			if norm, err := domain.NormalizeDomain(cand); err == nil {
				return norm
			}
			continue
		}
		cand := rawMatch
		cand = strings.TrimSuffix(cand, ".")
		if norm, err := domain.NormalizeDomain(cand); err == nil {
			return norm
		}
	}
	if m := ipv4InTextRe.FindString(text); m != "" {
		return m
	}
	if m := bracketV6TextRe.FindString(text); m != "" {
		return strings.ToLower(strings.Trim(m, "[]"))
	}
	if strings.Contains(strings.ToLower(text), "localhost") {
		return "localhost"
	}
	return ""
}

// detectBodyHints returns link IDs near an unsubscribe cue in visible text.
func detectBodyHints(markers string, links []Link) []int {
	if markers == "" || len(links) == 0 {
		return nil
	}
	norm := normalizeMarkers(markers)
	positions := make(map[string][]int)
	for idx := 0; idx < len(norm); {
		startRel := strings.IndexByte(norm[idx:], 0)
		if startRel < 0 {
			break
		}
		start := idx + startRel
		endRel := strings.IndexByte(norm[start+1:], 0)
		if endRel < 0 {
			break
		}
		end := start + 1 + endRel
		marker := norm[start : end+1]
		positions[marker] = append(positions[marker], start)
		idx = end + 1
	}
	cues := []string{"unsubscribe", "退订", "取消订阅", "opt out", "opt-out"}
	var ids []int
	for _, l := range links {
		if l.Scheme != "http" && l.Scheme != "https" {
			continue
		}
		marker := "\x00" + strconv.Itoa(l.ID) + "\x00"
		found := false
		for _, p := range positions[marker] {
			lo := p - 100
			if lo < 0 {
				lo = 0
			}
			hi := p + len(marker) + 100
			if hi > len(norm) {
				hi = len(norm)
			}
			window := norm[lo:hi]
			for _, cue := range cues {
				if strings.Contains(window, cue) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if found {
			ids = append(ids, l.ID)
		}
	}
	return ids
}

func normalizeMarkers(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
			}
			lastSpace = true
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

// htmlToText converts sanitized HTML to readable plain text. Blockquotes are
// prefixed with "> " so quoted content can be excluded from code and hint
// detection.
func htmlToText(fragment string) string {
	if strings.TrimSpace(fragment) == "" {
		return ""
	}
	doc, err := html.Parse(strings.NewReader(fragment))
	if err != nil {
		return ""
	}
	root := findBody(doc)
	if root == nil {
		root = doc
	}
	raw := renderPlain(root)
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []string
	blank := 0
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if strings.TrimSpace(trimmed) == "" {
			blank++
			if blank > 2 || len(out) == 0 {
				continue
			}
			out = append(out, "")
			continue
		}
		blank = 0
		out = append(out, trimmed)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func renderPlain(n *html.Node) string {
	var walk func(x *html.Node, inPre bool, depth int) string
	children := func(x *html.Node, inPre bool, depth int) string {
		if depth > maxHTMLRenderDepth {
			return ""
		}
		var b strings.Builder
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			b.WriteString(walk(c, inPre, depth+1))
		}
		return b.String()
	}
	walk = func(x *html.Node, inPre bool, depth int) string {
		if x == nil || depth > maxHTMLRenderDepth {
			return ""
		}
		switch x.Type {
		case html.TextNode:
			if inPre {
				return x.Data
			}
			return normalizeInlineSpace(x.Data)
		case html.ElementNode:
			tag := strings.ToLower(x.Data)
			switch tag {
			case "br":
				return "\n"
			case "hr":
				return "\n----\n"
			case "p", "div", "h1", "h2", "h3", "h4", "h5", "h6", "table", "ul", "ol", "dl":
				return "\n" + children(x, inPre, depth) + "\n"
			case "tr":
				return "\n" + children(x, inPre, depth) + "\n"
			case "li":
				return "\n- " + children(x, inPre, depth) + "\n"
			case "td", "th":
				return children(x, inPre, depth) + " | "
			case "blockquote":
				inner := strings.TrimSpace(children(x, inPre, depth))
				var qb strings.Builder
				qb.WriteString("\n")
				for _, ln := range strings.Split(inner, "\n") {
					qb.WriteString("> " + strings.TrimRight(ln, " ") + "\n")
				}
				return qb.String()
			case "pre":
				return "\n" + children(x, true, depth) + "\n"
			case "img":
				if alt, ok := attrValue(x, "alt"); ok {
					return alt
				}
				return ""
			}
			return children(x, inPre, depth)
		}
		return ""
	}
	return walk(n, false, 0)
}

func normalizeInlineSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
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
