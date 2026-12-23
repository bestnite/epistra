package compose

import (
	"context"
	"errors"
	stdhtml "html"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"

	"mail/internal/domain"
)

// LostFormatting describes one rich-text feature that a plain conversion drops.
type LostFormatting struct {
	Feature string `json:"feature"`
	Count   int    `json:"count"`
}

// InlineImagePreview describes one inline image that plain mode would move to
// ordinary attachments (or let the owner remove).
type InlineImagePreview struct {
	UploadID  string `json:"uploadId"`
	Filename  string `json:"filename"`
	Size      int64  `json:"size"`
	Available bool   `json:"available"`
}

// ConversionPreview is the stateless result of a rich/plain mode preview.
type ConversionPreview struct {
	Mode               string               `json:"mode"`
	Text               string               `json:"text"`
	HTML               string               `json:"html"`
	LostFormatting     []LostFormatting     `json:"lostFormatting"`
	InlineImages       []InlineImagePreview `json:"inlineImages"`
	MovedAttachmentIDs []string             `json:"movedAttachmentIds"`
}

// ConvertPreview previews switching one draft to "plain" or "rich" without
// modifying stored state. rich→plain converts sanitized HTML into readable
// text, reports lost formatting counts and inline images that become ordinary
// attachment candidates. plain→rich treats the current text as literal
// content, HTML-escaping it into paragraphs.
func (s *Service) ConvertPreview(ctx context.Context, id, to string) (*ConversionPreview, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	to = strings.TrimSpace(to)
	if to != ModePlain && to != ModeRich {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "to", Message: `must be "plain" or "rich"`}}}
	}
	d, err := s.store.Drafts().GetDraft(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, err
		}
		return nil, err
	}
	preview := &ConversionPreview{
		Mode:               to,
		LostFormatting:     []LostFormatting{},
		InlineImages:       []InlineImagePreview{},
		MovedAttachmentIDs: []string{},
	}
	curMode := d.Mode
	if curMode == "" {
		curMode = ModeRich
	}
	if to == ModePlain {
		var (
			text      string
			lost      []LostFormatting
			uploadIDs []string
		)
		if isFullHTMLDocument(d.BodyHTML) {
			text = htmlToText(d.BodyHTML)
			lost = countLostFormatting(d.BodyHTML)
			uploadIDs = htmlUploadIDs(d.BodyHTML)
		} else {
			sanitized := sanitizeRichHTML(d.BodyHTML)
			text = htmlToText(sanitized)
			lost = countLostFormatting(sanitized)
			uploadIDs = htmlUploadIDs(sanitized)
		}
		if strings.TrimSpace(text) == "" && strings.TrimSpace(d.BodyText) != "" {
			text = d.BodyText
		}
		if d.BodyHTML != "" {
			preview.LostFormatting = lost
			if preview.LostFormatting == nil {
				preview.LostFormatting = []LostFormatting{}
			}
		}
		idSet := make(map[string]bool)
		inlineIDs := make([]string, 0, len(d.InlineUploadIDs))
		for _, uid := range d.InlineUploadIDs {
			if uid != "" && !idSet[uid] {
				idSet[uid] = true
				inlineIDs = append(inlineIDs, uid)
			}
		}
		for _, uid := range uploadIDs {
			if !idSet[uid] {
				idSet[uid] = true
				inlineIDs = append(inlineIDs, uid)
			}
		}
		for _, uid := range inlineIDs {
			ip := InlineImagePreview{UploadID: uid}
			u, uerr := s.store.Uploads().GetUpload(ctx, uid)
			if uerr == nil && u != nil {
				ip.Filename = u.Filename
				ip.Size = u.Size
				ip.Available = u.Inline && isSafeInlineType(u.ContentType) && s.files != nil && s.files.Exists(u.StorageKey)
			} else if uerr != nil && !errors.Is(uerr, domain.ErrNotFound) {
				return nil, uerr
			}
			preview.InlineImages = append(preview.InlineImages, ip)
		}
		movedSeen := make(map[string]bool)
		for _, uid := range d.AttachmentIDs {
			if uid != "" && !movedSeen[uid] {
				movedSeen[uid] = true
				preview.MovedAttachmentIDs = append(preview.MovedAttachmentIDs, uid)
			}
		}
		for _, uid := range inlineIDs {
			if !movedSeen[uid] {
				movedSeen[uid] = true
				preview.MovedAttachmentIDs = append(preview.MovedAttachmentIDs, uid)
			}
		}
		preview.Text = text
		preview.HTML = ""
		return preview, nil
	}

	// Plain → rich (or rich → rich preview): text is literal, never parsed as HTML.
	text := d.BodyText
	if curMode == ModeRich && to == ModeRich {
		if isFullHTMLDocument(d.BodyHTML) {
			preview.HTML = d.BodyHTML
			preview.Text = htmlToText(d.BodyHTML)
		} else {
			sanitized := sanitizeRichHTML(d.BodyHTML)
			preview.HTML = sanitized
			preview.Text = htmlToText(sanitized)
		}
		ids := append([]string{}, d.AttachmentIDs...)
		preview.MovedAttachmentIDs = dedupeStrings(ids)
		if len(d.InlineUploadIDs) > 0 {
			for _, uid := range dedupeStrings(d.InlineUploadIDs) {
				ip := InlineImagePreview{UploadID: uid}
				if u, uerr := s.store.Uploads().GetUpload(ctx, uid); uerr == nil && u != nil {
					ip.Filename = u.Filename
					ip.Size = u.Size
					ip.Available = u.Inline && isSafeInlineType(u.ContentType) && s.files != nil && s.files.Exists(u.StorageKey)
				}
				preview.InlineImages = append(preview.InlineImages, ip)
			}
		}
		return preview, nil
	}
	preview.Text = text
	preview.HTML = textToHTML(text)
	preview.MovedAttachmentIDs = dedupeStrings(d.AttachmentIDs)
	return preview, nil
}

// textToHTML converts plain text literally into escaped paragraphs, using
// <br> for single line breaks. Markup in the input is never interpreted.
func textToHTML(text string) string {
	text = normalizeNewlines(text)
	if strings.TrimSpace(text) == "" {
		return ""
	}
	blocks := splitBlankLineBlocks(text)
	var b strings.Builder
	for i, block := range blocks {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("<p>")
		lines := strings.Split(block, "\n")
		for j, line := range lines {
			if j > 0 {
				b.WriteString("<br>")
			}
			b.WriteString(stdhtml.EscapeString(line))
		}
		b.WriteString("</p>")
	}
	return b.String()
}

func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func splitBlankLineBlocks(text string) []string {
	lines := strings.Split(text, "\n")
	var blocks []string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			blocks = append(blocks, strings.Join(cur, "\n"))
			cur = nil
		}
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return blocks
}

// countLostFormatting counts formatting features present in sanitized HTML
// that the plain-text conversion cannot represent.
func countLostFormatting(sanitizedHTML string) []LostFormatting {
	if strings.TrimSpace(sanitizedHTML) == "" {
		return []LostFormatting{}
	}
	root, err := parseHTMLForText(sanitizedHTML)
	if err != nil {
		return []LostFormatting{}
	}
	counts := map[string]int{}
	walkHTMLVisible(root, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		switch n.Data {
		case "strong", "b":
			counts["bold"]++
		case "em", "i":
			counts["italic"]++
		case "u":
			counts["underline"]++
		case "s", "strike", "del":
			counts["strikethrough"]++
		case "h1", "h2", "h3", "h4", "h5", "h6":
			counts["heading"]++
		case "table":
			counts["table"]++
		}
		style := strings.ToLower(getAttr(n, "style"))
		if style != "" {
			hasColor, hasSize, hasAlign := false, false, false
			for _, part := range strings.Split(style, ";") {
				kv := strings.SplitN(strings.TrimSpace(part), ":", 2)
				if len(kv) != 2 {
					continue
				}
				prop := strings.TrimSpace(kv[0])
				switch prop {
				case "color":
					hasColor = true
				case "background-color":
					// Background colour is also lost as styling.
					hasColor = true
				case "font-size":
					hasSize = true
				case "text-align":
					hasAlign = true
				}
			}
			if hasColor {
				counts["textColor"]++
			}
			if hasSize {
				counts["fontSize"]++
			}
			if hasAlign {
				counts["alignment"]++
			}
		}
	})
	order := []string{"bold", "italic", "underline", "strikethrough", "heading", "textColor", "fontSize", "alignment", "table"}
	out := make([]LostFormatting, 0, len(order))
	for _, feature := range order {
		if c := counts[feature]; c > 0 {
			out = append(out, LostFormatting{Feature: feature, Count: c})
		}
	}
	return out
}

// htmlToText renders sanitized HTML as readable plain text. It preserves link
// destinations (text <url>), list order and markers, blockquote "> " markers,
// table cell contents, headings, preformatted blocks and image alt text.
func htmlToText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	root, err := parseHTMLForText(raw)
	if err != nil {
		return ""
	}
	var r textRenderer
	r.children(root)
	return cleanupText(r.b.String())
}

// plainFromHTML derives readable text from untrusted rich HTML without copying
// images or fetching anything. Images become their alt text.
func plainFromHTML(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	root, err := parseHTMLForText(raw)
	if err != nil {
		return ""
	}
	// Replace images with their alt text before sanitization so blocked/remote
	// images never influence the text beyond their description.
	var toReplace []*html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "img" {
			toReplace = append(toReplace, n)
		}
	})
	for _, n := range toReplace {
		alt := strings.TrimSpace(getAttr(n, "alt"))
		if alt == "" {
			alt = "[image]"
		}
		replaceNodeWithText(n, alt)
	}
	frag, err := renderNodeChildren(root)
	if err != nil {
		return ""
	}
	return htmlToText(sanitizeRichHTML(frag))
}

type textRenderer struct {
	b strings.Builder
}

func (r *textRenderer) children(n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		r.node(c)
	}
}

func (r *textRenderer) node(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		r.b.WriteString(collapseInlineSpace(n.Data))
		return
	case html.CommentNode:
		return
	case html.DocumentNode:
		r.children(n)
		return
	case html.ElementNode:
		switch n.Data {
		case "script", "style", "head", "title", "noscript", "template", "svg", "math",
			"iframe", "object", "embed", "form", "button", "select", "textarea", "meta", "link", "input":
			return
		case "br":
			r.b.WriteString("\n")
		case "hr":
			r.blockText("----")
		case "p", "div", "section", "article", "header", "footer", "main", "aside", "figure", "figcaption":
			r.blockElement(n)
		case "h1", "h2", "h3", "h4", "h5", "h6":
			r.blockElement(n)
		case "blockquote":
			var inner textRenderer
			inner.children(n)
			content := cleanupText(inner.b.String())
			r.b.WriteString("\n")
			r.b.WriteString(prefixLines(content, "> "))
			r.b.WriteString("\n")
		case "ul":
			r.list(n, false)
		case "ol":
			r.list(n, true)
		case "li":
			var inner textRenderer
			inner.children(n)
			content := strings.TrimSpace(inner.b.String())
			r.b.WriteString("\n- ")
			r.b.WriteString(indentContinuation(content, 2))
			r.b.WriteString("\n")
		case "table":
			r.table(n)
		case "a":
			href := strings.TrimSpace(getAttr(n, "href"))
			var inner textRenderer
			inner.children(n)
			text := strings.TrimSpace(collapseWhitespace(inner.b.String()))
			if href == "" {
				r.b.WriteString(text)
			} else if text == "" {
				r.b.WriteString("<" + href + ">")
			} else {
				r.b.WriteString(text + " <" + href + ">")
			}
		case "img":
			alt := strings.TrimSpace(getAttr(n, "alt"))
			if alt == "" {
				alt = "[image]"
			}
			r.b.WriteString(alt)
		case "pre":
			raw := textContent(n)
			r.b.WriteString("\n")
			r.b.WriteString(strings.TrimRight(raw, "\n"))
			r.b.WriteString("\n")
		case "code":
			r.children(n)
		default:
			r.children(n)
		}
	}
}

func (r *textRenderer) blockElement(n *html.Node) {
	var inner textRenderer
	inner.children(n)
	content := cleanupText(inner.b.String())
	if content == "" {
		return
	}
	r.blockText(content)
}

func (r *textRenderer) blockText(content string) {
	if content == "" {
		return
	}
	if r.b.Len() > 0 {
		s := r.b.String()
		if !strings.HasSuffix(s, "\n\n") {
			if strings.HasSuffix(s, "\n") {
				r.b.WriteString("\n")
			} else {
				r.b.WriteString("\n\n")
			}
		}
	}
	r.b.WriteString(content)
	r.b.WriteString("\n")
}

func (r *textRenderer) list(n *html.Node, ordered bool) {
	idx := 1
	var lines []string
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == "li" {
			var inner textRenderer
			inner.children(c)
			content := cleanupText(inner.b.String())
			marker := "- "
			if ordered {
				marker = itoa(idx) + ". "
				idx++
			}
			lines = append(lines, marker+indentContinuation(content, len(marker)))
			continue
		}
		if c.Type == html.TextNode && strings.TrimSpace(c.Data) == "" {
			continue
		}
		var inner textRenderer
		inner.node(c)
		if txt := cleanupText(inner.b.String()); txt != "" {
			lines = append(lines, indentContinuation(txt, 2))
		}
	}
	if len(lines) == 0 {
		return
	}
	if r.b.Len() > 0 {
		s := r.b.String()
		if !strings.HasSuffix(s, "\n\n") {
			if strings.HasSuffix(s, "\n") {
				r.b.WriteString("\n")
			} else {
				r.b.WriteString("\n\n")
			}
		}
	}
	r.b.WriteString(strings.Join(lines, "\n"))
	r.b.WriteString("\n")
}

func (r *textRenderer) table(n *html.Node) {
	var rows []string
	var collectRows func(*html.Node)
	collectRows = func(node *html.Node) {
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			switch c.Data {
			case "thead", "tbody", "tfoot":
				collectRows(c)
			case "tr":
				var cells []string
				for cell := c.FirstChild; cell != nil; cell = cell.NextSibling {
					if cell.Type == html.ElementNode && (cell.Data == "th" || cell.Data == "td") {
						var inner textRenderer
						inner.children(cell)
						txt := strings.TrimSpace(collapseWhitespace(inner.b.String()))
						cells = append(cells, txt)
					}
				}
				if len(cells) > 0 {
					rows = append(rows, strings.Join(cells, " | "))
				}
			}
		}
	}
	collectRows(n)
	if len(rows) == 0 {
		return
	}
	r.blockText(strings.Join(rows, "\n"))
}

func textContent(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			b.WriteString(node.Data)
			return
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func collapseInlineSpace(s string) string {
	if s == "" {
		return ""
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	lead := unicode.IsSpace(first)
	trail := unicode.IsSpace(last)
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return " "
	}
	out := strings.Join(fields, " ")
	if lead {
		out = " " + out
	}
	if trail {
		out = out + " "
	}
	return out
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func indentContinuation(content string, width int) string {
	lines := strings.Split(content, "\n")
	if len(lines) <= 1 {
		return content
	}
	pad := strings.Repeat(" ", width)
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		lines[i] = pad + lines[i]
	}
	return strings.Join(lines, "\n")
}

func prefixLines(content, prefix string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			lines[i] = strings.TrimRight(prefix, " ")
		} else {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n")
}

func cleanupText(s string) string {
	s = normalizeNewlines(s)
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	prevBlank := false
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			if len(out) == 0 || prevBlank {
				continue
			}
			prevBlank = true
			out = append(out, "")
			continue
		}
		prevBlank = false
		out = append(out, line)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
