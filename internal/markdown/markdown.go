package markdown

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

type WikiLink struct {
	Target string
	Label  string
}

var wikiLinkRE = regexp.MustCompile(`\[\[([^\[\]|]+?)(?:\|([^\[\]]+?))?\]\]`)

// TransformWikiLinks applies fn to wiki links outside fenced code blocks and
// inline code spans. fn receives the raw target and label and returns the
// replacement text.
func TransformWikiLinks(md string, fn func(target, label string) string) string {
	lines := strings.SplitAfter(md, "\n")
	var out strings.Builder
	var fenceChar byte
	fenceLen := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fenceLen > 0 {
			out.WriteString(line)
			if isFenceClose(trimmed, fenceChar, fenceLen) {
				fenceLen = 0
				fenceChar = 0
			}
			continue
		}
		if ch, n, ok := isFenceOpen(trimmed); ok {
			fenceChar, fenceLen = ch, n
			out.WriteString(line)
			continue
		}
		out.WriteString(transformInlineCode(line, func(chunk string) string {
			return wikiLinkRE.ReplaceAllStringFunc(chunk, func(match string) string {
				sub := wikiLinkRE.FindStringSubmatch(match)
				target := strings.TrimSpace(sub[1])
				label := strings.TrimSpace(sub[2])
				if label == "" {
					label = target
				}
				if target == "" {
					return match
				}
				return fn(target, label)
			})
		}))
	}
	return out.String()
}

// ExtractWikiLinks returns unique wiki links in document order.
func ExtractWikiLinks(md string) []WikiLink {
	seen := map[string]bool{}
	var links []WikiLink
	TransformWikiLinks(md, func(target, label string) string {
		key := target + "\x00" + label
		if !seen[key] {
			seen[key] = true
			links = append(links, WikiLink{Target: target, Label: label})
		}
		return "[[" + target + "]]"
	})
	return links
}

// Render converts Markdown to HTML. Raw HTML is disabled. Wiki links are
// replaced before parsing so they become ordinary links.
func Render(md string, resolve func(target string) string) string {
	if resolve != nil {
		md = TransformWikiLinks(md, func(target, label string) string {
			href := resolve(target)
			if href == "" {
				href = "#"
			}
			return "[" + escapeLinkLabel(label) + "](" + href + ")"
		})
	}
	var buf bytes.Buffer
	if err := renderer.Convert([]byte(md), &buf); err != nil {
		return "<p>" + escapeHTML(md) + "</p>"
	}
	return buf.String()
}

var renderer = goldmark.New(goldmark.WithExtensions(extension.GFM))

func escapeLinkLabel(s string) string {
	r := strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "\n", " ")
	return r.Replace(s)
}

func escapeHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")
	return r.Replace(s)
}

func isFenceOpen(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.Contains(trimmed[n:], "`") {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen || trimmed[0] != ch {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	return n >= minLen && strings.TrimSpace(trimmed[n:]) == ""
}

// transformInlineCode calls fn on text outside inline code spans. Unmatched
// backticks are treated as ordinary text.
func transformInlineCode(line string, fn func(string) string) string {
	var out strings.Builder
	i := 0
	chunkStart := 0
	for i < len(line) {
		if line[i] != '`' {
			i++
			continue
		}
		run := 0
		for i+run < len(line) && line[i+run] == '`' {
			run++
		}
		closeAt := findBacktickRun(line, i+run, run)
		if closeAt < 0 {
			i += run
			continue
		}
		out.WriteString(fn(line[chunkStart:i]))
		out.WriteString(line[i : closeAt+run])
		i = closeAt + run
		chunkStart = i
	}
	out.WriteString(fn(line[chunkStart:]))
	return out.String()
}

func findBacktickRun(s string, start, n int) int {
	for i := start; i < len(s); i++ {
		if s[i] != '`' {
			continue
		}
		run := 0
		for i+run < len(s) && s[i+run] == '`' {
			run++
		}
		if run == n {
			return i
		}
		i += run - 1
	}
	return -1
}

// LineDiff returns a compact line-oriented diff. Lines are prefixed with
// "  ", "- " or "+ ".
func LineDiff(before, after string) string {
	a := strings.Split(before, "\n")
	b := strings.Split(after, "\n")
	// Guard against pathological inputs; fall back to a whole-document diff.
	if len(a)*len(b) > 4_000_000 {
		var sb strings.Builder
		for _, l := range a {
			sb.WriteString("- " + l + "\n")
		}
		for _, l := range b {
			sb.WriteString("+ " + l + "\n")
		}
		return sb.String()
	}
	dp := make([][]int, len(a)+1)
	for i := range dp {
		dp[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var sb strings.Builder
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			sb.WriteString("  " + a[i] + "\n")
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			sb.WriteString("- " + a[i] + "\n")
			i++
		} else {
			sb.WriteString("+ " + b[j] + "\n")
			j++
		}
	}
	for ; i < len(a); i++ {
		sb.WriteString("- " + a[i] + "\n")
	}
	for ; j < len(b); j++ {
		sb.WriteString("+ " + b[j] + "\n")
	}
	return sb.String()
}

func Snippet(text, query string, width int) string {
	if width <= 0 {
		width = 160
	}
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= width {
		return text
	}
	lower := strings.ToLower(text)
	idx := -1
	for _, term := range strings.Fields(strings.ToLower(query)) {
		term = strings.Trim(term, "\"")
		if term == "" {
			continue
		}
		if p := strings.Index(lower, term); p >= 0 {
			idx = len([]rune(lower[:p]))
			break
		}
	}
	if idx < 0 {
		return string(runes[:width]) + "…"
	}
	start := idx - width/3
	if start < 0 {
		start = 0
	}
	end := start + width
	if end > len(runes) {
		end = len(runes)
		start = end - width
		if start < 0 {
			start = 0
		}
	}
	prefix := ""
	if start > 0 {
		prefix = "…"
	}
	suffix := ""
	if end < len(runes) {
		suffix = "…"
	}
	return prefix + string(runes[start:end]) + suffix
}
