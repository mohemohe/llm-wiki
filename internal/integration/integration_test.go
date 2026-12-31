package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mohemohe/llm-wiki/internal/auth"
	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/httpapi"
	mcpserver "github.com/mohemohe/llm-wiki/internal/mcp"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/search"
	"github.com/mohemohe/llm-wiki/internal/store"
	"github.com/mohemohe/llm-wiki/internal/web"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

type testEnv struct {
	ts     *httptest.Server
	svc    *wiki.Service
	auth   *auth.Manager
	token  string
	web    *web.Web
	client *http.Client
}

func newEnv(t *testing.T) *testEnv {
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
	svc := wiki.New(st, blobs, idx, wiki.Options{})
	if err := svc.EnsureIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	authMgr := auth.New(st, time.Hour)
	if _, err := authMgr.InitAdmin(context.Background(), "admin", "password123"); err != nil {
		t.Fatal(err)
	}
	admin := model.Actor{Type: model.ActorAdmin, ID: "admin", Name: "admin", Admin: true}
	project, err := svc.CreateProject(context.Background(), admin, "demo", "Demo", "integration")
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := authMgr.CreateToken(context.Background(), "test-agent", map[string]string{project.ID: model.AccessWrite})
	if err != nil {
		t.Fatal(err)
	}
	api := &httpapi.API{Service: svc, Auth: authMgr}
	mcpServer := mcpserver.NewServer(svc)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, nil)
	webHandler, err := web.New(svc, authMgr, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", api.Handler())
	mux.Handle("/mcp", api.RequireToken(mcpHandler))
	mux.Handle("/", webHandler.Handler())
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return &testEnv{ts: ts, svc: svc, auth: authMgr, token: plain, web: webHandler, client: &http.Client{Timeout: 15 * time.Second}}
}

type bearerTransport struct{ token string }

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(clone)
}

func (e *testEnv) mcpSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: e.ts.URL + "/mcp", HTTPClient: &http.Client{Transport: &bearerTransport{token: e.token}, Timeout: 15 * time.Second},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect mcp: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String(), res.IsError
}

func TestMCPToolRoundTrip(t *testing.T) {
	env := newEnv(t)
	session := env.mcpSession(t)
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(tools.Tools) != 16 {
		t.Fatalf("expected 16 tools, got %d", len(tools.Tools))
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"wiki_search", "wiki_get_page", "wiki_apply_changes", "wiki_add_source", "wiki_lint"} {
		if !names[want] {
			t.Fatalf("missing tool %s", want)
		}
	}
	text, isErr := callTool(t, session, "wiki_list_projects", map[string]any{})
	if isErr || !strings.Contains(text, "demo") {
		t.Fatalf("wiki_list_projects failed: %v %s", isErr, text)
	}
	text, isErr = callTool(t, session, "wiki_get_schema", map[string]any{"project": "demo"})
	if isErr || !strings.Contains(text, "ワークフロー") {
		t.Fatalf("wiki_get_schema failed: %v %s", isErr, text)
	}
	// Create a page through MCP.
	text, isErr = callTool(t, session, "wiki_create_page", map[string]any{
		"project": "demo", "title": "メモリ設計", "body": "設定した内容を共有する。[[未作成]]", "summary": "共有記憶",
	})
	if isErr {
		t.Fatalf("create page failed: %s", text)
	}
	var page model.Page
	if err := json.Unmarshal([]byte(text), &page); err != nil {
		t.Fatalf("decode page: %v: %s", err, text)
	}
	if page.ID == "" || page.Revision != 1 {
		t.Fatalf("unexpected page: %+v", page)
	}
	// Search via MCP.
	text, isErr = callTool(t, session, "wiki_search", map[string]any{"project": "demo", "query": "設定する"})
	if isErr {
		t.Fatalf("search failed: %s", text)
	}
	var sr model.SearchResult
	if err := json.Unmarshal([]byte(text), &sr); err != nil {
		t.Fatalf("decode search: %v: %s", err, text)
	}
	if len(sr.Hits) == 0 || sr.Hits[0].ID != page.ID {
		t.Fatalf("search missed page: %+v", sr)
	}
	// Conflict must be reported as a tool error with current revision.
	text, isErr = callTool(t, session, "wiki_update_page", map[string]any{
		"project": "demo", "ref": page.ID, "expected_revision": 99, "summary": "stale",
	})
	if !isErr || !strings.Contains(text, model.CodeRevisionConflict) {
		t.Fatalf("expected revision conflict, got isErr=%v text=%s", isErr, text)
	}
	// Update correctly.
	text, isErr = callTool(t, session, "wiki_update_page", map[string]any{
		"project": "demo", "ref": page.ID, "expected_revision": 1, "summary": "更新済み",
	})
	if isErr {
		t.Fatalf("update failed: %s", text)
	}
	// Batch create + link.
	text, isErr = callTool(t, session, "wiki_apply_changes", map[string]any{
		"project": "demo",
		"operations": []map[string]any{
			{"op": "create_page", "op_id": "new", "title": "未作成", "body": "Back to [[メモリ設計]] and [[存在しない]]"},
		},
		"log": map[string]any{"kind": "ingest", "title": "mcp ingest", "page_refs": []string{"未作成"}},
	})
	if isErr {
		t.Fatalf("batch failed: %s", text)
	}
	text, isErr = callTool(t, session, "wiki_get_page", map[string]any{"project": "demo", "ref": page.ID})
	if isErr {
		t.Fatalf("get page failed: %s", text)
	}
	var detail model.PageDetail
	if err := json.Unmarshal([]byte(text), &detail); err != nil {
		t.Fatalf("decode detail: %v: %s", err, text)
	}
	if len(detail.Backlinks) != 1 {
		t.Fatalf("expected backlink, got %+v", detail.Backlinks)
	}
	text, isErr = callTool(t, session, "wiki_list_pages", map[string]any{"project": "demo"})
	if isErr || !strings.Contains(text, "メモリ設計") {
		t.Fatalf("list pages failed: %v %s", isErr, text)
	}
	text, isErr = callTool(t, session, "wiki_history", map[string]any{"project": "demo", "ref": page.ID, "diff_from": 1, "diff_to": 2})
	if isErr || !strings.Contains(text, "entries") {
		t.Fatalf("history failed: %v %s", isErr, text)
	}
	text, isErr = callTool(t, session, "wiki_append_log", map[string]any{
		"project": "demo", "kind": "query", "title": "mcp query", "page_refs": []string{page.ID},
	})
	if isErr {
		t.Fatalf("append log failed: %s", text)
	}
	text, isErr = callTool(t, session, "wiki_read_log", map[string]any{"project": "demo"})
	if isErr || !strings.Contains(text, "mcp query") {
		t.Fatalf("read log failed: %v %s", isErr, text)
	}
	// Source add + read + lint + delete/restore.
	text, isErr = callTool(t, session, "wiki_add_source", map[string]any{
		"project": "demo", "title": "raw note", "content": "分散ホストの記憶を一か所で共有する。",
	})
	if isErr {
		t.Fatalf("add source failed: %s", text)
	}
	var src model.Source
	if err := json.Unmarshal([]byte(text), &src); err != nil {
		t.Fatalf("decode source: %v: %s", err, text)
	}
	text, isErr = callTool(t, session, "wiki_get_source", map[string]any{"project": "demo", "id": src.ID})
	if isErr || !strings.Contains(text, "一か所") {
		t.Fatalf("get source failed: %v %s", isErr, text)
	}
	text, isErr = callTool(t, session, "wiki_lint", map[string]any{"project": "demo"})
	if isErr || !strings.Contains(text, "unresolved_link") {
		t.Fatalf("lint failed: %v %s", isErr, text)
	}
	text, isErr = callTool(t, session, "wiki_delete_page", map[string]any{
		"project": "demo", "ref": page.ID, "expected_revision": 2, "reason": "test",
	})
	if isErr {
		t.Fatalf("delete failed: %s", text)
	}
	var deleted model.Page
	if err := json.Unmarshal([]byte(text), &deleted); err != nil || deleted.Revision != 3 {
		t.Fatalf("decode delete: %v %s", err, text)
	}
	text, isErr = callTool(t, session, "wiki_restore_page", map[string]any{
		"project": "demo", "ref": page.ID, "expected_revision": 3,
	})
	if isErr {
		t.Fatalf("restore failed: %s", text)
	}
}

func TestWebUILoginAndEdit(t *testing.T) {
	env := newEnv(t)
	jar := &cookieJar{}
	client := &http.Client{Jar: jar, Timeout: 15 * time.Second}
	resp, err := client.Get(env.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "LLM Wiki") {
		t.Fatalf("login page: %d", resp.StatusCode)
	}
	resp, err = client.PostForm(env.ts.URL+"/login", url.Values{"username": {"admin"}, "password": {"password123"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Demo") {
		t.Fatalf("dashboard after login: %d %s", resp.StatusCode, string(body)[:min(200, len(body))])
	}
	csrf := extractCSRF(string(body))
	if csrf == "" {
		t.Fatal("csrf token not found")
	}
	// Create a page via WebUI form.
	resp, err = client.PostForm(env.ts.URL+"/p/demo/pages", url.Values{
		"csrf": {csrf}, "title": {"Web Page"}, "body": {"Hello [[web]]"}, "type": {"note"}, "summary": {"web created"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Web Page") {
		t.Fatalf("create page via web: %d %s", resp.StatusCode, string(body)[:min(300, len(body))])
	}
}

func TestWebUIPagesRender(t *testing.T) {
	env := newEnv(t)
	admin := model.Actor{Type: model.ActorAdmin, ID: "admin", Name: "admin", Admin: true}
	ctx := context.Background()
	src, err := env.svc.AddSource(ctx, admin, "demo", model.AddSourceInput{Title: "Raw", Content: "raw content"})
	if err != nil {
		t.Fatal(err)
	}
	page, err := env.svc.CreatePage(ctx, admin, "demo", model.CreatePageInput{
		Title: "Render Test", Summary: "summary", Body: "body [[Render Test]]", SourceIDs: []string{src.ID}, Tags: []string{"tag"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.UpdatePage(ctx, admin, "demo", page.ID, 1, model.UpdatePageInput{Body: strPtr("updated body")}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AppendLog(ctx, admin, "demo", model.LogInput{Kind: model.LogIngest, Title: "seed", Body: "seed log", PageRefs: []string{page.ID}}); err != nil {
		t.Fatal(err)
	}
	jar := &cookieJar{}
	client := &http.Client{Jar: jar, Timeout: 15 * time.Second}
	resp, err := client.PostForm(env.ts.URL+"/login", url.Values{"username": {"admin"}, "password": {"password123"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	csrf := extractCSRF(string(body))
	if csrf == "" {
		t.Fatal("no csrf")
	}
	paths := []string{
		"/", "/p/demo", "/p/demo/search?q=updated&kind=page", "/p/demo/pages/new",
		"/p/demo/pages/" + url.PathEscape(page.Slug), "/p/demo/pages/" + url.PathEscape(page.Slug) + "/edit",
		"/p/demo/pages/" + url.PathEscape(page.Slug) + "/history?from=1&to=2",
		"/p/demo/sources", "/p/demo/sources/" + src.ID, "/p/demo/sources/" + src.ID + "/download",
		"/p/demo/log", "/p/demo/lint", "/p/demo/settings", "/tokens", "/account",
	}
	for _, path := range paths {
		resp, err := client.Get(env.ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: status %d: %s", path, resp.StatusCode, string(b)[:min(300, len(b))])
		}
		if strings.Contains(string(b), "template error") {
			t.Fatalf("GET %s: template error", path)
		}
	}
	resp, err = client.Get(env.ts.URL + "/p/demo/pages/does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 404 || !strings.Contains(string(b), "ページが見つかりません") {
		t.Fatalf("not found page: %d", resp.StatusCode)
	}
	// Edit form update.
	resp, err = client.PostForm(env.ts.URL+"/p/demo/pages/"+url.PathEscape(page.Slug)+"/edit", url.Values{
		"csrf": {csrf}, "expected_revision": {"2"}, "title": {"Render Test"}, "slug": {page.Slug},
		"type": {"note"}, "summary": {"summary2"}, "body": {"new body"}, "tags": {"tag, tag2"}, "source_ids": {src.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "summary2") {
		t.Fatalf("edit update: %d", resp.StatusCode)
	}
	// Stale edit must render a conflict warning, not overwrite.
	resp, err = client.PostForm(env.ts.URL+"/p/demo/pages/"+url.PathEscape(page.Slug)+"/edit", url.Values{
		"csrf": {csrf}, "expected_revision": {"2"}, "title": {"Stale"}, "slug": {page.Slug},
		"type": {"note"}, "summary": {"stale"}, "body": {"stale body"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "競合が発生しました") {
		t.Fatalf("conflict page: %d", resp.StatusCode)
	}
	// Token creation through the WebUI.
	projects, _ := env.svc.ListProjects(ctx, admin)
	resp, err = client.PostForm(env.ts.URL+"/tokens", url.Values{
		"csrf": {csrf}, "name": {"web-token"}, "grant_" + projects[0].ID: {"1"}, "access_" + projects[0].ID: {"write"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "llmw_") {
		t.Fatalf("token creation page: %d", resp.StatusCode)
	}
	// Markdown preview endpoint used by the editor.
	previewReq, _ := http.NewRequest("POST", env.ts.URL+"/preview", strings.NewReader(url.Values{"body": {"Hi [[Render Test]]"}, "project": {"demo"}}.Encode()))
	previewReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	previewReq.Header.Set("X-CSRF-Token", csrf)
	resp, err = client.Do(previewReq)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "/p/demo/pages/render-test") {
		t.Fatalf("preview: %d %s", resp.StatusCode, b)
	}
	// Source upload through the WebUI form.
	var upload bytes.Buffer
	mw := multipart.NewWriter(&upload)
	_ = mw.WriteField("csrf", csrf)
	_ = mw.WriteField("title", "Web Upload")
	fw, _ := mw.CreateFormFile("file", "web-upload.md")
	_, _ = fw.Write([]byte("web upload body 共有"))
	mw.Close()
	uploadReq, _ := http.NewRequest("POST", env.ts.URL+"/p/demo/sources", &upload)
	uploadReq.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err = client.Do(uploadReq)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "Web Upload") {
		t.Fatalf("web source upload: %d %s", resp.StatusCode, b)
	}
	// Delete, restore, and revert through the WebUI.
	resp, err = client.PostForm(env.ts.URL+"/p/demo/pages/"+url.PathEscape(page.Slug)+"/delete", url.Values{
		"csrf": {csrf}, "expected_revision": {"3"}, "reason": {"web delete"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "ページを削除しました") {
		t.Fatalf("web delete: %d", resp.StatusCode)
	}
	resp, err = client.PostForm(env.ts.URL+"/p/demo/pages/"+url.PathEscape(page.Slug)+"/restore", url.Values{
		"csrf": {csrf}, "expected_revision": {"4"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "ページを復元しました") {
		t.Fatalf("web restore: %d", resp.StatusCode)
	}
	resp, err = client.PostForm(env.ts.URL+"/p/demo/pages/"+url.PathEscape(page.Slug)+"/revert", url.Values{
		"csrf": {csrf}, "expected_revision": {"5"}, "target_revision": {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "過去のリビジョンに戻しました") {
		t.Fatalf("web revert: %d", resp.StatusCode)
	}
}

func TestRESTAPI(t *testing.T) {
	env := newEnv(t)
	base := env.ts.URL
	do := func(method, path string, body io.Reader, contentType string) (*http.Response, string) {
		req, err := http.NewRequest(method, base+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+env.token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}
	resp, body := do("POST", "/api/v1/projects/demo/pages", strings.NewReader(`{"title":"API Page","body":"API body [[Other]]","summary":"api"}`), "application/json")
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var page model.Page
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatal(err)
	}
	resp, body = do("PATCH", "/api/v1/projects/demo/pages/"+url.PathEscape(page.Slug), strings.NewReader(`{"expected_revision":1,"summary":"patched","tags":["a","b"]}`), "application/json")
	if resp.StatusCode != 200 {
		t.Fatalf("patch: %d %s", resp.StatusCode, body)
	}
	var updated model.Page
	_ = json.Unmarshal([]byte(body), &updated)
	if updated.Revision != 2 || len(updated.Tags) != 2 || updated.Summary != "patched" {
		t.Fatalf("unexpected patch result: %+v", updated)
	}
	resp, body = do("PATCH", "/api/v1/projects/demo/pages/"+url.PathEscape(page.Slug), strings.NewReader(`{"expected_revision":1,"summary":"stale"}`), "application/json")
	if resp.StatusCode != 409 || !strings.Contains(body, model.CodeRevisionConflict) {
		t.Fatalf("conflict: %d %s", resp.StatusCode, body)
	}
	// Multipart source upload.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("title", "Uploaded")
	fw, _ := mw.CreateFormFile("file", "notes.md")
	_, _ = fw.Write([]byte("# Notes\n\nuploaded body 共有"))
	mw.Close()
	resp, body = do("POST", "/api/v1/projects/demo/sources", &buf, mw.FormDataContentType())
	if resp.StatusCode != 201 {
		t.Fatalf("upload source: %d %s", resp.StatusCode, body)
	}
	var src model.Source
	_ = json.Unmarshal([]byte(body), &src)
	resp, body = do("GET", "/api/v1/projects/demo/sources/"+src.ID+"/content", nil, "")
	if resp.StatusCode != 200 || !strings.Contains(body, "uploaded body") {
		t.Fatalf("source content: %d %s", resp.StatusCode, body)
	}
	resp, body = do("GET", "/api/v1/projects/demo/search?q="+url.QueryEscape("共有")+"&kind=source", nil, "")
	if resp.StatusCode != 200 || !strings.Contains(body, "Uploaded") {
		t.Fatalf("search source: %d %s", resp.StatusCode, body)
	}
	resp, body = do("DELETE", "/api/v1/projects/demo/pages/"+url.PathEscape(page.Slug)+"?expected_revision=2&reason=api", nil, "")
	if resp.StatusCode != 200 {
		t.Fatalf("delete: %d %s", resp.StatusCode, body)
	}
	var deleted model.Page
	_ = json.Unmarshal([]byte(body), &deleted)
	if deleted.Status != model.StatusDeleted || deleted.Revision != 3 {
		t.Fatalf("unexpected delete: %+v", deleted)
	}
	resp, body = do("POST", "/api/v1/projects/demo/pages/"+url.PathEscape(page.Slug)+"/restore", strings.NewReader(`{"expected_revision":3}`), "application/json")
	if resp.StatusCode != 200 || !strings.Contains(body, `"status":"active"`) {
		t.Fatalf("restore: %d %s", resp.StatusCode, body)
	}
	// Missing auth.
	resp, _ = http.Get(base + "/api/v1/projects")
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func strPtr(s string) *string { return &s }

func extractCSRF(html string) string {
	const marker = `name="csrf-token" content="`
	i := strings.Index(html, marker)
	if i < 0 {
		return ""
	}
	rest := html[i+len(marker):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return ""
	}
	return rest[:j]
}

type cookieJar struct {
	cookies []*http.Cookie
}

func (j *cookieJar) SetCookies(_ *url.URL, cookies []*http.Cookie) {
	j.cookies = append(j.cookies, cookies...)
}

func (j *cookieJar) Cookies(_ *url.URL) []*http.Cookie {
	return j.cookies
}
