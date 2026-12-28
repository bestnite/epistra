package reader

import (
	"strings"
	"testing"

	"mail/internal/mimeparse"
)

func TestBoundHTMLSourceCapsDepthAndTokens(t *testing.T) {
	deep := strings.Repeat("<div>", maxHTMLNestingDepth+50) + "deep" + strings.Repeat("</div>", maxHTMLNestingDepth+50)
	bounded := boundHTMLSource(deep)
	if bounded == deep {
		t.Fatal("deeply nested HTML was not truncated")
	}
	san := sanitizeHTML(&mimeparse.Parsed{HTML: deep}, nil, sanitizeLimits{MaxLinks: 64, MaxRemoteImages: 64})
	if len(san.HTML) > len(deep) {
		t.Fatalf("sanitized HTML grew beyond input: %d > %d", len(san.HTML), len(deep))
	}

	dense := strings.Repeat("<b>x</b>", maxHTMLTokens)
	denseBounded := boundHTMLSource(dense)
	if len(denseBounded) >= len(dense) {
		t.Fatalf("tag-dense HTML was not truncated: %d >= %d", len(denseBounded), len(dense))
	}
	sanDense := sanitizeHTML(&mimeparse.Parsed{HTML: dense}, nil, sanitizeLimits{MaxLinks: 64, MaxRemoteImages: 64})
	if len(sanDense.HTML) == 0 {
		t.Fatal("truncated dense HTML produced empty sanitized output")
	}
}
