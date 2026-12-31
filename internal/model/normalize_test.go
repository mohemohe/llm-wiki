package model

import "testing"

func TestNormalize(t *testing.T) {
	if got := Slugify("  Hello, World!  "); got != "hello-world" {
		t.Fatalf("Slugify: %q", got)
	}
	if got := Slugify("メモリ管理の設計"); got != "メモリ管理の設計" {
		t.Fatalf("Slugify Japanese: %q", got)
	}
	if got, err := NormalizeSlug("My_Page-1"); err != nil || got != "my_page-1" {
		t.Fatalf("NormalizeSlug: %q %v", got, err)
	}
	if got := LinkTarget("My Page"); got != "my-page" {
		t.Fatalf("LinkTarget with spaces: %q", got)
	}
	if got := LinkTarget("foo--bar"); got != "foo--bar" {
		t.Fatalf("LinkTarget should preserve explicit slug punctuation: %q", got)
	}
	if _, err := NormalizeSlug("bad/slug"); err == nil {
		t.Fatal("expected error")
	}
	tags, err := NormalizeTags([]string{" Memory ", "memory", "設計"})
	if err != nil || len(tags) != 2 || tags[0] != "memory" || tags[1] != "設計" {
		t.Fatalf("NormalizeTags: %+v %v", tags, err)
	}
}
