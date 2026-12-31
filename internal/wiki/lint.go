package wiki

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/mohemohe/llm-wiki/internal/model"
)

func (s *Service) Lint(ctx context.Context, actor model.Actor, projectSlug string) (model.LintReport, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return model.LintReport{}, err
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT `+pageColumns+` FROM pages WHERE project_id = ? ORDER BY slug`, project.ID)
	if err != nil {
		return model.LintReport{}, err
	}
	var allPages []model.Page
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			rows.Close()
			return model.LintReport{}, err
		}
		allPages = append(allPages, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return model.LintReport{}, err
	}
	rows.Close()
	byID := map[string]model.Page{}
	bySlug := map[string]model.Page{}
	aliasToID := map[string]string{}
	var active []model.Page
	for _, p := range allPages {
		byID[p.ID] = p
		bySlug[p.Slug] = p
		if p.Status == model.StatusActive {
			active = append(active, p)
		}
	}
	aliasRows, err := s.Store.DB.QueryContext(ctx, `SELECT alias_slug, page_id FROM page_aliases WHERE project_id = ?`, project.ID)
	if err != nil {
		return model.LintReport{}, err
	}
	for aliasRows.Next() {
		var alias, id string
		if err := aliasRows.Scan(&alias, &id); err != nil {
			aliasRows.Close()
			return model.LintReport{}, err
		}
		aliasToID[alias] = id
	}
	aliasRows.Close()
	resolve := func(target string) (model.Page, bool) {
		if p, ok := bySlug[target]; ok {
			return p, true
		}
		if id, ok := aliasToID[target]; ok {
			p, ok := byID[id]
			return p, ok
		}
		return model.Page{}, false
	}
	linkRows, err := s.Store.DB.QueryContext(ctx, `SELECT from_page_id, target_slug FROM page_links WHERE project_id = ?`, project.ID)
	if err != nil {
		return model.LintReport{}, err
	}
	type rawLink struct{ from, target string }
	var links []rawLink
	for linkRows.Next() {
		var l rawLink
		if err := linkRows.Scan(&l.from, &l.target); err != nil {
			linkRows.Close()
			return model.LintReport{}, err
		}
		links = append(links, l)
	}
	linkRows.Close()
	activeIDs := map[string]bool{}
	for _, p := range active {
		activeIDs[p.ID] = true
	}
	findings := []model.LintFinding{}
	inbound := map[string]int{}
	for _, l := range links {
		if !activeIDs[l.from] {
			continue
		}
		target, ok := resolve(l.target)
		if !ok {
			findings = append(findings, model.LintFinding{
				Rule: "unresolved_link", Severity: "warning",
				Message: fmt.Sprintf("link target does not exist: %s", l.target),
				PageID:  l.from, PageSlug: byID[l.from].Slug, Target: l.target,
			})
			continue
		}
		if target.Status == model.StatusDeleted {
			findings = append(findings, model.LintFinding{
				Rule: "deleted_link", Severity: "warning",
				Message: fmt.Sprintf("link points to a deleted page: %s", target.Slug),
				PageID:  l.from, PageSlug: byID[l.from].Slug, Target: target.Slug,
			})
			continue
		}
		if target.ID != l.from {
			inbound[target.ID]++
		}
	}
	sourceIDs := map[string]bool{}
	allSourceRows, err := s.Store.DB.QueryContext(ctx, `SELECT `+sourceColumns+` FROM sources WHERE project_id = ? ORDER BY id`, project.ID)
	if err != nil {
		return model.LintReport{}, err
	}
	allSources := []model.Source{}
	for allSourceRows.Next() {
		src, err := scanSource(allSourceRows)
		if err != nil {
			allSourceRows.Close()
			return model.LintReport{}, err
		}
		allSources = append(allSources, src)
	}
	allSourceRows.Close()
	now := s.nowTime()
	staleBefore := now.AddDate(0, 0, -90)
	for _, p := range active {
		if inbound[p.ID] == 0 {
			findings = append(findings, model.LintFinding{
				Rule: "orphan_page", Severity: "info", Message: "no active page links to this page",
				PageID: p.ID, PageSlug: p.Slug,
			})
		}
		if strings.TrimSpace(p.Summary) == "" {
			findings = append(findings, model.LintFinding{
				Rule: "missing_summary", Severity: "warning", Message: "page has no summary",
				PageID: p.ID, PageSlug: p.Slug,
			})
		}
		ids, err := s.loadSourceIDs(ctx, s.Store.DB, p.ID)
		if err != nil {
			return model.LintReport{}, err
		}
		if len(ids) == 0 {
			findings = append(findings, model.LintFinding{
				Rule: "missing_sources", Severity: "info", Message: "page has no linked raw sources",
				PageID: p.ID, PageSlug: p.Slug,
			})
		}
		for _, id := range ids {
			sourceIDs[id] = true
		}
		if p.UpdatedAt.Before(staleBefore) {
			findings = append(findings, model.LintFinding{
				Rule: "stale_page", Severity: "info",
				Message: "page has not been updated in 90 days",
				PageID:  p.ID, PageSlug: p.Slug,
			})
		}
	}
	for _, src := range allSources {
		if !sourceIDs[src.ID] {
			findings = append(findings, model.LintFinding{
				Rule: "unreferenced_source", Severity: "info",
				Message: "source is not referenced by any active page",
				SourceID: src.ID, Target: src.Title,
			})
		}
	}
	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Rule != findings[j].Rule {
			return findings[i].Rule < findings[j].Rule
		}
		if findings[i].PageSlug != findings[j].PageSlug {
			return findings[i].PageSlug < findings[j].PageSlug
		}
		return findings[i].Target < findings[j].Target
	})
	return model.LintReport{ProjectSlug: project.Slug, Findings: findings, GeneratedAt: now}, nil
}

func (s *Service) GenerateIndexMarkdown(ctx context.Context, actor model.Actor, projectSlug string) (string, error) {
	project, err := s.authorizeProject(ctx, s.Store.DB, actor, projectSlug, false)
	if err != nil {
		return "", err
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT p.id, p.slug, p.title, p.type, p.summary, p.updated_at,
		(SELECT COUNT(*) FROM page_sources ps WHERE ps.page_id = p.id)
		FROM pages p WHERE p.project_id = ? AND p.status = 'active'
		ORDER BY CASE WHEN p.type = 'overview' THEN 0 ELSE 1 END, p.type, p.title, p.slug`, project.ID)
	if err != nil {
		return "", err
	}
	type idxPage struct {
		id, slug, title, typ, summary, updated string
		sources                                int
		tags                                   []string
	}
	var pages []idxPage
	for rows.Next() {
		var p idxPage
		if err := rows.Scan(&p.id, &p.slug, &p.title, &p.typ, &p.summary, &p.updated, &p.sources); err != nil {
			rows.Close()
			return "", err
		}
		pages = append(pages, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	rows.Close()
	for i := range pages {
		pages[i].tags, _ = s.loadTags(ctx, s.Store.DB, pages[i].id)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s Index\n\n", project.Name)
	sb.WriteString("> Generated from the database. Do not edit this file manually.\n\n")
	currentType := ""
	for _, p := range pages {
		if p.typ != currentType {
			currentType = p.typ
			fmt.Fprintf(&sb, "## %s\n\n", currentType)
		}
		line := fmt.Sprintf("- [%s](pages/%s.md)", escapeMarkdownText(p.title), p.slug)
		if strings.TrimSpace(p.summary) != "" {
			line += " — " + strings.TrimSpace(p.summary)
		}
		meta := []string{}
		if len(p.tags) > 0 {
			meta = append(meta, "tags: "+strings.Join(p.tags, ", "))
		}
		if t := parseTime(p.updated); !t.IsZero() {
			meta = append(meta, "updated: "+t.Format("2006-01-02"))
		}
		if p.sources > 0 {
			meta = append(meta, fmt.Sprintf("sources: %d", p.sources))
		}
		if len(meta) > 0 {
			line += " (" + strings.Join(meta, "; ") + ")"
		}
		sb.WriteString(line + "\n")
	}
	if len(pages) == 0 {
		sb.WriteString("_No pages yet._\n")
	}
	return sb.String(), nil
}

func escapeMarkdownText(s string) string {
	r := strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "*", "\\*", "_", "\\_")
	return r.Replace(s)
}
