package model

import (
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const maxSlugRunes = 80

// Slugify converts arbitrary text into a URL-friendly, Unicode-preserving slug.
func Slugify(s string) string {
	s = norm.NFKC.String(strings.TrimSpace(s))
	s = strings.ToLower(s)
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case r == '_':
			if lastDash {
				continue
			}
			b.WriteRune('_')
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteRune('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-_")
	out = strings.TrimRight(out, "-_")
	if out == "" {
		return "page"
	}
	runes := []rune(out)
	if len(runes) > maxSlugRunes {
		out = strings.TrimRight(string(runes[:maxSlugRunes]), "-_")
		if out == "" {
			return "page"
		}
	}
	return out
}

// NormalizeSlug validates an explicit slug. Explicit slugs may contain Unicode
// letters, digits, '-' and '_' and are case-folded/NFKC-normalized.
func NormalizeSlug(s string) (string, error) {
	s = strings.ToLower(norm.NFKC.String(strings.TrimSpace(s)))
	if s == "" {
		return "", fmt.Errorf("slug is required")
	}
	if len([]rune(s)) > 100 {
		return "", fmt.Errorf("slug is too long (max 100 characters)")
	}
	for _, r := range s {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			return "", fmt.Errorf("slug may only contain letters, numbers, '-' and '_'")
		}
	}
	return s, nil
}

// LinkTarget normalizes a wiki-link target. It is forgiving about punctuation
// and whitespace so that links written with a page title still resolve.
func LinkTarget(s string) string {
	t := strings.ToLower(norm.NFKC.String(strings.TrimSpace(s)))
	if t == "" {
		return ""
	}
	valid := true
	for _, r := range t {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			valid = false
			break
		}
	}
	if valid {
		return t
	}
	return Slugify(t)
}

func NormalizeTag(s string) (string, error) {
	s = strings.ToLower(norm.NFKC.String(strings.TrimSpace(s)))
	s = strings.Join(strings.Fields(s), "-")
	if s == "" {
		return "", fmt.Errorf("tag is empty")
	}
	if len([]rune(s)) > 50 {
		return "", fmt.Errorf("tag is too long (max 50 characters)")
	}
	return s, nil
}

func NormalizeTags(tags []string) ([]string, error) {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, raw := range tags {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		t, err := NormalizeTag(raw)
		if err != nil {
			return nil, err
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) > 20 {
			return nil, fmt.Errorf("too many tags (max 20)")
		}
	}
	return out, nil
}

func NormalizeType(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "note"
	}
	t := Slugify(s)
	if len([]rune(t)) > 50 {
		t = string([]rune(t)[:50])
	}
	return t
}
