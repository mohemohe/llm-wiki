package wiki

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/mohemohe/llm-wiki/internal/model"
)

var validLogKinds = map[string]bool{
	model.LogIngest: true,
	model.LogQuery:  true,
	model.LogLint:   true,
	model.LogEdit:   true,
	model.LogNote:   true,
}

func validateLogInput(in model.LogInput) error {
	if !validLogKinds[in.Kind] {
		return model.ErrValidation("log kind must be ingest, query, lint, edit or note")
	}
	if strings.TrimSpace(in.Title) == "" {
		return model.ErrValidation("log title is required")
	}
	if utf8.RuneCountInString(in.Title) > maxTitleRunes {
		return model.ErrValidation("log title is too long")
	}
	if len(in.Body) > maxLogBodyBytes {
		return model.ErrValidation("log body is too large (max 64 KiB)")
	}
	return nil
}

func (s *Service) AppendLog(ctx context.Context, actor model.Actor, projectSlug string, in model.LogInput) (model.LogEntry, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.LogEntry{}, err
	}
	var entry model.LogEntry
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		entry, err = s.appendLogTx(ctx, tx, project, actor, in)
		return err
	})
	return entry, err
}

func (s *Service) appendLogTx(ctx context.Context, tx *sql.Tx, project model.Project, actor model.Actor, in model.LogInput) (model.LogEntry, error) {
	if err := validateLogInput(in); err != nil {
		return model.LogEntry{}, err
	}
	pageIDs := make([]string, 0, len(in.PageRefs))
	seenPages := map[string]bool{}
	for _, ref := range in.PageRefs {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		page, err := s.resolvePage(ctx, tx, project.ID, ref, true)
		if err != nil {
			return model.LogEntry{}, model.ErrValidation("page reference not found: " + ref)
		}
		if !seenPages[page.ID] {
			seenPages[page.ID] = true
			pageIDs = append(pageIDs, page.ID)
		}
	}
	sourceIDs, err := s.validateSourceIDs(ctx, tx, project.ID, in.SourceRefs)
	if err != nil {
		return model.LogEntry{}, err
	}
	now := s.nowTime()
	entry := model.LogEntry{
		ID:         newID(),
		ProjectID:  project.ID,
		Kind:       in.Kind,
		Title:      strings.TrimSpace(in.Title),
		Body:       in.Body,
		PageRefs:   pageIDs,
		SourceRefs: sourceIDs,
		ActorType:  actor.Type,
		ActorID:    actorID(actor),
		CreatedAt:  now,
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO log_entries(id, project_id, kind, title, body, page_refs_json, source_refs_json,
		actor_type, actor_id, created_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.ID, entry.ProjectID, entry.Kind, entry.Title, entry.Body, marshalStrings(entry.PageRefs),
		marshalStrings(entry.SourceRefs), entry.ActorType, entry.ActorID, timeString(now))
	return entry, err
}

func scanLog(sc rowScanner) (model.LogEntry, error) {
	var e model.LogEntry
	var pageRefs, sourceRefs, created string
	err := sc.Scan(&e.ID, &e.ProjectID, &e.Kind, &e.Title, &e.Body, &pageRefs, &sourceRefs, &e.ActorType, &e.ActorID, &created)
	if err != nil {
		return e, err
	}
	e.PageRefs = unmarshalStrings(pageRefs)
	e.SourceRefs = unmarshalStrings(sourceRefs)
	e.CreatedAt = parseTime(created)
	return e, nil
}

func (s *Service) ReadLog(ctx context.Context, actor model.Actor, projectSlug, kind string, limit, offset int) (model.LogListResult, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.LogListResult{}, err
	}
	if kind != "" && !validLogKinds[kind] {
		return model.LogListResult{}, model.ErrValidation("invalid log kind")
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	where := "project_id = ?"
	args := []any{project.ID}
	if kind != "" {
		where += " AND kind = ?"
		args = append(args, kind)
	}
	var total int
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM log_entries WHERE `+where, args...).Scan(&total); err != nil {
		return model.LogListResult{}, err
	}
	args = append(args, limit, offset)
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id, project_id, kind, title, body, page_refs_json, source_refs_json,
		actor_type, actor_id, created_at FROM log_entries WHERE `+where+` ORDER BY created_at DESC, rowid DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return model.LogListResult{}, err
	}
	defer rows.Close()
	entries := []model.LogEntry{}
	for rows.Next() {
		e, err := scanLog(rows)
		if err != nil {
			return model.LogListResult{}, err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return model.LogListResult{}, err
	}
	return model.LogListResult{Entries: entries, Total: total, Limit: limit, Offset: offset}, nil
}

func (s *Service) GenerateLogMarkdown(ctx context.Context, actor model.Actor, projectSlug string) (string, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return "", err
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id, project_id, kind, title, body, page_refs_json, source_refs_json,
		actor_type, actor_id, created_at FROM log_entries WHERE project_id = ? ORDER BY created_at ASC, rowid ASC`, project.ID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var sb strings.Builder
	for rows.Next() {
		e, err := scanLog(rows)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&sb, "## [%s] %s | %s\n\n", e.CreatedAt.Format("2006-01-02"), e.Kind, e.Title)
		if strings.TrimSpace(e.Body) != "" {
			sb.WriteString(strings.TrimRight(e.Body, "\n") + "\n\n")
		}
		if len(e.PageRefs) > 0 || len(e.SourceRefs) > 0 {
			fmt.Fprintf(&sb, "_pages: %s · sources: %s_\n\n", strings.Join(e.PageRefs, ", "), strings.Join(e.SourceRefs, ", "))
		}
	}
	return sb.String(), rows.Err()
}
