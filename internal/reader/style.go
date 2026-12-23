package reader

import (
	"regexp"
	"strings"

	"github.com/aymerick/douceur/parser"
	"github.com/microcosm-cc/bluemonday/css"
)

// allowedStyleProperties is the allowlist of inline CSS properties kept in the
// full HTML view. Emails are laid out almost entirely with inline styles, so
// dropping them collapses nested layout tables into unreadable boxes. Every
// property is validated again by bluemonday's CSS value handlers.
var allowedStyleProperties = map[string]bool{
	"background":                 true,
	"background-attachment":      true,
	"background-clip":            true,
	"background-color":           true,
	"background-origin":          true,
	"background-position":        true,
	"background-repeat":          true,
	"background-size":            true,
	"border":                     true,
	"border-bottom":              true,
	"border-bottom-color":        true,
	"border-bottom-left-radius":  true,
	"border-bottom-right-radius": true,
	"border-bottom-style":        true,
	"border-bottom-width":        true,
	"border-collapse":            true,
	"border-color":               true,
	"border-left":                true,
	"border-left-color":          true,
	"border-left-style":          true,
	"border-left-width":          true,
	"border-radius":              true,
	"border-right":               true,
	"border-right-color":         true,
	"border-right-style":         true,
	"border-right-width":         true,
	"border-spacing":             true,
	"border-style":               true,
	"border-top":                 true,
	"border-top-color":           true,
	"border-top-left-radius":     true,
	"border-top-right-radius":    true,
	"border-top-style":           true,
	"border-top-width":           true,
	"border-width":               true,
	"box-shadow":                 true,
	"box-sizing":                 true,
	"caption-side":               true,
	"clear":                      true,
	"color":                      true,
	"direction":                  true,
	"display":                    true,
	"empty-cells":                true,
	"float":                      true,
	"font":                       true,
	"font-family":                true,
	"font-size":                  true,
	"font-style":                 true,
	"font-variant":               true,
	"font-weight":                true,
	"height":                     true,
	"letter-spacing":             true,
	"line-height":                true,
	"list-style":                 true,
	"list-style-position":        true,
	"list-style-type":            true,
	"margin":                     true,
	"margin-bottom":              true,
	"margin-left":                true,
	"margin-right":               true,
	"margin-top":                 true,
	"max-height":                 true,
	"max-width":                  true,
	"min-height":                 true,
	"min-width":                  true,
	"opacity":                    true,
	"outline":                    true,
	"outline-color":              true,
	"outline-style":              true,
	"outline-width":              true,
	"overflow":                   true,
	"overflow-wrap":              true,
	"overflow-x":                 true,
	"overflow-y":                 true,
	"padding":                    true,
	"padding-bottom":             true,
	"padding-left":               true,
	"padding-right":              true,
	"padding-top":                true,
	"table-layout":               true,
	"text-align":                 true,
	"text-decoration":            true,
	"text-decoration-color":      true,
	"text-decoration-line":       true,
	"text-decoration-style":      true,
	"text-indent":                true,
	"text-overflow":              true,
	"text-shadow":                true,
	"text-transform":             true,
	"vertical-align":             true,
	"visibility":                 true,
	"white-space":                true,
	"width":                      true,
	"word-break":                 true,
	"word-spacing":               true,
	"word-wrap":                  true,
}

// activeCSSValue rejects values that could load remote resources, escape the
// declaration parser, or rely on legacy script-bearing CSS. Backslashes are
// banned so CSS escapes cannot reconstruct a blocked token.
var activeCSSValue = regexp.MustCompile(`(?i)(url\s*\(|expression\s*\(|@import|javascript\s*:|vbscript\s*:|behavior\s*:|-moz-binding|/\*)`)

var safeFontFamily = regexp.MustCompile(`^[A-Za-z0-9 ,"'._-]+$`)

const maxStyleAttrBytes = 4096

// sanitizeStyle keeps only allowlisted CSS declarations whose values pass the
// vetted bluemonday CSS handlers. It returns an empty string when nothing safe
// remains.
func sanitizeStyle(raw string) string {
	src := strings.TrimSpace(raw)
	if src == "" || len(src) > maxStyleAttrBytes {
		return ""
	}
	if !strings.HasSuffix(src, ";") {
		src += ";"
	}
	decls, err := parser.ParseDeclarations(src)
	if err != nil {
		return ""
	}
	clean := make([]string, 0, len(decls))
	for _, decl := range decls {
		prop := strings.ToLower(strings.TrimSpace(decl.Property))
		if !allowedStyleProperties[prop] {
			continue
		}
		value := strings.TrimSpace(decl.Value)
		if value == "" || len(value) > 512 || containsControl(value) {
			continue
		}
		if strings.ContainsAny(value, "\\<>") || activeCSSValue.MatchString(value) {
			continue
		}
		ok := false
		if prop == "font-family" {
			ok = len(value) <= 200 && safeFontFamily.MatchString(value)
		} else {
			ok = css.GetDefaultHandler(prop)(strings.ToLower(value))
		}
		if !ok {
			continue
		}
		entry := prop + ": " + value
		if decl.Important {
			entry += " !important"
		}
		clean = append(clean, entry)
	}
	if len(clean) == 0 {
		return ""
	}
	return strings.Join(clean, "; ") + ";"
}

func containsControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// styleHidesElement reports whether an inline style hides its element from
// view. The simplified reader strips styles, so it needs this check to avoid
// turning hidden preheader and tracking elements into visible content.
func styleHidesElement(raw string) bool {
	src := strings.TrimSpace(raw)
	if src == "" || len(src) > maxStyleAttrBytes {
		return false
	}
	if !strings.HasSuffix(src, ";") {
		src += ";"
	}
	decls, err := parser.ParseDeclarations(src)
	if err != nil {
		return false
	}
	for _, decl := range decls {
		prop := strings.ToLower(strings.TrimSpace(decl.Property))
		value := strings.ToLower(strings.TrimSpace(decl.Value))
		value = strings.TrimSpace(strings.TrimSuffix(value, "!important"))
		switch prop {
		case "display":
			if value == "none" {
				return true
			}
		case "visibility":
			if value == "hidden" || value == "collapse" {
				return true
			}
		}
	}
	return false
}
