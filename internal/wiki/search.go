package wiki

import (
	"context"
	"strings"

	"github.com/mohemohe/llm-wiki/internal/markdown"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/search"
)

type outboxRow struct {
	seq        int64
	entityKind string
	entityID   string
	projectID  string
	op         string
}

func (s *Service) tryFlush(ctx context.Context) {
	if err := s.flushOutbox(ctx); err != nil {
		s.Logger.Warn("search index update pending", "error", err)
	}
}

// FlushSearch drains pending search index updates. It is called by the
// background worker and by the search path.
func (s *Service) FlushSearch(ctx context.Context) error {
	return s.flushOutbox(ctx)
}

func (s *Service) flushOutbox(ctx context.Context) error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	for {
		rows, err := s.Store.DB.QueryContext(ctx, `SELECT seq, entity_kind, entity_id, project_id, op
			FROM search_outbox ORDER BY seq LIMIT 200`)
		if err != nil {
			return err
		}
		var items []outboxRow
		for rows.Next() {
			var r outboxRow
			if err := rows.Scan(&r.seq, &r.entityKind, &r.entityID, &r.projectID, &r.op); err != nil {
				rows.Close()
				return err
			}
			items = append(items, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(items) == 0 {
			return nil
		}
		for _, item := range items {
			if err := s.applyOutboxItem(ctx, item); err != nil {
				return err
			}
			if _, err := s.Store.DB.ExecContext(ctx, `DELETE FROM search_outbox WHERE seq = ?`, item.seq); err != nil {
				return err
			}
		}
	}
}

func (s *Service) applyOutboxItem(ctx context.Context, item outboxRow) error {
	if item.op == "delete" {
		return s.Search.Delete(item.entityKind, item.entityID)
	}
	switch item.entityKind {
	case model.KindPage:
		page, err := s.loadPageByID(ctx, s.Store.DB, item.projectID, item.entityID)
		if err != nil {
			if me, ok := err.(*model.Error); ok && me.Code == model.CodeNotFound {
				return s.Search.Delete(model.KindPage, item.entityID)
			}
			return err
		}
		if page.Status == model.StatusDeleted {
			return s.Search.Delete(model.KindPage, item.entityID)
		}
		doc, err := s.pageDoc(ctx, s.Store.DB, page)
		if err != nil {
			return err
		}
		return s.Search.IndexDocs([]search.Doc{doc})
	case model.KindSource:
		src, err := s.loadSourceByID(ctx, s.Store.DB, item.projectID, item.entityID)
		if err != nil {
			if me, ok := err.(*model.Error); ok && me.Code == model.CodeNotFound {
				return s.Search.Delete(model.KindSource, item.entityID)
			}
			return err
		}
		doc, err := s.sourceDoc(ctx, src)
		if err != nil {
			return err
		}
		return s.Search.IndexDocs([]search.Doc{doc})
	default:
		return nil
	}
}

func (s *Service) EnsureIndex(ctx context.Context) error {
	if s.Search.Created() {
		_, err := s.Reindex(ctx)
		return err
	}
	version, err := s.Store.GetMeta(ctx, "index_mapping_version")
	if err != nil {
		return err
	}
	if version != search.MappingVersion {
		_, err := s.Reindex(ctx)
		return err
	}
	if err := s.flushOutbox(ctx); err != nil {
		return err
	}
	expected, err := s.expectedDocCount(ctx)
	if err != nil {
		return err
	}
	actual, err := s.Search.DocCount()
	if err != nil || actual != expected {
		_, err := s.Reindex(ctx)
		return err
	}
	return nil
}

func (s *Service) expectedDocCount(ctx context.Context) (uint64, error) {
	var pages, sources int
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pages WHERE status = 'active'`).Scan(&pages); err != nil {
		return 0, err
	}
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sources`).Scan(&sources); err != nil {
		return 0, err
	}
	return uint64(pages + sources), nil
}

func (s *Service) Reindex(ctx context.Context) (model.ReindexResult, error) {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT `+pageColumns+` FROM pages WHERE status = 'active' ORDER BY id`)
	if err != nil {
		return model.ReindexResult{}, err
	}
	var pages []model.Page
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			rows.Close()
			return model.ReindexResult{}, err
		}
		pages = append(pages, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return model.ReindexResult{}, err
	}
	rows.Close()
	docs := make([]search.Doc, 0, len(pages))
	for _, p := range pages {
		doc, err := s.pageDoc(ctx, s.Store.DB, p)
		if err != nil {
			return model.ReindexResult{}, err
		}
		docs = append(docs, doc)
	}
	srcRows, err := s.Store.DB.QueryContext(ctx, `SELECT `+sourceColumns+` FROM sources ORDER BY id`)
	if err != nil {
		return model.ReindexResult{}, err
	}
	var sources []model.Source
	for srcRows.Next() {
		src, err := scanSource(srcRows)
		if err != nil {
			srcRows.Close()
			return model.ReindexResult{}, err
		}
		sources = append(sources, src)
	}
	if err := srcRows.Err(); err != nil {
		srcRows.Close()
		return model.ReindexResult{}, err
	}
	srcRows.Close()
	for _, src := range sources {
		doc, err := s.sourceDoc(ctx, src)
		if err != nil {
			return model.ReindexResult{}, err
		}
		docs = append(docs, doc)
	}
	if err := s.Search.Rebuild(docs); err != nil {
		return model.ReindexResult{}, err
	}
	if _, err := s.Store.DB.ExecContext(ctx, `DELETE FROM search_outbox`); err != nil {
		return model.ReindexResult{}, err
	}
	if err := s.Store.SetMeta(ctx, "index_mapping_version", search.MappingVersion); err != nil {
		return model.ReindexResult{}, err
	}
	return model.ReindexResult{Pages: len(pages), Sources: len(sources)}, nil
}

func (s *Service) SearchWiki(ctx context.Context, actor model.Actor, projectSlug string, in model.SearchInput) (model.SearchResult, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.SearchResult{}, err
	}
	if strings.TrimSpace(in.Query) == "" {
		return model.SearchResult{}, model.ErrValidation("search query is required")
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = ""
	} else if kind != model.KindPage && kind != model.KindSource {
		return model.SearchResult{}, model.ErrValidation("kind must be page or source")
	}
	match := strings.TrimSpace(in.Match)
	if match == "" {
		match = "all"
	}
	if match != "all" && match != "any" {
		return model.SearchResult{}, model.ErrValidation("match must be all or any")
	}
	sortBy := strings.TrimSpace(in.Sort)
	if sortBy == "" {
		sortBy = "relevance"
	}
	if sortBy != "relevance" && sortBy != "updated" && sortBy != "title" {
		return model.SearchResult{}, model.ErrValidation("sort must be relevance, updated or title")
	}
	tags, err := model.NormalizeTags(in.Tags)
	if err != nil {
		return model.SearchResult{}, model.ErrValidation("tags: " + err.Error())
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	offset := in.Offset
	if offset < 0 {
		offset = 0
	}
	if err := s.flushOutbox(ctx); err != nil {
		return model.SearchResult{}, model.ErrIndexUnavailable(err)
	}
	searchType := ""
	if strings.TrimSpace(in.Type) != "" {
		searchType = model.NormalizeType(in.Type)
	}
	res, err := s.Search.Search(search.Query{
		ProjectID: project.ID,
		Text:      in.Query,
		Kind:      kind,
		Type:      searchType,
		Tags:      tags,
		Match:     match,
		Sort:      sortBy,
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		if strings.Contains(err.Error(), "query is required") {
			return model.SearchResult{}, model.ErrValidation(err.Error())
		}
		return model.SearchResult{}, model.ErrIndexUnavailable(err)
	}
	out := model.SearchResult{Project: project.Slug, Query: in.Query, Total: res.Total, Limit: limit, Offset: offset, Hits: []model.SearchHit{}}
	for _, h := range res.Hits {
		switch h.Kind {
		case model.KindPage:
			page, err := s.loadPageByID(ctx, s.Store.DB, project.ID, h.ID)
			if err != nil || page.Status != model.StatusActive {
				continue
			}
			tags, _ := s.loadTags(ctx, s.Store.DB, page.ID)
			out.Hits = append(out.Hits, model.SearchHit{
				Kind: model.KindPage, ID: page.ID, Slug: page.Slug, Title: page.Title, Summary: page.Summary,
				Type: page.Type, Tags: tags, Snippet: markdown.Snippet(page.Body, in.Query, 180),
				Revision: page.Revision, UpdatedAt: page.UpdatedAt, Score: h.Score,
			})
		case model.KindSource:
			src, err := s.loadSourceByID(ctx, s.Store.DB, project.ID, h.ID)
			if err != nil {
				continue
			}
			snippet := ""
			if src.IsText {
				if data, err := s.Blobs.Get(src.SHA256); err == nil {
					snippet = markdown.Snippet(string(data), in.Query, 180)
				}
			}
			out.Hits = append(out.Hits, model.SearchHit{
				Kind: model.KindSource, ID: src.ID, SourceID: src.ID, Title: src.Title,
				Snippet: snippet, UpdatedAt: src.CreatedAt, Score: h.Score,
			})
		}
	}
	return out, nil
}

// EnsureIndexQuiet is used by callers that want to log index errors without
// failing startup. It returns the error for callers that do care.
func (s *Service) EnsureIndexQuiet(ctx context.Context) error {
	if err := s.EnsureIndex(ctx); err != nil {
		s.Logger.Error("search index initialization failed", "error", err)
		return err
	}
	return nil
}
