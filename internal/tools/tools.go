package tools

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

// mcpActor attributes changes made through MCP tools in page history and logs.
var mcpActor = model.Actor{Type: model.ActorAgent, ID: "mcp"}

// Register adds the LLM Wiki tool set to an MCP server.
func Register(server *mcp.Server, svc *wiki.Service) {
	add(server, "wiki_list_projects", "List all projects with page/source/log counts.", true,
		func(ctx context.Context, actor model.Actor, _ struct{}) (struct {
			Projects []model.ProjectInfo `json:"projects"`
		}, error) {
			var out struct {
				Projects []model.ProjectInfo `json:"projects"`
			}
			projects, err := svc.ListProjects(ctx)
			if err != nil {
				return out, err
			}
			out.Projects = projects
			return out, nil
		})

	add(server, "wiki_create_project", "Create a project with the default schema. Check wiki_list_projects first; duplicate slugs fail.", false,
		func(ctx context.Context, _ model.Actor, in createProjectIn) (model.Project, error) {
			return svc.CreateProject(ctx, in.Slug, in.Name, in.Description)
		})

	add(server, "wiki_get_schema", "Read the project schema and conventions, including page types and ingest/query/lint workflows. Read this before writing to an unfamiliar project.", true,
		func(ctx context.Context, actor model.Actor, in projectIn) (model.SchemaInfo, error) {
			return svc.GetSchema(ctx, in.Project)
		})

	add(server, "wiki_search", "Full-text search over pages and text sources in one project. Supports Japanese and English, quoted phrases, filters, and snippets. Use wiki_list_pages to browse without a query.", true,
		func(ctx context.Context, actor model.Actor, in searchIn) (model.SearchResult, error) {
			return svc.SearchWiki(ctx, in.Project, model.SearchInput{
				Query: in.Query, Kind: in.Kind, Type: in.Type, Tags: in.Tags, Match: in.Match, Sort: in.Sort,
				Limit: in.Limit, Offset: in.Offset,
			})
		})

	add(server, "wiki_list_pages", "List active pages in a project with summaries and tags. This is the structured index view; use wiki_get_page for bodies.", true,
		func(ctx context.Context, actor model.Actor, in listPagesIn) (model.ListPagesResult, error) {
			return svc.ListPages(ctx, in.Project, model.ListPagesInput{
				Type: in.Type, Tag: in.Tag, Sort: in.Sort, Limit: in.Limit, Offset: in.Offset,
			})
		})

	add(server, "wiki_get_page", "Get a page by ID or current/old slug: body, metadata, revision, sources, outgoing links and backlinks. Optionally fetch a historical revision.", true,
		func(ctx context.Context, actor model.Actor, in getPageIn) (model.PageDetail, error) {
			return svc.GetPage(ctx, in.Project, in.Ref, in.Revision)
		})

	add(server, "wiki_get_source", "Get an immutable raw source's metadata and UTF-8 text. Use offset/limit to read large text sources; binary sources return metadata only.", true,
		func(ctx context.Context, actor model.Actor, in getSourceIn) (model.SourceContent, error) {
			return svc.GetSource(ctx, in.Project, in.ID, in.Offset, in.Limit)
		})

	add(server, "wiki_history", "List a page's revisions, optionally with a line diff between two revisions.", true,
		func(ctx context.Context, actor model.Actor, in historyIn) (model.HistoryResult, error) {
			return svc.History(ctx, in.Project, in.Ref, in.DiffFrom, in.DiffTo)
		})

	add(server, "wiki_read_log", "Read the append-only project log (ingest/query/lint/edit/note) newest first.", true,
		func(ctx context.Context, actor model.Actor, in readLogIn) (model.LogListResult, error) {
			return svc.ReadLog(ctx, in.Project, in.Kind, in.Limit, in.Offset)
		})

	add(server, "wiki_lint", "Run deterministic wiki health checks: unresolved/deleted links, orphan pages, missing summaries/sources, unreferenced sources, stale pages.", true,
		func(ctx context.Context, actor model.Actor, in projectIn) (model.LintReport, error) {
			return svc.Lint(ctx, in.Project)
		})

	add(server, "wiki_create_page", "Create a page. Slug is generated from the title when omitted; explicit duplicate slugs fail. Returns the new page and revision.", false,
		func(ctx context.Context, actor model.Actor, in createPageIn) (model.Page, error) {
			return svc.CreatePage(ctx, actor, in.Project, model.CreatePageInput{
				Title: in.Title, Slug: in.Slug, Type: in.Type, Summary: in.Summary, Body: in.Body,
				Tags: in.Tags, SourceIDs: in.SourceIDs, ChangeNote: in.ChangeNote,
			})
		})

	add(server, "wiki_update_page", "Partially update a page. expected_revision is required; on mismatch a revision_conflict is returned with the current page. Omitted fields are unchanged; pass an empty string/array to clear a field.", false,
		func(ctx context.Context, actor model.Actor, in updatePageIn) (model.Page, error) {
			up := model.UpdatePageInput{
				Title: in.Title, Slug: in.Slug, Type: in.Type, Summary: in.Summary, Body: in.Body,
				ChangeNote: in.ChangeNote,
			}
			if in.Tags != nil {
				up.Tags = &in.Tags
			}
			if in.SourceIDs != nil {
				up.SourceIDs = &in.SourceIDs
			}
			return svc.UpdatePage(ctx, actor, in.Project, in.Ref, in.ExpectedRevision, up)
		})

	add(server, "wiki_delete_page", "Soft-delete a page with expected_revision and a reason. The page disappears from search and listings but its history is retained; use wiki_restore_page to undo.", false,
		func(ctx context.Context, actor model.Actor, in deletePageIn) (model.Page, error) {
			return svc.DeletePage(ctx, actor, in.Project, in.Ref, in.ExpectedRevision, in.Reason)
		})

	add(server, "wiki_restore_page", "Restore a soft-deleted page using its tombstone revision as expected_revision. Creates a new revision.", false,
		func(ctx context.Context, actor model.Actor, in restorePageIn) (model.Page, error) {
			return svc.RestorePage(ctx, actor, in.Project, in.Ref, in.ExpectedRevision)
		})

	add(server, "wiki_apply_changes", "Atomically apply page creates, updates, deletes and an optional log entry. Every update/delete needs expected_revision. If any operation fails, nothing is committed. A page may be targeted only once per batch.", false,
		func(ctx context.Context, actor model.Actor, in batchIn) (model.BatchResult, error) {
			ops := make([]model.BatchOperation, 0, len(in.Operations))
			for _, op := range in.Operations {
				bo := model.BatchOperation{
					Op: op.Op, OpID: op.OpID, Ref: op.Ref, ExpectedRevision: op.ExpectedRevision,
					Title: op.Title, Slug: op.Slug, Type: op.Type, Summary: op.Summary, Body: op.Body,
					ChangeNote: op.ChangeNote, Reason: op.Reason,
				}
				if op.Tags != nil {
					tags := op.Tags
					bo.Tags = &tags
				}
				if op.SourceIDs != nil {
					ids := op.SourceIDs
					bo.SourceIDs = &ids
				}
				ops = append(ops, bo)
			}
			return svc.ApplyChanges(ctx, actor, in.Project, model.BatchInput{Operations: ops, Log: in.Log})
		})

	add(server, "wiki_add_source", "Add an immutable UTF-8 text source to a project. Returns its ID and SHA-256. Binary files must be uploaded through the WebUI or REST API.", false,
		func(ctx context.Context, actor model.Actor, in addSourceIn) (model.Source, error) {
			return svc.AddSource(ctx, actor, in.Project, model.AddSourceInput{
				Title: in.Title, URI: in.URI, MediaType: in.MediaType, Content: in.Content, OriginalFilename: in.OriginalFilename,
			})
		})

	add(server, "wiki_append_log", "Append an immutable log entry (ingest, query, lint, edit or note). Use page/source references so the timeline is navigable.", false,
		func(ctx context.Context, actor model.Actor, in appendLogIn) (model.LogEntry, error) {
			return svc.AppendLog(ctx, actor, in.Project, model.LogInput{
				Kind: in.Kind, Title: in.Title, Body: in.Body, PageRefs: in.PageRefs, SourceRefs: in.SourceRefs,
			})
		})
}

func add[In, Out any](server *mcp.Server, name, description string, readOnly bool, fn func(context.Context, model.Actor, In) (Out, error)) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        name,
		Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		out, err := fn(ctx, mcpActor, in)
		if err != nil {
			return nil, zero, toolError(err)
		}
		return nil, out, nil
	})
}

func toolError(err error) error {
	me := model.AsError(err)
	if me == nil {
		return errors.New("unknown error")
	}
	b, _ := json.Marshal(me)
	return errors.New(string(b))
}

type createProjectIn struct {
	Slug        string `json:"slug" jsonschema:"unique project slug"`
	Name        string `json:"name" jsonschema:"display name"`
	Description string `json:"description,omitempty" jsonschema:"what the project covers"`
}

type projectIn struct {
	Project string `json:"project" jsonschema:"project slug"`
}

type searchIn struct {
	Project string   `json:"project" jsonschema:"project slug"`
	Query   string   `json:"query" jsonschema:"full-text query; use double quotes for a phrase"`
	Kind    string   `json:"kind,omitempty" jsonschema:"page, source, or omit for both"`
	Type    string   `json:"type,omitempty" jsonschema:"page type filter"`
	Tags    []string `json:"tags,omitempty" jsonschema:"tag filters; all tags must match"`
	Match   string   `json:"match,omitempty" jsonschema:"all (default) or any"`
	Sort    string   `json:"sort,omitempty" jsonschema:"relevance (default), updated, or title"`
	Limit   int      `json:"limit,omitempty" jsonschema:"max results (default 20, max 100)"`
	Offset  int      `json:"offset,omitempty" jsonschema:"result offset"`
}

type listPagesIn struct {
	Project string `json:"project" jsonschema:"project slug"`
	Type    string `json:"type,omitempty" jsonschema:"page type filter"`
	Tag     string `json:"tag,omitempty" jsonschema:"tag filter"`
	Sort    string `json:"sort,omitempty" jsonschema:"type (default), title, or updated"`
	Limit   int    `json:"limit,omitempty" jsonschema:"max results (default 50, max 200)"`
	Offset  int    `json:"offset,omitempty" jsonschema:"result offset"`
}

type getPageIn struct {
	Project  string `json:"project" jsonschema:"project slug"`
	Ref      string `json:"ref" jsonschema:"page ID or current/old slug"`
	Revision *int   `json:"revision,omitempty" jsonschema:"optional historical revision number"`
}

type getSourceIn struct {
	Project string `json:"project" jsonschema:"project slug"`
	ID      string `json:"id" jsonschema:"source ID"`
	Offset  int    `json:"offset,omitempty" jsonschema:"byte offset into text content"`
	Limit   int    `json:"limit,omitempty" jsonschema:"max bytes to return (default 256 KiB, max 1 MiB)"`
}

type historyIn struct {
	Project  string `json:"project" jsonschema:"project slug"`
	Ref      string `json:"ref" jsonschema:"page ID or current/old slug"`
	DiffFrom int    `json:"diff_from,omitempty" jsonschema:"older revision for a body diff"`
	DiffTo   int    `json:"diff_to,omitempty" jsonschema:"newer revision for a body diff"`
}

type readLogIn struct {
	Project string `json:"project" jsonschema:"project slug"`
	Kind    string `json:"kind,omitempty" jsonschema:"ingest, query, lint, edit, or note"`
	Limit   int    `json:"limit,omitempty" jsonschema:"max entries (default 50, max 200)"`
	Offset  int    `json:"offset,omitempty" jsonschema:"result offset"`
}

type createPageIn struct {
	Project    string   `json:"project" jsonschema:"project slug"`
	Title      string   `json:"title" jsonschema:"page title"`
	Slug       string   `json:"slug,omitempty" jsonschema:"explicit slug; generated from title when omitted"`
	Type       string   `json:"type,omitempty" jsonschema:"page type; default note"`
	Summary    string   `json:"summary,omitempty" jsonschema:"one-line summary for indexes and search"`
	Body       string   `json:"body" jsonschema:"Markdown body, excluding the title"`
	Tags       []string `json:"tags,omitempty" jsonschema:"tags"`
	SourceIDs  []string `json:"source_ids,omitempty" jsonschema:"raw source IDs to cite"`
	ChangeNote string   `json:"change_note,omitempty" jsonschema:"reason or summary of the change"`
}

type updatePageIn struct {
	Project          string   `json:"project" jsonschema:"project slug"`
	Ref              string   `json:"ref" jsonschema:"page ID or current slug"`
	ExpectedRevision int      `json:"expected_revision" jsonschema:"revision you based this update on; mismatch returns revision_conflict"`
	Title            *string  `json:"title,omitempty" jsonschema:"new title"`
	Slug             *string  `json:"slug,omitempty" jsonschema:"new slug; old slug becomes an alias"`
	Type             *string  `json:"type,omitempty" jsonschema:"new type"`
	Summary          *string  `json:"summary,omitempty" jsonschema:"new summary; empty string clears it"`
	Body             *string  `json:"body,omitempty" jsonschema:"new Markdown body"`
	Tags             []string `json:"tags,omitempty" jsonschema:"replacement tags; empty array clears tags"`
	SourceIDs        []string `json:"source_ids,omitempty" jsonschema:"replacement source IDs; empty array clears them"`
	ChangeNote       string   `json:"change_note,omitempty" jsonschema:"reason or summary of the change"`
}

type deletePageIn struct {
	Project          string `json:"project" jsonschema:"project slug"`
	Ref              string `json:"ref" jsonschema:"page ID or current slug"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"current revision"`
	Reason           string `json:"reason" jsonschema:"why the page is being deleted"`
}

type restorePageIn struct {
	Project          string `json:"project" jsonschema:"project slug"`
	Ref              string `json:"ref" jsonschema:"page ID or slug"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"current tombstone revision"`
}

type batchOpIn struct {
	Op               string   `json:"op" jsonschema:"create_page, update_page, or delete_page"`
	OpID             string   `json:"op_id,omitempty" jsonschema:"client-supplied ID returned in the result"`
	Ref              string   `json:"ref,omitempty" jsonschema:"page ID or current slug (update/delete)"`
	ExpectedRevision int      `json:"expected_revision,omitempty" jsonschema:"current revision (update/delete)"`
	Title            *string  `json:"title,omitempty" jsonschema:"title (create/update)"`
	Slug             *string  `json:"slug,omitempty" jsonschema:"slug (create/update)"`
	Type             *string  `json:"type,omitempty" jsonschema:"type (create/update)"`
	Summary          *string  `json:"summary,omitempty" jsonschema:"summary (create/update)"`
	Body             *string  `json:"body,omitempty" jsonschema:"Markdown body (create/update)"`
	Tags             []string `json:"tags,omitempty" jsonschema:"replacement tags (create/update)"`
	SourceIDs        []string `json:"source_ids,omitempty" jsonschema:"replacement source IDs (create/update)"`
	ChangeNote       string   `json:"change_note,omitempty" jsonschema:"change note"`
	Reason           string   `json:"reason,omitempty" jsonschema:"deletion reason (delete)"`
}

type batchIn struct {
	Project    string          `json:"project" jsonschema:"project slug"`
	Operations []batchOpIn     `json:"operations" jsonschema:"ordered page operations; all-or-nothing"`
	Log        *model.LogInput `json:"log,omitempty" jsonschema:"optional log entry appended in the same transaction"`
}

type addSourceIn struct {
	Project          string `json:"project" jsonschema:"project slug"`
	Title            string `json:"title" jsonschema:"source title"`
	Content          string `json:"content" jsonschema:"UTF-8 text content"`
	URI              string `json:"uri,omitempty" jsonschema:"optional source URL or identifier"`
	MediaType        string `json:"media_type,omitempty" jsonschema:"MIME type; default text/markdown"`
	OriginalFilename string `json:"original_filename,omitempty" jsonschema:"optional original filename"`
}

type appendLogIn struct {
	Project    string   `json:"project" jsonschema:"project slug"`
	Kind       string   `json:"kind" jsonschema:"ingest, query, lint, edit, or note"`
	Title      string   `json:"title" jsonschema:"short log title"`
	Body       string   `json:"body,omitempty" jsonschema:"details of what happened"`
	PageRefs   []string `json:"page_refs,omitempty" jsonschema:"related page IDs or slugs"`
	SourceRefs []string `json:"source_refs,omitempty" jsonschema:"related source IDs"`
}
