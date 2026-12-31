package web

import (
	"strings"
	"testing"
)

func TestHighlightSnippetEscapesHTML(t *testing.T) {
	got := string(highlightSnippet(`<script>alert("x")</script> hello world`, "hello"))
	if strings.Contains(got, "<script>") {
		t.Fatalf("unescaped HTML in snippet: %s", got)
	}
	if !strings.Contains(got, "<mark>hello</mark>") {
		t.Fatalf("expected highlighted term: %s", got)
	}
	got = string(highlightSnippet("hello world", `<img src=x onerror=alert(1)>`))
	if strings.Contains(got, "<img") {
		t.Fatalf("query must not inject HTML: %s", got)
	}
}
