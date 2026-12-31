package wiki

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/mohemohe/llm-wiki/internal/model"
)

func (s *Service) ApplyChanges(ctx context.Context, actor model.Actor, projectSlug string, in model.BatchInput) (model.BatchResult, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, true)
	if err != nil {
		return model.BatchResult{}, err
	}
	if len(in.Operations) == 0 {
		return model.BatchResult{}, model.ErrValidation("operations must not be empty")
	}
	if len(in.Operations) > 100 {
		return model.BatchResult{}, model.ErrValidation("too many operations (max 100)")
	}
	var out model.BatchResult
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		touched := map[string]int{}
		results := make([]model.BatchOpResult, 0, len(in.Operations))
		for idx, op := range in.Operations {
			var page model.Page
			var err error
			switch op.Op {
			case "create_page":
				if op.Title == nil || strings.TrimSpace(*op.Title) == "" {
					return withOpError(model.ErrValidation("title is required for create_page"), idx, op.OpID)
				}
				if op.Body == nil {
					return withOpError(model.ErrValidation("body is required for create_page"), idx, op.OpID)
				}
				create := model.CreatePageInput{Title: *op.Title, Body: *op.Body, ChangeNote: op.ChangeNote}
				if op.Slug != nil {
					create.Slug = *op.Slug
				}
				if op.Type != nil {
					create.Type = *op.Type
				}
				if op.Summary != nil {
					create.Summary = *op.Summary
				}
				if op.Tags != nil {
					create.Tags = *op.Tags
				}
				if op.SourceIDs != nil {
					create.SourceIDs = *op.SourceIDs
				}
				page, err = s.createPageTx(ctx, tx, project, actor, create)
				if err != nil {
					return withOpError(err, idx, op.OpID)
				}
			case "update_page":
				if strings.TrimSpace(op.Ref) == "" {
					return withOpError(model.ErrValidation("ref is required for update_page"), idx, op.OpID)
				}
				if op.ExpectedRevision <= 0 {
					return withOpError(model.ErrValidation("expected_revision is required for update_page"), idx, op.OpID)
				}
				page, err = s.resolvePage(ctx, tx, project.ID, op.Ref, true)
				if err != nil {
					return withOpError(err, idx, op.OpID)
				}
				if prev, ok := touched[page.ID]; ok {
					return withOpError(model.ErrValidation(fmt.Sprintf("page %s is already modified by operation %d", page.ID, prev)), idx, op.OpID)
				}
				touched[page.ID] = idx
				update := model.UpdatePageInput{
					Title: op.Title, Slug: op.Slug, Type: op.Type, Summary: op.Summary, Body: op.Body,
					Tags: op.Tags, SourceIDs: op.SourceIDs, ChangeNote: op.ChangeNote,
				}
				page, err = s.updatePageTx(ctx, tx, project, actor, page, op.ExpectedRevision, update)
				if err != nil {
					return withOpError(err, idx, op.OpID)
				}
			case "delete_page":
				if strings.TrimSpace(op.Ref) == "" {
					return withOpError(model.ErrValidation("ref is required for delete_page"), idx, op.OpID)
				}
				if op.ExpectedRevision <= 0 {
					return withOpError(model.ErrValidation("expected_revision is required for delete_page"), idx, op.OpID)
				}
				if strings.TrimSpace(op.Reason) == "" {
					return withOpError(model.ErrValidation("reason is required for delete_page"), idx, op.OpID)
				}
				page, err = s.resolvePage(ctx, tx, project.ID, op.Ref, true)
				if err != nil {
					return withOpError(err, idx, op.OpID)
				}
				if prev, ok := touched[page.ID]; ok {
					return withOpError(model.ErrValidation(fmt.Sprintf("page %s is already modified by operation %d", page.ID, prev)), idx, op.OpID)
				}
				touched[page.ID] = idx
				page, err = s.deletePageTx(ctx, tx, project, actor, page, op.ExpectedRevision, op.Reason)
				if err != nil {
					return withOpError(err, idx, op.OpID)
				}
			default:
				return withOpError(model.ErrValidation("unknown operation: "+op.Op), idx, op.OpID)
			}
			if page.ID != "" {
				if prev, ok := touched[page.ID]; ok && op.Op != "create_page" && prev != idx {
					return withOpError(model.ErrValidation(fmt.Sprintf("page %s is already modified by operation %d", page.ID, prev)), idx, op.OpID)
				}
				touched[page.ID] = idx
			}
			results = append(results, model.BatchOpResult{
				OpID: op.OpID, Op: op.Op, PageID: page.ID, Slug: page.Slug, Revision: page.Revision, Status: page.Status,
			})
		}
		out.Results = results
		if in.Log != nil {
			entry, err := s.appendLogTx(ctx, tx, project, actor, *in.Log)
			if err != nil {
				return err
			}
			out.Log = &entry
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	s.tryFlush(ctx)
	return out, nil
}

func withOpError(err error, idx int, opID string) error {
	me := model.AsError(err)
	if me == nil {
		return err
	}
	details := map[string]any{}
	for k, v := range me.Details {
		details[k] = v
	}
	details["operation_index"] = idx
	if opID != "" {
		details["op_id"] = opID
	}
	return &model.Error{Code: me.Code, Message: me.Message, Status: me.Status, Details: details}
}
