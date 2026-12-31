package web

import (
	"crypto/subtle"
	"embed"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mohemohe/llm-wiki/internal/auth"
	"github.com/mohemohe/llm-wiki/internal/markdown"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

//go:embed templates.html static/*
var assets embed.FS

type Web struct {
	Service       *wiki.Service
	Auth          *auth.Manager
	Logger        *slog.Logger
	SecureCookies bool
	tpl           *template.Template
	staticFS      fs.FS
	loginMu       sync.Mutex
	loginAttempts map[string][]time.Time
}

func New(svc *wiki.Service, authMgr *auth.Manager, logger *slog.Logger, secureCookies bool) (*Web, error) {
	if logger == nil {
		logger = slog.Default()
	}
	funcs := template.FuncMap{
		"fmtTime": func(v any) string {
			var t time.Time
			switch x := v.(type) {
			case time.Time:
				t = x
			case *time.Time:
				if x != nil {
					t = *x
				}
			}
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		"join": strings.Join,
		"highlight": func(text, query string) template.HTML {
			return highlightSnippet(text, query)
		},
	}
	tpl, err := template.New("root").Funcs(funcs).ParseFS(assets, "templates.html")
	if err != nil {
		return nil, err
	}
	staticFS, err := fs.Sub(assets, "static")
	if err != nil {
		return nil, err
	}
	return &Web{Service: svc, Auth: authMgr, Logger: logger, SecureCookies: secureCookies, tpl: tpl, staticFS: staticFS, loginAttempts: map[string][]time.Time{}}, nil
}

func highlightSnippet(text, query string) template.HTML {
	escaped := template.HTMLEscapeString(text)
	var terms []string
	seen := map[string]bool{}
	for _, raw := range strings.Fields(query) {
		term := strings.Trim(raw, `"`)
		if term == "" {
			continue
		}
		term = template.HTMLEscapeString(term)
		if !seen[term] {
			seen[term] = true
			terms = append(terms, term)
		}
	}
	if len(terms) == 0 {
		return template.HTML(escaped)
	}
	// Longer terms first so that overlapping terms are highlighted sensibly.
	sort.Slice(terms, func(i, j int) bool { return len(terms[i]) > len(terms[j]) })
	quoted := make([]string, len(terms))
	for i, t := range terms {
		quoted[i] = regexp.QuoteMeta(t)
	}
	re, err := regexp.Compile(`(?i)` + strings.Join(quoted, "|"))
	if err != nil {
		return template.HTML(escaped)
	}
	return template.HTML(re.ReplaceAllStringFunc(escaped, func(m string) string {
		return "<mark>" + m + "</mark>"
	}))
}

func (w *Web) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", w.loginPage)
	mux.HandleFunc("POST /login", w.loginPost)
	mux.HandleFunc("POST /logout", w.withAuth(w.logout))
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(w.staticFS))))

	mux.HandleFunc("GET /{$}", w.withAuth(w.dashboard))
	mux.HandleFunc("POST /projects", w.withAuth(w.createProject))
	mux.HandleFunc("GET /p/{project}", w.withAuth(w.projectHome))
	mux.HandleFunc("GET /p/{project}/search", w.withAuth(w.search))
	mux.HandleFunc("GET /p/{project}/pages/new", w.withAuth(w.newPage))
	mux.HandleFunc("POST /p/{project}/pages", w.withAuth(w.createPage))
	mux.HandleFunc("GET /p/{project}/pages/{ref}", w.withAuth(w.pageView))
	mux.HandleFunc("GET /p/{project}/pages/{ref}/edit", w.withAuth(w.editPage))
	mux.HandleFunc("POST /p/{project}/pages/{ref}/edit", w.withAuth(w.updatePage))
	mux.HandleFunc("POST /p/{project}/pages/{ref}/delete", w.withAuth(w.deletePage))
	mux.HandleFunc("POST /p/{project}/pages/{ref}/restore", w.withAuth(w.restorePage))
	mux.HandleFunc("GET /p/{project}/pages/{ref}/history", w.withAuth(w.history))
	mux.HandleFunc("POST /p/{project}/pages/{ref}/revert", w.withAuth(w.revert))
	mux.HandleFunc("GET /p/{project}/sources", w.withAuth(w.sources))
	mux.HandleFunc("POST /p/{project}/sources", w.withAuth(w.addSource))
	mux.HandleFunc("GET /p/{project}/sources/{id}", w.withAuth(w.sourceView))
	mux.HandleFunc("GET /p/{project}/sources/{id}/download", w.withAuth(w.sourceDownload))
	mux.HandleFunc("GET /p/{project}/log", w.withAuth(w.logPage))
	mux.HandleFunc("POST /p/{project}/log", w.withAuth(w.appendLog))
	mux.HandleFunc("GET /p/{project}/lint", w.withAuth(w.lint))
	mux.HandleFunc("GET /p/{project}/settings", w.withAuth(w.settings))
	mux.HandleFunc("POST /p/{project}/settings", w.withAuth(w.updateSettings))
	mux.HandleFunc("POST /p/{project}/schema", w.withAuth(w.updateSchema))
	mux.HandleFunc("GET /tokens", w.withAuth(w.tokens))
	mux.HandleFunc("POST /tokens", w.withAuth(w.createToken))
	mux.HandleFunc("POST /tokens/{id}/revoke", w.withAuth(w.revokeToken))
	mux.HandleFunc("GET /account", w.withAuth(w.account))
	mux.HandleFunc("POST /account/password", w.withAuth(w.changePassword))
	mux.HandleFunc("POST /preview", w.withAuth(w.preview))
	return mux
}

func (w *Web) withAuth(next func(http.ResponseWriter, *http.Request, auth.Session)) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		sess, err := w.session(r)
		if err != nil {
			w.redirectLogin(rw, r)
			return
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(rw, r.Body, w.Service.MaxUploadBytes+(2<<20))
			ct := r.Header.Get("Content-Type")
			var perr error
			if strings.HasPrefix(ct, "multipart/form-data") {
				perr = r.ParseMultipartForm(1 << 20)
				if r.MultipartForm != nil {
					defer r.MultipartForm.RemoveAll()
				}
			} else {
				perr = r.ParseForm()
			}
			if perr != nil {
				w.renderError(rw, r, http.StatusBadRequest, model.ErrValidation("フォームを読み込めませんでした: "+perr.Error()), &sess)
				return
			}
			token := r.FormValue("csrf")
			if token == "" {
				token = r.Header.Get("X-CSRF-Token")
			}
			if subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRF)) != 1 {
				w.renderError(rw, r, http.StatusForbidden, model.NewError(model.CodeForbidden, "CSRF トークンが無効です", http.StatusForbidden, nil), &sess)
				return
			}
		}
		next(rw, r, sess)
	}
}

func (w *Web) session(r *http.Request) (auth.Session, error) {
	c, err := r.Cookie(auth.SessionCookieName)
	if err != nil {
		return auth.Session{}, model.ErrUnauthenticated("")
	}
	return w.Auth.GetSession(r.Context(), c.Value)
}

func (w *Web) setSessionCookie(rw http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(rw, &http.Cookie{
		Name: auth.SessionCookieName, Value: token, Path: "/", Expires: expires, MaxAge: int(time.Until(expires).Seconds()),
		HttpOnly: true, Secure: w.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
}

func (w *Web) clearSessionCookie(rw http.ResponseWriter) {
	http.SetCookie(rw, &http.Cookie{Name: auth.SessionCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: w.SecureCookies, SameSite: http.SameSiteLaxMode})
}

func (w *Web) redirectLogin(rw http.ResponseWriter, r *http.Request) {
	http.Redirect(rw, r, "/login", http.StatusSeeOther)
}

func (w *Web) render(rw http.ResponseWriter, r *http.Request, name string, data map[string]any, sess *auth.Session) {
	if data == nil {
		data = map[string]any{}
	}
	if sess != nil {
		data["User"] = sess.User
		data["CSRF"] = sess.CSRF
	}
	if _, ok := data["Title"]; !ok {
		data["Title"] = "LLM Wiki"
	}
	if _, ok := data["Notice"]; !ok {
		data["Notice"] = r.URL.Query().Get("notice")
	}
	if err := w.tpl.ExecuteTemplate(rw, name, data); err != nil {
		w.Logger.Error("render template", "template", name, "error", err)
		http.Error(rw, "template error", http.StatusInternalServerError)
	}
}

func (w *Web) renderError(rw http.ResponseWriter, r *http.Request, status int, err error, sess *auth.Session) {
	me := model.AsError(err)
	if me == nil {
		me = model.InternalError(nil)
	}
	if me.Status == 0 {
		me.Status = status
	}
	if sess == nil {
		http.Error(rw, me.Message, me.Status)
		return
	}
	rw.WriteHeader(me.Status)
	w.render(rw, r, "error", map[string]any{"Title": "エラー", "ErrorMessage": me.Message}, sess)
}

func (w *Web) adminActor(r *http.Request, sess auth.Session) model.Actor {
	return w.Auth.AdminActor(r.Context(), sess.User)
}

func (w *Web) markdownHTML(projectSlug, body string) template.HTML {
	html := markdown.Render(body, func(target string) string {
		return "/p/" + url.PathEscape(projectSlug) + "/pages/" + url.PathEscape(model.LinkTarget(target))
	})
	return template.HTML(html)
}

func (w *Web) findProject(r *http.Request, sess auth.Session, slug string) (model.ProjectAccess, error) {
	projects, err := w.Service.ListProjects(r.Context(), w.adminActor(r, sess))
	if err != nil {
		return model.ProjectAccess{}, err
	}
	for _, p := range projects {
		if p.Slug == slug {
			return p, nil
		}
	}
	return model.ProjectAccess{}, model.ErrNotFound("project not found: " + slug)
}

func (w *Web) loginPage(rw http.ResponseWriter, r *http.Request) {
	if _, err := w.session(r); err == nil {
		http.Redirect(rw, r, "/", http.StatusSeeOther)
		return
	}
	w.render(rw, r, "login", map[string]any{"Title": "ログイン"}, nil)
}

func (w *Web) loginAllowed(ip string) bool {
	w.loginMu.Lock()
	defer w.loginMu.Unlock()
	cutoff := time.Now().Add(-5 * time.Minute)
	attempts := w.loginAttempts[ip]
	kept := attempts[:0]
	for _, t := range attempts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	w.loginAttempts[ip] = kept
	return len(kept) < 10
}

func (w *Web) recordLoginFailure(ip string) {
	w.loginMu.Lock()
	defer w.loginMu.Unlock()
	w.loginAttempts[ip] = append(w.loginAttempts[ip], time.Now())
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func (w *Web) loginPost(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		w.render(rw, r, "login", map[string]any{"Title": "ログイン", "Error": "フォームを読み込めませんでした"}, nil)
		return
	}
	username := r.FormValue("username")
	ip := clientIP(r)
	if !w.loginAllowed(ip) {
		w.render(rw, r, "login", map[string]any{"Title": "ログイン", "Error": "ログイン試行が多すぎます。しばらく待ってください。", "Username": username}, nil)
		return
	}
	user, err := w.Auth.Authenticate(r.Context(), username, r.FormValue("password"))
	if err != nil {
		w.recordLoginFailure(ip)
		w.render(rw, r, "login", map[string]any{"Title": "ログイン", "Error": "ユーザー名またはパスワードが違います。", "Username": username}, nil)
		return
	}
	token, _, expires, err := w.Auth.CreateSession(r.Context(), user.ID)
	if err != nil {
		w.render(rw, r, "login", map[string]any{"Title": "ログイン", "Error": "セッションを作成できませんでした。", "Username": username}, nil)
		return
	}
	w.setSessionCookie(rw, token, expires)
	http.Redirect(rw, r, "/", http.StatusSeeOther)
}

func (w *Web) logout(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	if c, err := r.Cookie(auth.SessionCookieName); err == nil {
		_ = w.Auth.DeleteSession(r.Context(), c.Value)
	}
	w.clearSessionCookie(rw)
	http.Redirect(rw, r, "/login", http.StatusSeeOther)
}

func (w *Web) dashboard(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	projects, err := w.Service.ListProjects(r.Context(), w.adminActor(r, sess))
	if err != nil {
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	w.render(rw, r, "dashboard", map[string]any{"Title": "プロジェクト", "Projects": projects}, &sess)
}

func (w *Web) createProject(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	p, err := w.Service.CreateProject(r.Context(), w.adminActor(r, sess), r.FormValue("slug"), r.FormValue("name"), r.FormValue("description"))
	if err != nil {
		projects, _ := w.Service.ListProjects(r.Context(), w.adminActor(r, sess))
		w.render(rw, r, "dashboard", map[string]any{"Title": "プロジェクト", "Projects": projects, "Error": model.AsError(err).Message}, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(p.Slug)+"?notice="+url.QueryEscape("プロジェクトを作成しました"), http.StatusSeeOther)
}

type pageGroup struct {
	Type  string
	Pages []model.PageSummary
}

func (w *Web) projectHome(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	var allPages []model.PageSummary
	totalPages := 0
	for offset := 0; ; {
		batch, err := w.Service.ListPages(r.Context(), w.adminActor(r, sess), project.Slug, model.ListPagesInput{Limit: 200, Offset: offset})
		if err != nil {
			w.renderError(rw, r, 500, err, &sess)
			return
		}
		allPages = append(allPages, batch.Pages...)
		totalPages = batch.Total
		offset += len(batch.Pages)
		if len(batch.Pages) == 0 || offset >= batch.Total {
			break
		}
	}
	var groups []pageGroup
	for _, p := range allPages {
		if len(groups) == 0 || groups[len(groups)-1].Type != p.Type {
			groups = append(groups, pageGroup{Type: p.Type})
		}
		groups[len(groups)-1].Pages = append(groups[len(groups)-1].Pages, p)
	}
	logs, _ := w.Service.ReadLog(r.Context(), w.adminActor(r, sess), project.Slug, "", 8, 0)
	lint, _ := w.Service.Lint(r.Context(), w.adminActor(r, sess), project.Slug)
	findings := lint.Findings
	if len(findings) > 5 {
		findings = findings[:5]
	}
	w.render(rw, r, "project", map[string]any{
		"Title": project.Name, "Project": project.Project, "Groups": groups, "Logs": logs.Entries,
		"LintFindings": findings, "FindingCount": len(lint.Findings), "PageCount": totalPages,
		"SourceCount": project.Stats.Sources,
	}, &sess)
}

func (w *Web) search(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	q := r.URL.Query().Get("q")
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		kind = "page"
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	res, err := w.Service.SearchWiki(r.Context(), w.adminActor(r, sess), project.Slug, model.SearchInput{Query: q, Kind: kind, Limit: 50, Offset: offset})
	if err != nil {
		me := model.AsError(err)
		if me.Code == model.CodeValidation && strings.Contains(me.Message, "query is required") {
			w.render(rw, r, "search", map[string]any{"Title": "検索", "Project": project.Project, "Query": q, "Kind": kind, "Result": model.SearchResult{}}, &sess)
			return
		}
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	nextURL, prevURL := "", ""
	if int(res.Total) > offset+len(res.Hits) {
		nextURL = searchURL(project.Slug, q, kind, offset+len(res.Hits))
	}
	if offset > 0 {
		prev := offset - 50
		if prev < 0 {
			prev = 0
		}
		prevURL = searchURL(project.Slug, q, kind, prev)
	}
	w.render(rw, r, "search", map[string]any{
		"Title": "検索", "Project": project.Project, "Query": q, "Kind": kind, "Result": res,
		"NextURL": nextURL, "PrevURL": prevURL,
	}, &sess)
}

func searchURL(project, q, kind string, offset int) string {
	v := url.Values{}
	v.Set("q", q)
	v.Set("kind", kind)
	v.Set("offset", strconv.Itoa(offset))
	return "/p/" + url.PathEscape(project) + "/search?" + v.Encode()
}

func (w *Web) newPage(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	sources, _ := w.Service.ListSources(r.Context(), w.adminActor(r, sess), project.Slug)
	form := map[string]string{
		"title": "", "slug": r.URL.Query().Get("slug"), "type": "note", "summary": "", "body": "", "tags": "", "change_note": "",
	}
	w.renderPageForm(rw, r, &sess, project.Project, nil, "new", "/p/"+url.PathEscape(project.Slug)+"/pages", form, sources, nil, "")
}

func (w *Web) renderPageForm(rw http.ResponseWriter, r *http.Request, sess *auth.Session, project model.Project, page *model.Page, mode, action string, form map[string]string, sources []model.Source, conflict *model.Page, errMsg string) {
	selected := map[string]bool{}
	if page != nil {
		for _, id := range page.SourceIDs {
			selected[id] = true
		}
	}
	data := map[string]any{
		"Title": "ページ編集", "Project": project, "Page": page, "Mode": mode, "Action": action, "Form": form,
		"Sources": sources, "SelectedSources": selected, "Error": errMsg,
	}
	if conflict != nil {
		data["Conflict"] = conflict
		if submitted, ok := form["body"]; ok {
			data["ConflictDiff"] = markdown.LineDiff(conflict.Body, submitted)
		}
	}
	w.render(rw, r, "page_form", data, sess)
}

func parseTagsForm(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

func formSourceIDs(r *http.Request) []string {
	vals := r.Form["source_ids"]
	if vals == nil {
		return []string{}
	}
	return vals
}

func (w *Web) createPage(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	form := map[string]string{
		"title": r.FormValue("title"), "slug": r.FormValue("slug"), "type": r.FormValue("type"),
		"summary": r.FormValue("summary"), "body": r.FormValue("body"), "tags": r.FormValue("tags"),
		"change_note": r.FormValue("change_note"),
	}
	page, err := w.Service.CreatePage(r.Context(), w.adminActor(r, sess), project.Slug, model.CreatePageInput{
		Title: form["title"], Slug: form["slug"], Type: form["type"], Summary: form["summary"], Body: form["body"],
		Tags: parseTagsForm(form["tags"]), SourceIDs: formSourceIDs(r), ChangeNote: form["change_note"],
	})
	if err != nil {
		sources, _ := w.Service.ListSources(r.Context(), w.adminActor(r, sess), project.Slug)
		// Keep the user's source selection by building a temporary page.
		tmp := &model.Page{SourceIDs: formSourceIDs(r), Title: form["title"]}
		w.renderPageForm(rw, r, &sess, project.Project, tmp, "new", "/p/"+url.PathEscape(project.Slug)+"/pages", form, sources, nil, model.AsError(err).Message)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/pages/"+url.PathEscape(page.Slug)+"?notice="+url.QueryEscape("ページを作成しました"), http.StatusSeeOther)
}

func (w *Web) pageView(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	detail, err := w.Service.GetPage(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), nil)
	if err != nil {
		me := model.AsError(err)
		if me.Code == model.CodeNotFound {
			rw.WriteHeader(http.StatusNotFound)
			newURL := "/p/" + url.PathEscape(project.Slug) + "/pages/new?slug=" + url.QueryEscape(model.LinkTarget(r.PathValue("ref")))
			w.render(rw, r, "not_found", map[string]any{"Title": "ページが見つかりません", "Project": project.Project, "Ref": r.PathValue("ref"), "NewPageURL": newURL}, &sess)
			return
		}
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	w.render(rw, r, "page_view", map[string]any{
		"Title": detail.Page.Title, "Project": project.Project, "Detail": detail, "HTML": w.markdownHTML(project.Slug, detail.Page.Body),
	}, &sess)
}

func (w *Web) editPage(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	detail, err := w.Service.GetPage(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), nil)
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	if detail.Page.Status == model.StatusDeleted {
		w.renderError(rw, r, 409, model.ErrValidation("削除済みページは編集できません。先に復元してください。"), &sess)
		return
	}
	sources, _ := w.Service.ListSources(r.Context(), w.adminActor(r, sess), project.Slug)
	form := map[string]string{
		"title": detail.Page.Title, "slug": detail.Page.Slug, "type": detail.Page.Type, "summary": detail.Page.Summary,
		"body": detail.Page.Body, "tags": strings.Join(detail.Page.Tags, ", "), "change_note": "",
		"expected_revision": strconv.Itoa(detail.Page.Revision),
	}
	action := "/p/" + url.PathEscape(project.Slug) + "/pages/" + url.PathEscape(detail.Page.Slug) + "/edit"
	w.renderPageForm(rw, r, &sess, project.Project, &detail.Page, "edit", action, form, sources, nil, "")
}

func (w *Web) updatePage(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	expected, _ := strconv.Atoi(r.FormValue("expected_revision"))
	form := map[string]string{
		"title": r.FormValue("title"), "slug": r.FormValue("slug"), "type": r.FormValue("type"),
		"summary": r.FormValue("summary"), "body": r.FormValue("body"), "tags": r.FormValue("tags"),
		"change_note": r.FormValue("change_note"), "expected_revision": strconv.Itoa(expected),
	}
	title, typ, summary, body := form["title"], form["type"], form["summary"], form["body"]
	in := model.UpdatePageInput{
		Title: &title, Type: &typ, Summary: &summary, Body: &body,
		ChangeNote: form["change_note"],
	}
	tags := parseTagsForm(form["tags"])
	ids := formSourceIDs(r)
	in.Tags = &tags
	in.SourceIDs = &ids
	if strings.TrimSpace(form["slug"]) != "" {
		slug := form["slug"]
		in.Slug = &slug
	}
	page, err := w.Service.UpdatePage(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), expected, in)
	if err != nil {
		sources, _ := w.Service.ListSources(r.Context(), w.adminActor(r, sess), project.Slug)
		current, gerr := w.Service.GetPage(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), nil)
		var conflict *model.Page
		if gerr == nil {
			conflict = &current.Page
		}
		tmp := &model.Page{SourceIDs: ids, Title: form["title"]}
		if gerr == nil {
			tmp.Title = current.Page.Title
		}
		me := model.AsError(err)
		if me.Code != model.CodeRevisionConflict {
			conflict = nil
		}
		action := "/p/" + url.PathEscape(project.Slug) + "/pages/" + url.PathEscape(r.PathValue("ref")) + "/edit"
		w.renderPageForm(rw, r, &sess, project.Project, tmp, "edit", action, form, sources, conflict, me.Message)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/pages/"+url.PathEscape(page.Slug)+"?notice="+url.QueryEscape("保存しました"), http.StatusSeeOther)
}

func (w *Web) deletePage(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	expected, _ := strconv.Atoi(r.FormValue("expected_revision"))
	if _, err := w.Service.DeletePage(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), expected, r.FormValue("reason")); err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"?notice="+url.QueryEscape("ページを削除しました"), http.StatusSeeOther)
}

func (w *Web) restorePage(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	expected, _ := strconv.Atoi(r.FormValue("expected_revision"))
	page, err := w.Service.RestorePage(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), expected)
	if err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/pages/"+url.PathEscape(page.Slug)+"?notice="+url.QueryEscape("ページを復元しました"), http.StatusSeeOther)
}

func (w *Web) history(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	detail, err := w.Service.GetPage(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), nil)
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	to, _ := strconv.Atoi(r.URL.Query().Get("to"))
	h, err := w.Service.History(r.Context(), w.adminActor(r, sess), project.Slug, detail.Page.ID, from, to)
	if err != nil {
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	if from == 0 && len(h.Entries) > 0 {
		from = h.Entries[0].Revision
		if len(h.Entries) > 1 {
			to = h.Entries[1].Revision
		} else {
			to = from
		}
	}
	if to == 0 {
		to = from
	}
	w.render(rw, r, "history", map[string]any{
		"Title": "履歴", "Project": project.Project, "Page": detail.Page, "History": h, "From": from, "To": to,
	}, &sess)
}

func (w *Web) revert(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	target, _ := strconv.Atoi(r.FormValue("target_revision"))
	expected, _ := strconv.Atoi(r.FormValue("expected_revision"))
	page, err := w.Service.RevertToRevision(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("ref"), target, expected)
	if err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/pages/"+url.PathEscape(page.Slug)+"?notice="+url.QueryEscape("過去のリビジョンに戻しました"), http.StatusSeeOther)
}

func (w *Web) sources(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	list, err := w.Service.ListSources(r.Context(), w.adminActor(r, sess), project.Slug)
	if err != nil {
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	w.render(rw, r, "sources", map[string]any{"Title": "ソース", "Project": project.Project, "Sources": list}, &sess)
}

func (w *Web) addSource(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	mediaType := strings.TrimSpace(r.FormValue("media_type"))
	uri := strings.TrimSpace(r.FormValue("uri"))
	var data []byte
	filename := ""
	if file, hdr, ferr := r.FormFile("file"); ferr == nil {
		defer file.Close()
		data, err = io.ReadAll(io.LimitReader(file, w.Service.MaxUploadBytes+1))
		if err != nil {
			w.renderError(rw, r, 400, model.ErrValidation("ファイルを読み込めませんでした"), &sess)
			return
		}
		filename = hdr.Filename
		if title == "" {
			title = filename
		}
		if mediaType == "" {
			mediaType = hdr.Header.Get("Content-Type")
		}
	} else {
		data = []byte(r.FormValue("content"))
		if title == "" {
			title = "Text source"
		}
		if mediaType == "" {
			mediaType = "text/markdown"
		}
	}
	if len(data) == 0 {
		w.renderError(rw, r, 422, model.ErrValidation("ファイルまたはテキストを指定してください"), &sess)
		return
	}
	if _, err := w.Service.AddSourceBytes(r.Context(), w.adminActor(r, sess), project.Slug, title, uri, mediaType, filename, data); err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/sources?notice="+url.QueryEscape("ソースを追加しました"), http.StatusSeeOther)
}

func (w *Web) sourceView(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	content, err := w.Service.GetSource(r.Context(), w.adminActor(r, sess), project.Slug, r.PathValue("id"), 0, 256<<10)
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	w.render(rw, r, "source_view", map[string]any{
		"Title": content.Source.Title, "Project": project.Project, "Source": content.Source, "Content": content.Content, "Truncated": content.Truncated,
	}, &sess)
}

func (w *Web) sourceDownload(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	src, data, err := w.Service.GetSourceBytes(r.Context(), w.adminActor(r, sess), r.PathValue("project"), r.PathValue("id"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	name := src.OriginalFilename
	if name == "" {
		name = src.ID
	}
	rw.Header().Set("Content-Type", "application/octet-stream")
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	_, _ = rw.Write(data)
}

func (w *Web) logPage(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	logs, err := w.Service.ReadLog(r.Context(), w.adminActor(r, sess), project.Slug, "", 100, 0)
	if err != nil {
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	w.render(rw, r, "log", map[string]any{"Title": "ログ", "Project": project.Project, "Logs": logs.Entries}, &sess)
}

func splitComma(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if strings.TrimSpace(p) != "" {
			out = append(out, strings.TrimSpace(p))
		}
	}
	return out
}

func (w *Web) appendLog(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	_, err = w.Service.AppendLog(r.Context(), w.adminActor(r, sess), project.Slug, model.LogInput{
		Kind: r.FormValue("kind"), Title: r.FormValue("title"), Body: r.FormValue("body"),
		PageRefs: splitComma(r.FormValue("page_refs")), SourceRefs: splitComma(r.FormValue("source_refs")),
	})
	if err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/log?notice="+url.QueryEscape("ログを追記しました"), http.StatusSeeOther)
}

func (w *Web) lint(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	report, err := w.Service.Lint(r.Context(), w.adminActor(r, sess), project.Slug)
	if err != nil {
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	w.render(rw, r, "lint", map[string]any{"Title": "Lint", "Project": project.Project, "Report": report}, &sess)
}

func (w *Web) settings(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.Service.GetProject(r.Context(), w.adminActor(r, sess), r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	w.render(rw, r, "settings", map[string]any{"Title": "設定", "Project": project}, &sess)
}

func (w *Web) updateSettings(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	if _, err := w.Service.UpdateProject(r.Context(), w.adminActor(r, sess), project.Slug, r.FormValue("name"), r.FormValue("description")); err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/settings?notice="+url.QueryEscape("設定を保存しました"), http.StatusSeeOther)
}

func (w *Web) updateSchema(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	project, err := w.findProject(r, sess, r.PathValue("project"))
	if err != nil {
		w.renderError(rw, r, 404, err, &sess)
		return
	}
	if err := w.Service.UpdateSchema(r.Context(), w.adminActor(r, sess), project.Slug, r.FormValue("schema")); err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/p/"+url.PathEscape(project.Slug)+"/settings?notice="+url.QueryEscape("スキーマを保存しました"), http.StatusSeeOther)
}

func (w *Web) tokens(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	w.renderTokens(rw, r, &sess, "", "")
}

func (w *Web) renderTokens(rw http.ResponseWriter, r *http.Request, sess *auth.Session, newToken, errMsg string) {
	rw.Header().Set("Cache-Control", "no-store")
	projects, _ := w.Service.ListProjects(r.Context(), w.adminActor(r, *sess))
	tokens, _ := w.Auth.ListTokens(r.Context())
	data := map[string]any{"Title": "トークン", "Projects": projects, "Tokens": tokens, "Error": errMsg}
	if newToken != "" {
		data["NewToken"] = newToken
	}
	w.render(rw, r, "tokens", data, sess)
}

func (w *Web) createToken(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	projects, err := w.Service.ListProjects(r.Context(), w.adminActor(r, sess))
	if err != nil {
		w.renderError(rw, r, 500, err, &sess)
		return
	}
	grants := map[string]string{}
	for _, p := range projects {
		if r.FormValue("grant_"+p.ID) == "1" {
			access := r.FormValue("access_" + p.ID)
			if access != model.AccessRead && access != model.AccessWrite {
				access = model.AccessRead
			}
			grants[p.ID] = access
		}
	}
	plain, _, err := w.Auth.CreateToken(r.Context(), r.FormValue("name"), grants)
	if err != nil {
		w.renderTokens(rw, r, &sess, "", model.AsError(err).Message)
		return
	}
	w.renderTokens(rw, r, &sess, plain, "")
}

func (w *Web) revokeToken(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	if err := w.Auth.RevokeToken(r.Context(), r.PathValue("id")); err != nil {
		w.renderError(rw, r, model.AsError(err).Status, err, &sess)
		return
	}
	http.Redirect(rw, r, "/tokens?notice="+url.QueryEscape("トークンを失効しました"), http.StatusSeeOther)
}

func (w *Web) account(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	w.render(rw, r, "account", map[string]any{"Title": "アカウント"}, &sess)
}

func (w *Web) changePassword(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	pw := r.FormValue("password")
	if pw != r.FormValue("password_confirm") {
		w.render(rw, r, "account", map[string]any{"Title": "アカウント", "Error": "パスワードが一致しません"}, &sess)
		return
	}
	if err := w.Auth.ChangePassword(r.Context(), sess.User.ID, pw); err != nil {
		w.render(rw, r, "account", map[string]any{"Title": "アカウント", "Error": err.Error()}, &sess)
		return
	}
	w.render(rw, r, "account", map[string]any{"Title": "アカウント", "Notice": "パスワードを変更しました"}, &sess)
}

func (w *Web) preview(rw http.ResponseWriter, r *http.Request, sess auth.Session) {
	projectSlug := r.FormValue("project")
	html := w.markdownHTML(projectSlug, r.FormValue("body"))
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = rw.Write([]byte(html))
}
