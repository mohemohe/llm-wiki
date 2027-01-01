package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

type API struct {
	Service *wiki.Service
	Logger  *slog.Logger
}

func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/projects", a.listProjects)
	mux.HandleFunc("POST /api/v1/projects", a.createProject)
	mux.HandleFunc("DELETE /api/v1/projects/{project}", a.deleteProject)
	mux.HandleFunc("GET /api/v1/projects/{project}/schema", a.getSchema)
	mux.HandleFunc("GET /api/v1/projects/{project}/search", a.search)
	mux.HandleFunc("GET /api/v1/projects/{project}/pages", a.listPages)
	mux.HandleFunc("POST /api/v1/projects/{project}/pages", a.createPage)
	mux.HandleFunc("GET /api/v1/projects/{project}/pages/{ref}", a.getPage)
	mux.HandleFunc("PATCH /api/v1/projects/{project}/pages/{ref}", a.updatePage)
	mux.HandleFunc("DELETE /api/v1/projects/{project}/pages/{ref}", a.deletePage)
	mux.HandleFunc("POST /api/v1/projects/{project}/pages/{ref}/restore", a.restorePage)
	mux.HandleFunc("POST /api/v1/projects/{project}/pages/{ref}/revert", a.revertPage)
	mux.HandleFunc("GET /api/v1/projects/{project}/pages/{ref}/history", a.history)
	mux.HandleFunc("GET /api/v1/projects/{project}/pages/{ref}/diff", a.diff)
	mux.HandleFunc("POST /api/v1/projects/{project}/changes", a.applyChanges)
	mux.HandleFunc("GET /api/v1/projects/{project}/sources", a.listSources)
	mux.HandleFunc("POST /api/v1/projects/{project}/sources", a.createSource)
	mux.HandleFunc("GET /api/v1/projects/{project}/sources/{id}", a.getSource)
	mux.HandleFunc("GET /api/v1/projects/{project}/sources/{id}/content", a.getSourceContent)
	mux.HandleFunc("GET /api/v1/projects/{project}/log", a.readLog)
	mux.HandleFunc("POST /api/v1/projects/{project}/log", a.appendLog)
	mux.HandleFunc("GET /api/v1/projects/{project}/lint", a.lint)
	return mux
}

// apiActor attributes changes made through the REST API in page history and logs.
var apiActor = model.Actor{Type: model.ActorAgent, ID: "rest"}

func (a *API) writeError(w http.ResponseWriter, r *http.Request, err error) {
	me := model.AsError(err)
	if me == nil {
		me = model.InternalError(nil)
	}
	if me.Status >= 500 && a.Logger != nil {
		a.Logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "code", me.Code, "error", err)
	}
	writeJSON(w, me.Status, map[string]any{"error": me})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return model.ErrValidation("invalid JSON body: " + err.Error())
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return model.ErrValidation("request body must contain a single JSON object")
	}
	return nil
}

func intQuery(r *http.Request, name string, def int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, model.ErrValidation(fmt.Sprintf("%s must be an integer", name))
	}
	return n, nil
}

func parseTags(r *http.Request) []string {
	var tags []string
	for _, raw := range r.URL.Query()["tags"] {
		for _, part := range strings.Split(raw, ",") {
			if strings.TrimSpace(part) != "" {
				tags = append(tags, part)
			}
		}
	}
	return tags
}

func (a *API) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := a.Service.ListProjects(r.Context())
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

func (a *API) createProject(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Slug        string `json:"slug"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.CreateProject(r.Context(), in.Slug, in.Name, in.Description)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) deleteProject(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("project")
	if err := a.Service.DeleteProject(r.Context(), slug); err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": slug})
}

func (a *API) getSchema(w http.ResponseWriter, r *http.Request) {
	out, err := a.Service.GetSchema(r.Context(), r.PathValue("project"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) search(w http.ResponseWriter, r *http.Request) {
	limit, err := intQuery(r, "limit", 20)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	offset, err := intQuery(r, "offset", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.SearchWiki(r.Context(), r.PathValue("project"), model.SearchInput{
		Query: r.URL.Query().Get("q"), Kind: r.URL.Query().Get("kind"), Type: r.URL.Query().Get("type"),
		Tags: parseTags(r), Match: r.URL.Query().Get("match"), Sort: r.URL.Query().Get("sort"),
		Limit: limit, Offset: offset,
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) listPages(w http.ResponseWriter, r *http.Request) {
	limit, err := intQuery(r, "limit", 50)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	offset, err := intQuery(r, "offset", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.ListPages(r.Context(), r.PathValue("project"), model.ListPagesInput{
		Type: r.URL.Query().Get("type"), Tag: r.URL.Query().Get("tag"), Sort: r.URL.Query().Get("sort"),
		Limit: limit, Offset: offset,
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) createPage(w http.ResponseWriter, r *http.Request) {
	var in model.CreatePageInput
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.CreatePage(r.Context(), apiActor, r.PathValue("project"), in)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) getPage(w http.ResponseWriter, r *http.Request) {
	var rev *int
	if v := r.URL.Query().Get("revision"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			a.writeError(w, r, model.ErrValidation("revision must be a positive integer"))
			return
		}
		rev = &n
	}
	out, err := a.Service.GetPage(r.Context(), r.PathValue("project"), r.PathValue("ref"), rev)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type updatePageRequest struct {
	ExpectedRevision int `json:"expected_revision"`
	model.UpdatePageInput
}

func (a *API) updatePage(w http.ResponseWriter, r *http.Request) {
	var in updatePageRequest
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	if in.ExpectedRevision <= 0 {
		a.writeError(w, r, model.ErrValidation("expected_revision is required"))
		return
	}
	out, err := a.Service.UpdatePage(r.Context(), apiActor, r.PathValue("project"), r.PathValue("ref"), in.ExpectedRevision, in.UpdatePageInput)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) deletePage(w http.ResponseWriter, r *http.Request) {
	expected, err := intQuery(r, "expected_revision", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if expected <= 0 {
		a.writeError(w, r, model.ErrValidation("expected_revision query parameter is required"))
		return
	}
	out, err := a.Service.DeletePage(r.Context(), apiActor, r.PathValue("project"), r.PathValue("ref"), expected, r.URL.Query().Get("reason"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type revisionRequest struct {
	ExpectedRevision int `json:"expected_revision"`
	TargetRevision   int `json:"target_revision,omitempty"`
}

func (a *API) restorePage(w http.ResponseWriter, r *http.Request) {
	var in revisionRequest
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.RestorePage(r.Context(), apiActor, r.PathValue("project"), r.PathValue("ref"), in.ExpectedRevision)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) revertPage(w http.ResponseWriter, r *http.Request) {
	var in revisionRequest
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	if in.TargetRevision <= 0 {
		a.writeError(w, r, model.ErrValidation("target_revision is required"))
		return
	}
	out, err := a.Service.RevertToRevision(r.Context(), apiActor, r.PathValue("project"), r.PathValue("ref"), in.TargetRevision, in.ExpectedRevision)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) history(w http.ResponseWriter, r *http.Request) {
	from, err := intQuery(r, "from", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	to, err := intQuery(r, "to", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.History(r.Context(), r.PathValue("project"), r.PathValue("ref"), from, to)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) diff(w http.ResponseWriter, r *http.Request) {
	from, err := intQuery(r, "from", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	to, err := intQuery(r, "to", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.History(r.Context(), r.PathValue("project"), r.PathValue("ref"), from, to)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) applyChanges(w http.ResponseWriter, r *http.Request) {
	var in model.BatchInput
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.ApplyChanges(r.Context(), apiActor, r.PathValue("project"), in)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) listSources(w http.ResponseWriter, r *http.Request) {
	out, err := a.Service.ListSources(r.Context(), r.PathValue("project"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": out})
}

func (a *API) createSource(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, a.Service.MaxUploadBytes+(1<<20))
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			a.writeError(w, r, model.ErrValidation("invalid multipart form: "+err.Error()))
			return
		}
		defer r.MultipartForm.RemoveAll()
		file, hdr, err := r.FormFile("file")
		if err != nil {
			a.writeError(w, r, model.ErrValidation("file field is required"))
			return
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, a.Service.MaxUploadBytes+1))
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		title := r.FormValue("title")
		if strings.TrimSpace(title) == "" {
			title = hdr.Filename
		}
		mediaType := r.FormValue("media_type")
		if mediaType == "" {
			mediaType = hdr.Header.Get("Content-Type")
		}
		out, err := a.Service.AddSourceBytes(r.Context(), apiActor, project, title, r.FormValue("uri"), mediaType, hdr.Filename, data)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusCreated, out)
		return
	}
	var in model.AddSourceInput
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.AddSource(r.Context(), apiActor, project, in)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) getSource(w http.ResponseWriter, r *http.Request) {
	offset, err := intQuery(r, "offset", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	limit, err := intQuery(r, "limit", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.GetSource(r.Context(), r.PathValue("project"), r.PathValue("id"), offset, limit)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) getSourceContent(w http.ResponseWriter, r *http.Request) {
	src, data, err := a.Service.GetSourceBytes(r.Context(), r.PathValue("project"), r.PathValue("id"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	download := r.URL.Query().Get("download") == "1"
	// Never serve a raw source with its original media type inline: an
	// uploaded HTML/SVG file must not execute on the application's origin.
	ctype := "application/octet-stream"
	if !download && src.IsText {
		ctype = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if download || !src.IsText {
		name := src.OriginalFilename
		if name == "" {
			name = src.ID
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// SecurityHeaders adds conservative browser hardening headers to every
// response. TLS/HSTS is expected to be handled by the reverse proxy.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: https:; style-src 'self'; script-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (a *API) readLog(w http.ResponseWriter, r *http.Request) {
	limit, err := intQuery(r, "limit", 50)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	offset, err := intQuery(r, "offset", 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.ReadLog(r.Context(), r.PathValue("project"), r.URL.Query().Get("kind"), limit, offset)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) appendLog(w http.ResponseWriter, r *http.Request) {
	var in model.LogInput
	if err := readJSON(w, r, &in); err != nil {
		a.writeError(w, r, err)
		return
	}
	out, err := a.Service.AppendLog(r.Context(), apiActor, r.PathValue("project"), in)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) lint(w http.ResponseWriter, r *http.Request) {
	out, err := a.Service.Lint(r.Context(), r.PathValue("project"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
