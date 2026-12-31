package wiki

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/search"
	"github.com/mohemohe/llm-wiki/internal/store"
)

func newTestService(t *testing.T) (*Service, model.Actor, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir + "/wiki.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	blobs, err := blob.Open(dir + "/blobs")
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.Open(dir + "/search.bleve")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	svc := New(st, blobs, idx, Options{})
	if err := svc.EnsureIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	actor := model.Actor{Type: model.ActorAdmin, ID: "admin", Name: "admin", Admin: true}
	if _, err := svc.CreateProject(context.Background(), actor, "demo", "Demo", ""); err != nil {
		t.Fatal(err)
	}
	return svc, actor, dir
}

func TestPageLifecycleAndSearch(t *testing.T) {
	ctx := context.Background()
	svc, actor, _ := newTestService(t)
	page, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{
		Title: "メモリ管理の設計", Type: "decision", Summary: "複数ホストで共有する記憶の設計",
		Body: "設定した内容を別ホストから検索する。[[設定手順]] を参照。\n\nEnglish memory configuration works across hosts.",
		Tags: []string{"Memory", "設計"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Revision != 1 || page.Slug == "" {
		t.Fatalf("unexpected page: %+v", page)
	}
	for _, query := range []string{"設定する", "設定した", "メモリ管理", "configuration", "configured", "memory"} {
		res, err := svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: query, Kind: model.KindPage})
		if err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		if len(res.Hits) == 0 || res.Hits[0].ID != page.ID {
			t.Fatalf("search %q: expected page %s, got %+v", query, page.ID, res.Hits)
		}
	}
	// Conflict handling.
	if _, err := svc.UpdatePage(ctx, actor, "demo", page.ID, 1, model.UpdatePageInput{
		Summary: strPtr("updated"),
	}); err != nil {
		t.Fatal(err)
	}
	_, err = svc.UpdatePage(ctx, actor, "demo", page.ID, 1, model.UpdatePageInput{Summary: strPtr("stale")})
	if me, ok := err.(*model.Error); !ok || me.Code != model.CodeRevisionConflict {
		t.Fatalf("expected revision conflict, got %v", err)
	}
	// Rename keeps old links working.
	updated, err := svc.GetPage(ctx, actor, "demo", page.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdatePage(ctx, actor, "demo", page.ID, updated.Page.Revision, model.UpdatePageInput{Slug: strPtr("memory-design")}); err != nil {
		t.Fatal(err)
	}
	old, err := svc.GetPage(ctx, actor, "demo", page.Slug, nil)
	if err != nil {
		t.Fatalf("old slug alias should resolve: %v", err)
	}
	if old.Page.Slug != "memory-design" {
		t.Fatalf("expected renamed page, got %s", old.Page.Slug)
	}
	// Delete and restore.
	cur := old.Page
	deleted, err := svc.DeletePage(ctx, actor, "demo", cur.ID, cur.Revision, "no longer needed")
	if err != nil {
		t.Fatal(err)
	}
	if deleted.Status != model.StatusDeleted {
		t.Fatalf("expected deleted")
	}
	res, err := svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "メモリ", Kind: model.KindPage})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 {
		t.Fatalf("deleted page must not be searchable: %+v", res.Hits)
	}
	restored, err := svc.RestorePage(ctx, actor, "demo", cur.ID, deleted.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Status != model.StatusActive {
		t.Fatalf("expected active")
	}
}

func TestBatchAtomicityAndLint(t *testing.T) {
	ctx := context.Background()
	svc, actor, _ := newTestService(t)
	p1, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{Title: "Alpha", Body: "See [[beta]]"})
	if err != nil {
		t.Fatal(err)
	}
	// A batch whose second update conflicts must roll back the first create.
	_, err = svc.ApplyChanges(ctx, actor, "demo", model.BatchInput{
		Operations: []model.BatchOperation{
			{Op: "create_page", OpID: "new", Title: strPtr("Gamma"), Body: strPtr("body")},
			{Op: "update_page", Ref: p1.ID, ExpectedRevision: 99, Summary: strPtr("nope")},
		},
	})
	if err == nil {
		t.Fatal("expected conflict")
	}
	list, err := svc.ListPages(ctx, actor, "demo", model.ListPagesInput{})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 1 {
		t.Fatalf("batch should have rolled back, total=%d", list.Total)
	}
	// Successful batch creates a page and links resolve.
	res, err := svc.ApplyChanges(ctx, actor, "demo", model.BatchInput{
		Operations: []model.BatchOperation{
			{Op: "create_page", OpID: "beta", Title: strPtr("Beta"), Body: strPtr("Back to [[alpha]]")},
			{Op: "update_page", Ref: p1.ID, ExpectedRevision: 1, Summary: strPtr("first page")},
		},
		Log: &model.LogInput{Kind: model.LogIngest, Title: "ingest test", PageRefs: []string{"alpha", "beta"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) != 2 || res.Log == nil {
		t.Fatalf("unexpected batch result: %+v", res)
	}
	alpha, err := svc.GetPage(ctx, actor, "demo", p1.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(alpha.Outgoing) != 1 || !alpha.Outgoing[0].Resolved {
		t.Fatalf("link should resolve: %+v", alpha.Outgoing)
	}
	if len(alpha.Backlinks) != 1 {
		t.Fatalf("expected backlink from Beta: %+v", alpha.Backlinks)
	}
	report, err := svc.Lint(ctx, actor, "demo")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range report.Findings {
		if f.Rule == "unresolved_link" {
			t.Fatalf("unexpected unresolved link: %+v", f)
		}
	}
}

func TestSourceAndHistory(t *testing.T) {
	ctx := context.Background()
	svc, actor, _ := newTestService(t)
	src, err := svc.AddSource(ctx, actor, "demo", model.AddSourceInput{
		Title: "Raw notes", Content: "分散ホストのメモリは一か所で共有する。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !src.IsText {
		t.Fatal("expected text source")
	}
	chunk, err := svc.GetSource(ctx, actor, "demo", src.ID, 0, 1)
	if err != nil || chunk.Content == "" || !chunk.Truncated {
		t.Fatalf("utf-8 source chunking failed: %v %+v", err, chunk)
	}
	res, err := svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "共有", Kind: model.KindSource})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("source search failed: %v %+v", err, res)
	}
	page, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{
		Title: "Source summary", Body: "summary", SourceIDs: []string{src.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdatePage(ctx, actor, "demo", page.ID, page.Revision, model.UpdatePageInput{Body: strPtr("revised")}); err != nil {
		t.Fatal(err)
	}
	h, err := svc.History(ctx, actor, "demo", page.ID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Entries) != 2 || h.Diff == "" {
		t.Fatalf("unexpected history: %+v", h)
	}
	reverted, err := svc.RevertToRevision(ctx, actor, "demo", page.ID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if reverted.Revision != 3 {
		t.Fatalf("expected revision 3, got %d", reverted.Revision)
	}
}

func strPtr(s string) *string { return &s }

func TestSearchFiltersPhraseAndSorting(t *testing.T) {
	ctx := context.Background()
	svc, actor, _ := newTestService(t)
	_, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{
		Title: "Alpha", Type: "fact", Tags: []string{"one"}, Body: "shared memory topic Ａｌｐｈａ",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{
		Title: "Beta", Type: "note", Tags: []string{"two"}, Body: "shared memory topic Beta",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Full-width input is NFKC-normalized and matches.
	res, err := svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "Ａｌｐｈａ"})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Title != "Alpha" {
		t.Fatalf("full-width search: %v %+v", err, res)
	}
	// Phrase search.
	res, err = svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: `"memory topic Beta"`})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Title != "Beta" {
		t.Fatalf("phrase search: %v %+v", err, res)
	}
	// Type and tag filters.
	res, err = svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "shared", Type: "fact"})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Title != "Alpha" {
		t.Fatalf("type filter: %v %+v", err, res)
	}
	res, err = svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "shared", Tags: []string{"two"}})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Title != "Beta" {
		t.Fatalf("tag filter: %v %+v", err, res)
	}
	// Title sorting.
	res, err = svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "shared", Sort: "title"})
	if err != nil || len(res.Hits) != 2 || res.Hits[0].Title != "Alpha" || res.Hits[1].Title != "Beta" {
		t.Fatalf("title sort: %v %+v", err, res.Hits)
	}
	res, err = svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "shared", Sort: "updated"})
	if err != nil || len(res.Hits) != 2 {
		t.Fatalf("updated sort: %v %+v", err, res.Hits)
	}
	res, err = svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "Alpha nonexistent", Match: "any"})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Title != "Alpha" {
		t.Fatalf("match any: %v %+v", err, res.Hits)
	}
}

func TestConcurrentUpdateConflict(t *testing.T) {
	ctx := context.Background()
	svc, actor, _ := newTestService(t)
	page, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{Title: "Concurrent", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.UpdatePage(ctx, actor, "demo", page.ID, 1, model.UpdatePageInput{Summary: strPtr("winner")})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	success, conflicts := 0, 0
	for err := range errs {
		if err == nil {
			success++
			continue
		}
		var me *model.Error
		if errors.As(err, &me) && me.Code == model.CodeRevisionConflict {
			conflicts++
		} else {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("expected one success and one conflict, got %d/%d", success, conflicts)
	}
}

func TestPersistenceAndReindex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(dir + "/wiki.db")
	if err != nil {
		t.Fatal(err)
	}
	blobs, _ := blob.Open(dir + "/blobs")
	idx, err := search.Open(dir + "/search.bleve")
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, blobs, idx, Options{})
	if err := svc.EnsureIndex(ctx); err != nil {
		t.Fatal(err)
	}
	actor := model.Actor{Type: model.ActorAdmin, ID: "admin", Name: "admin", Admin: true}
	if _, err := svc.CreateProject(ctx, actor, "demo", "Demo", ""); err != nil {
		t.Fatal(err)
	}
	page, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{Title: "Persisted", Body: "永続化テスト"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddSource(ctx, actor, "demo", model.AddSourceInput{Title: "Source", Content: "source body"}); err != nil {
		t.Fatal(err)
	}
	idx.Close()
	st.Close()

	st, err = store.Open(dir + "/wiki.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	idx, err = search.Open(dir + "/search.bleve")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	svc = New(st, blobs, idx, Options{})
	if err := svc.EnsureIndex(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetPage(ctx, actor, "demo", page.ID, nil)
	if err != nil || got.Page.Title != "Persisted" {
		t.Fatalf("page not persisted: %v", err)
	}
	res, err := svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "永続化"})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("search after restart: %v %+v", err, res)
	}
	if _, err := svc.Reindex(ctx); err != nil {
		t.Fatal(err)
	}
	res, err = svc.SearchWiki(ctx, actor, "demo", model.SearchInput{Query: "永続化"})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("search after reindex: %v %+v", err, res)
	}
}

func TestReadTokenCannotWrite(t *testing.T) {
	ctx := context.Background()
	svc, admin, _ := newTestService(t)
	projects, _ := svc.ListProjects(ctx, admin)
	reader := model.Actor{Type: model.ActorToken, ID: "reader", Name: "reader", Grants: map[string]string{projects[0].ID: model.AccessRead}}
	page, err := svc.CreatePage(ctx, admin, "demo", model.CreatePageInput{Title: "Read Only", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetPage(ctx, reader, "demo", page.ID, nil); err != nil {
		t.Fatalf("read should be allowed: %v", err)
	}
	if _, err := svc.UpdatePage(ctx, reader, "demo", page.ID, 1, model.UpdatePageInput{Summary: strPtr("x")}); err == nil {
		t.Fatal("read token must not write")
	}
	if _, err := svc.SearchWiki(ctx, reader, "demo", model.SearchInput{Query: "body"}); err != nil {
		t.Fatalf("read search should be allowed: %v", err)
	}
	other := model.Actor{Type: model.ActorToken, ID: "other", Grants: map[string]string{}}
	if _, err := svc.GetPage(ctx, other, "demo", page.ID, nil); err == nil {
		t.Fatal("token without grants must be denied")
	}
}

func TestBatchUpdateDeleteAndLog(t *testing.T) {
	ctx := context.Background()
	svc, actor, _ := newTestService(t)
	p1, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{Title: "One", Body: "one"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := svc.CreatePage(ctx, actor, "demo", model.CreatePageInput{Title: "Two", Body: "two"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.ApplyChanges(ctx, actor, "demo", model.BatchInput{
		Operations: []model.BatchOperation{
			{Op: "update_page", OpID: "u1", Ref: p1.ID, ExpectedRevision: 1, Body: strPtr("one updated"), ChangeNote: "update"},
			{Op: "delete_page", OpID: "d2", Ref: p2.ID, ExpectedRevision: 1, Reason: "remove"},
		},
		Log: &model.LogInput{Kind: model.LogLint, Title: "batch fix", PageRefs: []string{p1.ID, p2.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) != 2 || res.Results[0].Revision != 2 || res.Results[1].Status != model.StatusDeleted || res.Log == nil {
		t.Fatalf("unexpected batch result: %+v", res)
	}
	updated, err := svc.GetPage(ctx, actor, "demo", p1.ID, nil)
	if err != nil || updated.Page.Body != "one updated" || len(updated.Outgoing) != 0 {
		t.Fatalf("update not applied: %v %+v", err, updated.Page)
	}
	// Duplicate targets in one batch are rejected atomically.
	_, err = svc.ApplyChanges(ctx, actor, "demo", model.BatchInput{
		Operations: []model.BatchOperation{
			{Op: "update_page", Ref: p1.ID, ExpectedRevision: 2, Summary: strPtr("a")},
			{Op: "update_page", Ref: p1.ID, ExpectedRevision: 2, Summary: strPtr("b")},
		},
	})
	if err == nil {
		t.Fatal("duplicate target should fail")
	}
	after, _ := svc.GetPage(ctx, actor, "demo", p1.ID, nil)
	if after.Page.Summary != "" || after.Page.Revision != 2 {
		t.Fatalf("failed batch must not change page: %+v", after.Page)
	}
}
