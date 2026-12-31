package markdown

import (
	"strings"
	"testing"
)

func TestExtractAndRenderWikiLinks(t *testing.T) {
	md := "See [[alpha]] and [[beta|Beta]].\n\n```\n[[not-a-link]]\n```\n\nUse `[[inline]]` here.\n"
	links := ExtractWikiLinks(md)
	if len(links) != 2 || links[0].Target != "alpha" || links[1].Label != "Beta" {
		t.Fatalf("unexpected links: %+v", links)
	}
	html := Render(md, func(target string) string { return "/pages/" + target })
	if !strings.Contains(html, `href="/pages/alpha"`) || !strings.Contains(html, `href="/pages/beta"`) {
		t.Fatalf("wiki links not rendered: %s", html)
	}
	if strings.Contains(html, `href="/pages/not-a-link"`) || strings.Contains(html, `href="/pages/inline"`) {
		t.Fatalf("code spans must not be transformed: %s", html)
	}
}

func TestRawHTMLDisabled(t *testing.T) {
	html := Render("<script>alert(1)</script>\n\nhello", nil)
	if strings.Contains(html, "<script>") {
		t.Fatalf("raw HTML must be disabled: %s", html)
	}
}

func TestDangerousLinks(t *testing.T) {
	html := Render("[x](javascript:alert(1))", nil)
	if strings.Contains(strings.ToLower(html), "javascript:") {
		t.Fatalf("dangerous link must be filtered: %s", html)
	}
}
