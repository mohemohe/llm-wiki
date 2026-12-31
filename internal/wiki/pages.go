package wiki

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/mohemohe/llm-wiki/internal/markdown"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/search"
)

const pageColumns = `id, project_id, slug, title, type, summary, body, status, revision,
	created_at, updated_at, created_by_type, created_by_id, updated_by_type, updated_by_id, deleted_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanPage(sc rowScanner) (model.Page, error) {
	var p model.Page
	var created, updated string
	var deleted sql.NullString
	err := sc.Scan(&p.ID, &p.ProjectID, &p.Slug, &p.Title, &p.Type, &p.Summary, &p.Body, &p.Status, &p.Revision,
		&created, &updated, &p.CreatedByType, &p.CreatedByID, &p.UpdatedByType, &p.UpdatedByID, &deleted)
	if err != nil {
		return p, err
	}
	p.CreatedAt = parseTime(created)
	p.UpdatedAt = parseTime(updated)
	p.DeletedAt = nullTime(deleted)
	return p, nil
}

func (s *Service) loadPageByID(ctx context.Context, q dbtx, projectID, id string) (model.Page, error) {
	p, err := scanPage(q.QueryRowContext(ctx, `SELECT `+pageColumns+` FROM pages WHERE project_id = ? AND id = ?`, projectID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, model.ErrNotFound("page not found")
	}
	return p, err
}

func (s *Service) loadPageBySlug(ctx context.Context, q dbtx, projectID, slug string, allowAlias bool) (model.Page, error) {
	p, err := scanPage(q.QueryRowContext(ctx, `SELECT `+pageColumns+` FROM pages WHERE project_id = ? AND slug = ?`, projectID, slug))
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	if !allowAlias {
		return p, model.ErrNotFound("page not found: " + slug)
	}
	p, err = scanPage(q.QueryRowContext(ctx, `SELECT `+pageColumns+` FROM pages
		WHERE project_id = ? AND id = (SELECT page_id FROM page_aliases WHERE project_id = ? AND alias_slug = ?)`,
		projectID, projectID, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return p, model.ErrNotFound("page not found: " + slug)
	}
	return p, err
}

func (s *Service) resolvePage(ctx context.Context, q dbtx, projectID, ref string, allowAlias bool) (model.Page, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return model.Page{}, model.ErrValidation("page reference is required")
	}
	p, err := scanPage(q.QueryRowContext(ctx, `SELECT `+pageColumns+` FROM pages WHERE project_id = ? AND id = ?`, projectID, ref))
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	slug, serr := model.NormalizeSlug(ref)
	if serr != nil {
		slug = model.LinkTarget(ref)
	}
	return s.loadPageBySlug(ctx, q, projectID, slug, allowAlias)
}

func (s *Service) loadTags(ctx context.Context, q dbtx, pageID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT tag FROM page_tags WHERE page_id = ? ORDER BY tag`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []string{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	return tags, rows.Err()
}

func (s *Service) loadSourceIDs(ctx context.Context, q dbtx, pageID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT source_id FROM page_sources WHERE page_id = ? ORDER BY source_id`, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Service) fillPage(ctx context.Context, q dbtx, p *model.Page) error {
	tags, err := s.loadTags(ctx, q, p.ID)
	if err != nil {
		return err
	}
	ids, err := s.loadSourceIDs(ctx, q, p.ID)
	if err != nil {
		return err
	}
	p.Tags = tags
	p.SourceIDs = ids
	return nil
}

func validateTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", model.ErrValidation("title is required")
	}
	if utf8.RuneCountInString(title) > maxTitleRunes {
		return "", model.ErrValidation(fmt.Sprintf("title is too long (max %d characters)", maxTitleRunes))
	}
	return title, nil
}

func validateSummary(summary string) (string, error) {
	summary = strings.TrimSpace(summary)
	if utf8.RuneCountInString(summary) > maxSummaryRunes {
		return "", model.ErrValidation(fmt.Sprintf("summary is too long (max %d characters)", maxSummaryRunes))
	}
	return summary, nil
}

func validateBody(body string) error {
	if len(body) > maxBodyBytes {
		return model.ErrValidation("page body is too large (max 1 MiB)")
	}
	return nil
}

func (s *Service) validateSourceIDs(ctx context.Context, q dbtx, projectID string, ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		var exists int
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sources WHERE project_id = ? AND id = ?`, projectID, id).Scan(&exists)
		if err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, model.ErrValidation("source not found in project: " + id)
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func (s *Service) slugAvailable(ctx context.Context, q dbtx, projectID, slug, excludePageID string) error {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pages WHERE project_id = ? AND slug = ? AND id <> ?`, projectID, slug, excludePageID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return model.ErrSlugConflict(slug)
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM page_aliases WHERE project_id = ? AND alias_slug = ? AND page_id <> ?`, projectID, slug, excludePageID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return model.ErrSlugConflict(slug)
	}
	return nil
}

func (s *Service) autoSlug(ctx context.Context, q dbtx, projectID, title string) (string, error) {
	base := model.Slugify(title)
	candidate := base
	for n := 2; n < 10000; n++ {
		err := s.slugAvailable(ctx, q, projectID, candidate, "")
		if err == nil {
			return candidate, nil
		}
		var me *model.Error
		if !errors.As(err, &me) || me.Code != model.CodeSlugConflict {
			return "", err
		}
		candidate = fmt.Sprintf("%s-%d", base, n)
	}
	return "", model.ErrValidation("unable to generate a unique slug")
}

func extractLinkRows(body string) []struct{ Target, Label string } {
	seen := map[string]bool{}
	var out []struct{ Target, Label string }
	for _, l := range markdown.ExtractWikiLinks(body) {
		target := model.LinkTarget(l.Target)
		if target == "" {
			continue
		}
		key := target + "\x00" + l.Label
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, struct{ Target, Label string }{Target: target, Label: l.Label})
	}
	return out
}

func replacePageTags(ctx context.Context, tx *sql.Tx, pageID string, tags []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM page_tags WHERE page_id = ?`, pageID); err != nil {
		return err
	}
	for _, t := range tags {
		if _, err := tx.ExecContext(ctx, `INSERT INTO page_tags(page_id, tag) VALUES(?, ?)`, pageID, t); err != nil {
			return err
		}
	}
	return nil
}

func replacePageSources(ctx context.Context, tx *sql.Tx, pageID string, sourceIDs []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM page_sources WHERE page_id = ?`, pageID); err != nil {
		return err
	}
	for _, id := range sourceIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO page_sources(page_id, source_id) VALUES(?, ?)`, pageID, id); err != nil {
			return err
		}
	}
	return nil
}

func replacePageLinks(ctx context.Context, tx *sql.Tx, projectID, pageID, body string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM page_links WHERE from_page_id = ?`, pageID); err != nil {
		return err
	}
	for _, l := range extractLinkRows(body) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO page_links(project_id, from_page_id, target_slug, label) VALUES(?, ?, ?, ?)`,
			projectID, pageID, l.Target, l.Label); err != nil {
			return err
		}
	}
	return nil
}

func insertRevision(ctx context.Context, tx *sql.Tx, p model.Page, changeNote string, actor model.Actor, now string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO page_revisions(page_id, revision, slug, title, type, summary, body,
		tags_json, source_ids_json, status, change_note, actor_type, actor_id, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Revision, p.Slug, p.Title, p.Type, p.Summary, p.Body,
		marshalStrings(p.Tags), marshalStrings(p.SourceIDs), p.Status, changeNote,
		actor.Type, actorID(actor), now)
	return err
}

func enqueueOutbox(ctx context.Context, tx *sql.Tx, kind, entityID, projectID string, revision int, op, now string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO search_outbox(entity_kind, entity_id, project_id, revision, op, created_at)
		VALUES(?, ?, ?, ?, ?, ?)`, kind, entityID, projectID, revision, op, now)
	return err
}

func (s *Service) CreatePage(ctx context.Context, actor model.Actor, projectSlug string, in model.CreatePageInput) (model.Page, error) {
	p, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.Page{}, err
	}
	var out model.Page
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = s.createPageTx(ctx, tx, p, actor, in)
		return err
	})
	if err != nil {
		return out, err
	}
	s.tryFlush(ctx)
	return out, nil
}

func (s *Service) createPageTx(ctx context.Context, tx *sql.Tx, project model.Project, actor model.Actor, in model.CreatePageInput) (model.Page, error) {
	title, err := validateTitle(in.Title)
	if err != nil {
		return model.Page{}, err
	}
	summary, err := validateSummary(in.Summary)
	if err != nil {
		return model.Page{}, err
	}
	if err := validateBody(in.Body); err != nil {
		return model.Page{}, err
	}
	tags, err := model.NormalizeTags(in.Tags)
	if err != nil {
		return model.Page{}, model.ErrValidation("tags: " + err.Error())
	}
	sourceIDs, err := s.validateSourceIDs(ctx, tx, project.ID, in.SourceIDs)
	if err != nil {
		return model.Page{}, err
	}
	var slug string
	if strings.TrimSpace(in.Slug) != "" {
		slug, err = model.NormalizeSlug(in.Slug)
		if err != nil {
			return model.Page{}, model.ErrValidation("slug: " + err.Error())
		}
		if err := s.slugAvailable(ctx, tx, project.ID, slug, ""); err != nil {
			return model.Page{}, err
		}
	} else {
		slug, err = s.autoSlug(ctx, tx, project.ID, title)
		if err != nil {
			return model.Page{}, err
		}
	}
	now := s.nowTime()
	page := model.Page{
		ID:            newID(),
		ProjectID:     project.ID,
		ProjectSlug:   project.Slug,
		Slug:          slug,
		Title:         title,
		Type:          model.NormalizeType(in.Type),
		Summary:       summary,
		Body:          in.Body,
		Tags:          tags,
		SourceIDs:     sourceIDs,
		Status:        model.StatusActive,
		Revision:      1,
		CreatedAt:     now,
		UpdatedAt:     now,
		CreatedByType: actor.Type,
		CreatedByID:   actorID(actor),
		UpdatedByType: actor.Type,
		UpdatedByID:   actorID(actor),
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO pages(id, project_id, slug, title, type, summary, body, status, revision,
		created_at, updated_at, created_by_type, created_by_id, updated_by_type, updated_by_id)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		page.ID, page.ProjectID, page.Slug, page.Title, page.Type, page.Summary, page.Body, page.Status, page.Revision,
		timeString(now), timeString(now), page.CreatedByType, page.CreatedByID, page.UpdatedByType, page.UpdatedByID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return page, model.ErrSlugConflict(page.Slug)
		}
		return page, err
	}
	if err := replacePageTags(ctx, tx, page.ID, page.Tags); err != nil {
		return page, err
	}
	if err := replacePageSources(ctx, tx, page.ID, page.SourceIDs); err != nil {
		return page, err
	}
	if err := replacePageLinks(ctx, tx, project.ID, page.ID, page.Body); err != nil {
		return page, err
	}
	note := in.ChangeNote
	if note == "" {
		note = "created"
	}
	if err := insertRevision(ctx, tx, page, note, actor, timeString(now)); err != nil {
		return page, err
	}
	if err := enqueueOutbox(ctx, tx, model.KindPage, page.ID, project.ID, page.Revision, "upsert", timeString(now)); err != nil {
		return page, err
	}
	return page, nil
}

func (s *Service) UpdatePage(ctx context.Context, actor model.Actor, projectSlug, ref string, expectedRevision int, in model.UpdatePageInput) (model.Page, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.Page{}, err
	}
	var out model.Page
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		page, err := s.resolvePage(ctx, tx, project.ID, ref, true)
		if err != nil {
			return err
		}
		out, err = s.updatePageTx(ctx, tx, project, actor, page, expectedRevision, in)
		return err
	})
	if err != nil {
		return out, err
	}
	s.tryFlush(ctx)
	return out, nil
}

func (s *Service) updatePageTx(ctx context.Context, tx *sql.Tx, project model.Project, actor model.Actor, page model.Page, expectedRevision int, in model.UpdatePageInput) (model.Page, error) {
	if page.Revision != expectedRevision {
		return page, model.ErrRevisionConflict(page.Revision, s.snapshotForConflict(ctx, tx, page))
	}
	if page.Status == model.StatusDeleted {
		return page, model.ErrValidation("page is deleted; restore it before updating")
	}
	oldSlug := page.Slug
	if in.Title != nil {
		title, err := validateTitle(*in.Title)
		if err != nil {
			return page, err
		}
		page.Title = title
	}
	if in.Type != nil {
		page.Type = model.NormalizeType(*in.Type)
	}
	if in.Summary != nil {
		summary, err := validateSummary(*in.Summary)
		if err != nil {
			return page, err
		}
		page.Summary = summary
	}
	if in.Body != nil {
		if err := validateBody(*in.Body); err != nil {
			return page, err
		}
		page.Body = *in.Body
	}
	if in.Tags != nil {
		tags, err := model.NormalizeTags(*in.Tags)
		if err != nil {
			return page, model.ErrValidation("tags: " + err.Error())
		}
		page.Tags = tags
	}
	if in.SourceIDs != nil {
		ids, err := s.validateSourceIDs(ctx, tx, project.ID, *in.SourceIDs)
		if err != nil {
			return page, err
		}
		page.SourceIDs = ids
	}
	if in.Slug != nil {
		newSlug, err := model.NormalizeSlug(*in.Slug)
		if err != nil {
			return page, model.ErrValidation("slug: " + err.Error())
		}
		if newSlug != oldSlug {
			if err := s.slugAvailable(ctx, tx, project.ID, newSlug, page.ID); err != nil {
				return page, err
			}
			// If the new slug was an alias owned by this page, free it.
			if _, err := tx.ExecContext(ctx, `DELETE FROM page_aliases WHERE project_id = ? AND alias_slug = ? AND page_id = ?`,
				project.ID, newSlug, page.ID); err != nil {
				return page, err
			}
			// Reserve the old slug so existing links keep working.
			if _, err := tx.ExecContext(ctx, `INSERT INTO page_aliases(project_id, alias_slug, page_id) VALUES(?, ?, ?)`,
				project.ID, oldSlug, page.ID); err != nil {
				if strings.Contains(strings.ToLower(err.Error()), "unique") {
					return page, model.ErrSlugConflict(oldSlug)
				}
				return page, err
			}
			page.Slug = newSlug
		}
	}
	now := s.nowTime()
	page.Revision++
	page.UpdatedAt = now
	page.UpdatedByType = actor.Type
	page.UpdatedByID = actorID(actor)
	_, err := tx.ExecContext(ctx, `UPDATE pages SET slug = ?, title = ?, type = ?, summary = ?, body = ?, revision = ?,
		updated_at = ?, updated_by_type = ?, updated_by_id = ? WHERE id = ?`,
		page.Slug, page.Title, page.Type, page.Summary, page.Body, page.Revision, timeString(now), page.UpdatedByType, page.UpdatedByID, page.ID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return page, model.ErrSlugConflict(page.Slug)
		}
		return page, err
	}
	if err := replacePageTags(ctx, tx, page.ID, page.Tags); err != nil {
		return page, err
	}
	if err := replacePageSources(ctx, tx, page.ID, page.SourceIDs); err != nil {
		return page, err
	}
	if err := replacePageLinks(ctx, tx, project.ID, page.ID, page.Body); err != nil {
		return page, err
	}
	if err := insertRevision(ctx, tx, page, in.ChangeNote, actor, timeString(now)); err != nil {
		return page, err
	}
	if err := enqueueOutbox(ctx, tx, model.KindPage, page.ID, project.ID, page.Revision, "upsert", timeString(now)); err != nil {
		return page, err
	}
	page.ProjectSlug = project.Slug
	return page, nil
}

func (s *Service) snapshotForConflict(ctx context.Context, q dbtx, page model.Page) model.Page {
	_ = s.fillPage(ctx, q, &page)
	return page
}

func (s *Service) DeletePage(ctx context.Context, actor model.Actor, projectSlug, ref string, expectedRevision int, reason string) (model.Page, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.Page{}, err
	}
	if strings.TrimSpace(reason) == "" {
		return model.Page{}, model.ErrValidation("deletion reason is required")
	}
	var out model.Page
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		page, err := s.resolvePage(ctx, tx, project.ID, ref, true)
		if err != nil {
			return err
		}
		out, err = s.deletePageTx(ctx, tx, project, actor, page, expectedRevision, reason)
		return err
	})
	if err != nil {
		return out, err
	}
	s.tryFlush(ctx)
	return out, nil
}

func (s *Service) deletePageTx(ctx context.Context, tx *sql.Tx, project model.Project, actor model.Actor, page model.Page, expectedRevision int, reason string) (model.Page, error) {
	if page.Revision != expectedRevision {
		return page, model.ErrRevisionConflict(page.Revision, s.snapshotForConflict(ctx, tx, page))
	}
	if page.Status == model.StatusDeleted {
		return page, model.ErrValidation("page is already deleted")
	}
	if err := s.fillPage(ctx, tx, &page); err != nil {
		return page, err
	}
	now := s.nowTime()
	page.Status = model.StatusDeleted
	page.Revision++
	page.UpdatedAt = now
	page.UpdatedByType = actor.Type
	page.UpdatedByID = actorID(actor)
	page.DeletedAt = &now
	_, err := tx.ExecContext(ctx, `UPDATE pages SET status = ?, revision = ?, updated_at = ?, updated_by_type = ?, updated_by_id = ?, deleted_at = ? WHERE id = ?`,
		page.Status, page.Revision, timeString(now), page.UpdatedByType, page.UpdatedByID, timeString(now), page.ID)
	if err != nil {
		return page, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM page_links WHERE from_page_id = ?`, page.ID); err != nil {
		return page, err
	}
	if err := insertRevision(ctx, tx, page, reason, actor, timeString(now)); err != nil {
		return page, err
	}
	if err := enqueueOutbox(ctx, tx, model.KindPage, page.ID, project.ID, page.Revision, "delete", timeString(now)); err != nil {
		return page, err
	}
	page.ProjectSlug = project.Slug
	return page, nil
}

func (s *Service) RestorePage(ctx context.Context, actor model.Actor, projectSlug, ref string, expectedRevision int) (model.Page, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.Page{}, err
	}
	var out model.Page
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		page, err := s.resolvePage(ctx, tx, project.ID, ref, true)
		if err != nil {
			return err
		}
		if page.Revision != expectedRevision {
			return model.ErrRevisionConflict(page.Revision, s.snapshotForConflict(ctx, tx, page))
		}
		if page.Status != model.StatusDeleted {
			return model.ErrValidation("page is not deleted")
		}
		if err := s.fillPage(ctx, tx, &page); err != nil {
			return err
		}
		now := s.nowTime()
		page.Status = model.StatusActive
		page.Revision++
		page.UpdatedAt = now
		page.UpdatedByType = actor.Type
		page.UpdatedByID = actorID(actor)
		page.DeletedAt = nil
		_, err = tx.ExecContext(ctx, `UPDATE pages SET status = ?, revision = ?, updated_at = ?, updated_by_type = ?, updated_by_id = ?, deleted_at = NULL WHERE id = ?`,
			page.Status, page.Revision, timeString(now), page.UpdatedByType, page.UpdatedByID, page.ID)
		if err != nil {
			return err
		}
		if err := replacePageLinks(ctx, tx, project.ID, page.ID, page.Body); err != nil {
			return err
		}
		if err := insertRevision(ctx, tx, page, "restored", actor, timeString(now)); err != nil {
			return err
		}
		if err := enqueueOutbox(ctx, tx, model.KindPage, page.ID, project.ID, page.Revision, "upsert", timeString(now)); err != nil {
			return err
		}
		page.ProjectSlug = project.Slug
		out = page
		return nil
	})
	if err != nil {
		return out, err
	}
	s.tryFlush(ctx)
	return out, nil
}

func (s *Service) RevertToRevision(ctx context.Context, actor model.Actor, projectSlug, ref string, targetRevision, expectedRevision int) (model.Page, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.Page{}, err
	}
	var out model.Page
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		page, err := s.resolvePage(ctx, tx, project.ID, ref, true)
		if err != nil {
			return err
		}
		if page.Status == model.StatusDeleted {
			return model.ErrValidation("page is deleted; restore it before reverting")
		}
		target, err := s.loadRevisionTx(ctx, tx, page.ID, targetRevision)
		if err != nil {
			return err
		}
		in := model.UpdatePageInput{
			Title:      &target.Title,
			Type:       &target.Type,
			Summary:    &target.Summary,
			Body:       &target.Body,
			Tags:       &target.Tags,
			SourceIDs:  &target.SourceIDs,
			ChangeNote: fmt.Sprintf("reverted to revision %d", targetRevision),
		}
		out, err = s.updatePageTx(ctx, tx, project, actor, page, expectedRevision, in)
		return err
	})
	if err != nil {
		return out, err
	}
	s.tryFlush(ctx)
	return out, nil
}

func (s *Service) loadRevisionTx(ctx context.Context, q dbtx, pageID string, revision int) (model.Revision, error) {
	var r model.Revision
	var tags, ids, created string
	err := q.QueryRowContext(ctx, `SELECT page_id, revision, slug, title, type, summary, body, tags_json, source_ids_json,
		status, change_note, actor_type, actor_id, created_at FROM page_revisions WHERE page_id = ? AND revision = ?`, pageID, revision).
		Scan(&r.PageID, &r.Revision, &r.Slug, &r.Title, &r.Type, &r.Summary, &r.Body, &tags, &ids, &r.Status, &r.ChangeNote, &r.ActorType, &r.ActorID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return r, model.ErrNotFound(fmt.Sprintf("revision %d not found", revision))
	}
	if err != nil {
		return r, err
	}
	r.Tags = unmarshalStrings(tags)
	r.SourceIDs = unmarshalStrings(ids)
	r.CreatedAt = parseTime(created)
	return r, nil
}

func (s *Service) GetPage(ctx context.Context, actor model.Actor, projectSlug, ref string, revision *int) (model.PageDetail, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.PageDetail{}, err
	}
	page, err := s.resolvePage(ctx, s.Store.DB, project.ID, ref, true)
	if err != nil {
		return model.PageDetail{}, err
	}
	page.ProjectSlug = project.Slug
	detail := model.PageDetail{}
	if revision != nil {
		rev, err := s.loadRevisionTx(ctx, s.Store.DB, page.ID, *revision)
		if err != nil {
			return detail, err
		}
		snap := page
		snap.Slug = rev.Slug
		snap.Title = rev.Title
		snap.Type = rev.Type
		snap.Summary = rev.Summary
		snap.Body = rev.Body
		snap.Tags = rev.Tags
		snap.SourceIDs = rev.SourceIDs
		snap.Status = rev.Status
		snap.Revision = rev.Revision
		snap.UpdatedAt = rev.CreatedAt
		snap.UpdatedByType = rev.ActorType
		snap.UpdatedByID = rev.ActorID
		snap.DeletedAt = nil
		detail.Page = snap
		detail.RevisionOf = revision
		detail.Outgoing = s.resolveOutgoing(ctx, project.ID, snap.Body)
		detail.Sources = s.loadSourcesByIDs(ctx, project, rev.SourceIDs)
		detail.Backlinks = []model.PageRef{}
		return detail, nil
	}
	if err := s.fillPage(ctx, s.Store.DB, &page); err != nil {
		return detail, err
	}
	detail.Page = page
	detail.Outgoing = s.resolveOutgoingFromDB(ctx, project.ID, page.ID)
	detail.Backlinks = s.backlinks(ctx, project.ID, page.ID, page.Slug)
	detail.Sources = s.loadSourcesByIDs(ctx, project, page.SourceIDs)
	return detail, nil
}

func (s *Service) resolveOutgoing(ctx context.Context, projectID, body string) []model.Link {
	links := []model.Link{}
	for _, l := range extractLinkRows(body) {
		target, err := s.resolvePage(ctx, s.Store.DB, projectID, l.Target, true)
		link := model.Link{Target: l.Target, Label: l.Label}
		if err != nil {
			links = append(links, link)
			continue
		}
		link.Resolved = true
		link.PageID = target.ID
		link.PageSlug = target.Slug
		link.Status = target.Status
		links = append(links, link)
	}
	return links
}

func (s *Service) resolveOutgoingFromDB(ctx context.Context, projectID, pageID string) []model.Link {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT target_slug, label FROM page_links WHERE from_page_id = ? ORDER BY id`, pageID)
	if err != nil {
		return []model.Link{}
	}
	type raw struct{ target, label string }
	var items []raw
	for rows.Next() {
		var r raw
		if err := rows.Scan(&r.target, &r.label); err == nil {
			items = append(items, r)
		}
	}
	rows.Close()
	links := make([]model.Link, 0, len(items))
	for _, it := range items {
		link := model.Link{Target: it.target, Label: it.label}
		target, err := s.loadPageBySlug(ctx, s.Store.DB, projectID, it.target, true)
		if err == nil {
			link.Resolved = true
			link.PageID = target.ID
			link.PageSlug = target.Slug
			link.Status = target.Status
		}
		links = append(links, link)
	}
	return links
}

func (s *Service) backlinks(ctx context.Context, projectID, pageID, slug string) []model.PageRef {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT DISTINCT p.id, p.slug, p.title, p.type, p.status
		FROM page_links l JOIN pages p ON p.id = l.from_page_id
		WHERE l.project_id = ? AND p.status = 'active' AND p.id <> ? AND (
			l.target_slug = ? OR l.target_slug IN (
				SELECT alias_slug FROM page_aliases WHERE project_id = ? AND page_id = ?
			)
		) ORDER BY p.title`, projectID, pageID, slug, projectID, pageID)
	if err != nil {
		return []model.PageRef{}
	}
	defer rows.Close()
	refs := []model.PageRef{}
	for rows.Next() {
		var r model.PageRef
		if err := rows.Scan(&r.ID, &r.Slug, &r.Title, &r.Type, &r.Status); err == nil {
			refs = append(refs, r)
		}
	}
	return refs
}

func (s *Service) loadSourcesByIDs(ctx context.Context, project model.Project, ids []string) []model.Source {
	out := make([]model.Source, 0, len(ids))
	for _, id := range ids {
		src, err := s.loadSourceByID(ctx, s.Store.DB, project.ID, id)
		if err != nil {
			continue
		}
		src.ProjectSlug = project.Slug
		out = append(out, src)
	}
	return out
}

func (s *Service) ListPages(ctx context.Context, actor model.Actor, projectSlug string, in model.ListPagesInput) (model.ListPagesResult, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.ListPagesResult{}, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := in.Offset
	if offset < 0 {
		offset = 0
	}
	where := []string{"p.project_id = ?", "p.status = 'active'"}
	args := []any{project.ID}
	if in.Type != "" {
		where = append(where, "p.type = ?")
		args = append(args, model.NormalizeType(in.Type))
	}
	if in.Tag != "" {
		tag, err := model.NormalizeTag(in.Tag)
		if err != nil {
			return model.ListPagesResult{}, model.ErrValidation("tag: " + err.Error())
		}
		where = append(where, "EXISTS (SELECT 1 FROM page_tags t WHERE t.page_id = p.id AND t.tag = ?)")
		args = append(args, tag)
	}
	whereSQL := strings.Join(where, " AND ")
	var total int
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pages p WHERE `+whereSQL, args...).Scan(&total); err != nil {
		return model.ListPagesResult{}, err
	}
	order := "p.type, p.title, p.slug"
	switch in.Sort {
	case "title":
		order = "p.title, p.slug"
	case "updated":
		order = "p.updated_at DESC, p.slug"
	}
	query := `SELECT p.id, p.slug, p.title, p.type, p.summary, p.status, p.revision, p.updated_at,
		(SELECT COUNT(*) FROM page_sources ps WHERE ps.page_id = p.id)
		FROM pages p WHERE ` + whereSQL + ` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.Store.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return model.ListPagesResult{}, err
	}
	var pages []model.PageSummary
	for rows.Next() {
		var p model.PageSummary
		var updated string
		if err := rows.Scan(&p.ID, &p.Slug, &p.Title, &p.Type, &p.Summary, &p.Status, &p.Revision, &updated, &p.SourceCount); err != nil {
			rows.Close()
			return model.ListPagesResult{}, err
		}
		p.ProjectSlug = project.Slug
		p.UpdatedAt = parseTime(updated)
		pages = append(pages, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return model.ListPagesResult{}, err
	}
	rows.Close()
	for i := range pages {
		tags, err := s.loadTags(ctx, s.Store.DB, pages[i].ID)
		if err != nil {
			return model.ListPagesResult{}, err
		}
		pages[i].Tags = tags
	}
	if pages == nil {
		pages = []model.PageSummary{}
	}
	return model.ListPagesResult{Project: project.Slug, Pages: pages, Total: total, Limit: limit, Offset: offset}, nil
}

func (s *Service) History(ctx context.Context, actor model.Actor, projectSlug, ref string, diffFrom, diffTo int) (model.HistoryResult, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.HistoryResult{}, err
	}
	page, err := s.resolvePage(ctx, s.Store.DB, project.ID, ref, true)
	if err != nil {
		return model.HistoryResult{}, err
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT revision, slug, title, type, summary, status, change_note,
		actor_type, actor_id, created_at FROM page_revisions WHERE page_id = ? ORDER BY revision DESC`, page.ID)
	if err != nil {
		return model.HistoryResult{}, err
	}
	var entries []model.HistoryEntry
	for rows.Next() {
		var e model.HistoryEntry
		var created string
		if err := rows.Scan(&e.Revision, &e.Slug, &e.Title, &e.Type, &e.Summary, &e.Status, &e.ChangeNote, &e.ActorType, &e.ActorID, &created); err != nil {
			rows.Close()
			return model.HistoryResult{}, err
		}
		e.CreatedAt = parseTime(created)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return model.HistoryResult{}, err
	}
	rows.Close()
	if entries == nil {
		entries = []model.HistoryEntry{}
	}
	res := model.HistoryResult{PageID: page.ID, Slug: page.Slug, Entries: entries}
	if diffFrom > 0 && diffTo > 0 {
		from, err := s.loadRevisionTx(ctx, s.Store.DB, page.ID, diffFrom)
		if err != nil {
			return res, err
		}
		to, err := s.loadRevisionTx(ctx, s.Store.DB, page.ID, diffTo)
		if err != nil {
			return res, err
		}
		res.DiffFrom = diffFrom
		res.DiffTo = diffTo
		res.Diff = markdown.LineDiff(from.Body, to.Body)
	}
	return res, nil
}

func (s *Service) pageDoc(ctx context.Context, q dbtx, page model.Page) (search.Doc, error) {
	tags, err := s.loadTags(ctx, q, page.ID)
	if err != nil {
		return search.Doc{}, err
	}
	return search.Doc{
		Kind:      model.KindPage,
		ID:        page.ID,
		ProjectID: page.ProjectID,
		Slug:      page.Slug,
		Title:     page.Title,
		Summary:   page.Summary,
		Body:      page.Body,
		Type:      page.Type,
		Tags:      tags,
		Revision:  page.Revision,
		UpdatedAt: page.UpdatedAt,
	}, nil
}
