package wiki

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/search"
)

const sourceColumns = `id, project_id, title, uri, media_type, sha256, size, is_text,
	original_filename, created_at, created_by_type, created_by_id`

func scanSource(sc rowScanner) (model.Source, error) {
	var src model.Source
	var isText int
	var created string
	err := sc.Scan(&src.ID, &src.ProjectID, &src.Title, &src.URI, &src.MediaType, &src.SHA256, &src.Size, &isText,
		&src.OriginalFilename, &created, &src.CreatedByType, &src.CreatedByID)
	if err != nil {
		return src, err
	}
	src.IsText = isText != 0
	src.CreatedAt = parseTime(created)
	return src, nil
}

func (s *Service) loadSourceByID(ctx context.Context, q dbtx, projectID, id string) (model.Source, error) {
	src, err := scanSource(q.QueryRowContext(ctx, `SELECT `+sourceColumns+` FROM sources WHERE project_id = ? AND id = ?`, projectID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return src, model.ErrNotFound("source not found: " + id)
	}
	return src, err
}

func isTextMedia(mediaType string, data []byte) bool {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if !utf8.Valid(data) || bytes.Contains(data, []byte{0}) {
		return false
	}
	if strings.HasPrefix(mt, "text/") ||
		strings.Contains(mt, "json") || strings.Contains(mt, "xml") ||
		strings.Contains(mt, "yaml") || strings.Contains(mt, "markdown") {
		return true
	}
	if mt == "" || mt == "application/octet-stream" {
		return true
	}
	return false
}

func (s *Service) AddSource(ctx context.Context, actor model.Actor, projectSlug string, in model.AddSourceInput) (model.Source, error) {
	mediaType := strings.TrimSpace(in.MediaType)
	if mediaType == "" {
		mediaType = "text/markdown"
	}
	return s.AddSourceBytes(ctx, actor, projectSlug, in.Title, in.URI, mediaType, in.OriginalFilename, []byte(in.Content))
}

func (s *Service) AddSourceBytes(ctx context.Context, actor model.Actor, projectSlug, title, uri, mediaType, filename string, data []byte) (model.Source, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.Source{}, err
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return model.Source{}, model.ErrValidation("source title is required")
	}
	if utf8.RuneCountInString(title) > maxTitleRunes {
		return model.Source{}, model.ErrValidation("source title is too long")
	}
	if int64(len(data)) > s.MaxUploadBytes {
		return model.Source{}, model.NewError(model.CodeSourceTooLarge,
			"source is too large", 413, map[string]any{"max_bytes": s.MaxUploadBytes, "size": len(data)})
	}
	mediaType = strings.TrimSpace(mediaType)
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	sha, size, err := s.Blobs.Put(data)
	if err != nil {
		return model.Source{}, err
	}
	now := s.nowTime()
	src := model.Source{
		ID:               newID(),
		ProjectID:        project.ID,
		ProjectSlug:      project.Slug,
		Title:            title,
		URI:              strings.TrimSpace(uri),
		MediaType:        mediaType,
		SHA256:           sha,
		Size:             size,
		IsText:           isTextMedia(mediaType, data),
		OriginalFilename: filename,
		CreatedAt:        now,
		CreatedByType:    actor.Type,
		CreatedByID:      actorID(actor),
	}
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sources(id, project_id, title, uri, media_type, sha256, size, is_text,
			original_filename, created_at, created_by_type, created_by_id) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			src.ID, src.ProjectID, src.Title, src.URI, src.MediaType, src.SHA256, src.Size, boolInt(src.IsText),
			src.OriginalFilename, timeString(now), src.CreatedByType, src.CreatedByID)
		if err != nil {
			return err
		}
		return enqueueOutbox(ctx, tx, model.KindSource, src.ID, project.ID, 0, "upsert", timeString(now))
	})
	if err != nil {
		return src, err
	}
	s.tryFlush(ctx)
	return src, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Service) ListSources(ctx context.Context, actor model.Actor, projectSlug string) ([]model.Source, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return nil, err
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT `+sourceColumns+` FROM sources WHERE project_id = ? ORDER BY created_at DESC`, project.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Source{}
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		src.ProjectSlug = project.Slug
		out = append(out, src)
	}
	return out, rows.Err()
}

func (s *Service) GetSource(ctx context.Context, actor model.Actor, projectSlug, id string, offset, limit int) (model.SourceContent, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.SourceContent{}, err
	}
	src, err := s.loadSourceByID(ctx, s.Store.DB, project.ID, id)
	if err != nil {
		return model.SourceContent{}, err
	}
	src.ProjectSlug = project.Slug
	out := model.SourceContent{Source: src}
	if !src.IsText {
		return out, nil
	}
	data, err := s.Blobs.Get(src.SHA256)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return out, model.ErrNotFound("source content is missing")
		}
		return out, err
	}
	total := len(data)
	out.TotalBytes = total
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	// Keep offsets and limits on UTF-8 rune boundaries so text sources can be
	// paged without corrupting multi-byte characters.
	for offset < total && !utf8.RuneStart(data[offset]) {
		offset++
	}
	if limit <= 0 {
		limit = 256 << 10
	}
	if limit > 1<<20 {
		limit = 1 << 20
	}
	end := offset + limit
	if end > total {
		end = total
	}
	for end < total && end > offset && !utf8.RuneStart(data[end]) {
		end--
	}
	if end == offset && offset < total {
		// A limit smaller than the next rune must still return a complete
		// rune rather than an empty slice.
		end = offset + 1
		for end < total && !utf8.RuneStart(data[end]) {
			end++
		}
	}
	out.Offset = offset
	out.Content = string(data[offset:end])
	out.Truncated = end < total
	return out, nil
}

// GetSourceBytes returns the immutable raw bytes for a source. It is used by
// the download endpoint and the WebUI source viewer.
func (s *Service) GetSourceBytes(ctx context.Context, actor model.Actor, projectSlug, id string) (model.Source, []byte, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.Source{}, nil, err
	}
	src, err := s.loadSourceByID(ctx, s.Store.DB, project.ID, id)
	if err != nil {
		return model.Source{}, nil, err
	}
	src.ProjectSlug = project.Slug
	data, err := s.Blobs.Get(src.SHA256)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return src, nil, model.ErrNotFound("source content is missing")
		}
		return src, nil, err
	}
	return src, data, nil
}

func (s *Service) sourceDoc(ctx context.Context, src model.Source) (search.Doc, error) {
	body := ""
	if src.IsText {
		data, err := s.Blobs.Get(src.SHA256)
		if err != nil {
			return search.Doc{}, err
		}
		body = string(data)
	}
	return search.Doc{
		Kind:      model.KindSource,
		ID:        src.ID,
		ProjectID: src.ProjectID,
		Title:     src.Title,
		Body:      body,
		UpdatedAt: src.CreatedAt,
	}, nil
}
