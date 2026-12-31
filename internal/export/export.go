package export

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mohemohe/llm-wiki/internal/markdown"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

type frontmatter struct {
	ID        string   `yaml:"id"`
	Project   string   `yaml:"project"`
	Slug      string   `yaml:"slug"`
	Title     string   `yaml:"title"`
	Type      string   `yaml:"type"`
	Summary   string   `yaml:"summary"`
	Tags      []string `yaml:"tags"`
	SourceIDs []string `yaml:"source_ids"`
	Revision  int      `yaml:"revision"`
	UpdatedAt string   `yaml:"updated_at"`
}

// Run exports one project (or every project when projectSlug is empty) as a
// read-only Markdown vault. The database remains the source of truth.
func Run(ctx context.Context, svc *wiki.Service, outDir, projectSlug string) error {
	admin := model.Actor{Type: model.ActorAdmin, ID: "export", Name: "export", Admin: true}
	projects, err := svc.ListProjects(ctx, admin)
	if err != nil {
		return err
	}
	if projectSlug != "" {
		p, err := svc.GetProject(ctx, admin, projectSlug)
		if err != nil {
			return err
		}
		return exportProject(ctx, svc, admin, p, outDir)
	}
	for _, p := range projects {
		full, err := svc.GetProject(ctx, admin, p.Slug)
		if err != nil {
			return err
		}
		if err := exportProject(ctx, svc, admin, full, filepath.Join(outDir, p.Slug)); err != nil {
			return err
		}
	}
	return nil
}

func exportProject(ctx context.Context, svc *wiki.Service, actor model.Actor, project model.Project, outDir string) error {
	for _, dir := range []string{outDir, filepath.Join(outDir, "pages"), filepath.Join(outDir, "raw")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	// Resolve link targets to current slugs so exported links remain valid
	// after page renames.
	linkCache := map[string]string{}
	resolveLink := func(target string) string {
		t := model.LinkTarget(target)
		if slug, ok := linkCache[t]; ok {
			return slug
		}
		detail, err := svc.GetPage(ctx, actor, project.Slug, t, nil)
		if err != nil || detail.Page.Status != model.StatusActive {
			linkCache[t] = ""
			return ""
		}
		linkCache[t] = detail.Page.Slug
		return detail.Page.Slug
	}
	offset := 0
	for {
		list, err := svc.ListPages(ctx, actor, project.Slug, model.ListPagesInput{Limit: 200, Offset: offset})
		if err != nil {
			return err
		}
		for _, summary := range list.Pages {
			detail, err := svc.GetPage(ctx, actor, project.Slug, summary.ID, nil)
			if err != nil {
				return err
			}
			page := detail.Page
			body := markdown.TransformWikiLinks(page.Body, func(target, label string) string {
				slug := resolveLink(target)
				if slug == "" {
					return "[[" + target + "]]"
				}
				escaped := strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]").Replace(label)
				return fmt.Sprintf("[%s](%s.md)", escaped, slug)
			})
			fm := frontmatter{
				ID: page.ID, Project: project.Slug, Slug: page.Slug, Title: page.Title, Type: page.Type,
				Summary: page.Summary, Tags: page.Tags, SourceIDs: page.SourceIDs, Revision: page.Revision,
				UpdatedAt: page.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
			}
			y, err := yaml.Marshal(fm)
			if err != nil {
				return err
			}
			content := "---\n" + string(y) + "---\n\n# " + page.Title + "\n\n" + strings.TrimRight(body, "\n") + "\n"
			if err := os.WriteFile(filepath.Join(outDir, "pages", page.Slug+".md"), []byte(content), 0o640); err != nil {
				return err
			}
		}
		offset += len(list.Pages)
		if offset >= list.Total || len(list.Pages) == 0 {
			break
		}
	}
	index, err := svc.GenerateIndexMarkdown(ctx, actor, project.Slug)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "index.md"), []byte(index), 0o640); err != nil {
		return err
	}
	logMD, err := svc.GenerateLogMarkdown(ctx, actor, project.Slug)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "log.md"), []byte("# Log\n\n"+logMD), 0o640); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "schema.md"), []byte(project.Schema), 0o640); err != nil {
		return err
	}
	sources, err := svc.ListSources(ctx, actor, project.Slug)
	if err != nil {
		return err
	}
	for _, src := range sources {
		_, data, err := svc.GetSourceBytes(ctx, actor, project.Slug, src.ID)
		if err != nil {
			return err
		}
		name := src.OriginalFilename
		if name == "" {
			name = src.Title
		}
		name = safeName(src.ID + "-" + name)
		if err := os.WriteFile(filepath.Join(outDir, "raw", name), data, 0o640); err != nil {
			return err
		}
	}
	return nil
}

var unsafeFileChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(s string) string {
	s = strings.TrimSpace(s)
	s = unsafeFileChars.ReplaceAllString(s, "_")
	s = strings.Trim(s, "._-")
	if s == "" {
		s = "source"
	}
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}
