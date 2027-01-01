package wiki

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/search"
	"github.com/mohemohe/llm-wiki/internal/store"
)

const (
	maxBodyBytes    = 1 << 20
	maxTitleRunes   = 200
	maxSummaryRunes = 500
	maxLogBodyBytes = 64 << 10
	defaultUpload   = 10 << 20
)

type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type Service struct {
	Store          *store.Store
	Blobs          *blob.Store
	Search         *search.Index
	Logger         *slog.Logger
	MaxUploadBytes int64
	now            func() time.Time
	flushMu        sync.Mutex
}

type Options struct {
	Logger         *slog.Logger
	MaxUploadBytes int64
	Now            func() time.Time
}

func New(st *store.Store, blobs *blob.Store, idx *search.Index, opts Options) *Service {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	maxUpload := opts.MaxUploadBytes
	if maxUpload <= 0 {
		maxUpload = defaultUpload
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Service{Store: st, Blobs: blobs, Search: idx, Logger: logger, MaxUploadBytes: maxUpload, now: now}
}

func newID() string { return ulid.Make().String() }

func (s *Service) nowTime() time.Time { return s.now().UTC() }

const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func timeString(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(v string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, v)
	return t
}

func nullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

func marshalStrings(v []string) string {
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func unmarshalStrings(v string) []string {
	var out []string
	_ = json.Unmarshal([]byte(v), &out)
	if out == nil {
		out = []string{}
	}
	return out
}

func actorID(a model.Actor) string {
	return a.ID
}

func (s *Service) loadProjectBySlug(ctx context.Context, q dbtx, slug string) (model.Project, error) {
	var p model.Project
	var created, updated string
	err := q.QueryRowContext(ctx, `SELECT id, slug, name, description, schema_md, created_at, updated_at
		FROM projects WHERE slug = ?`, slug).Scan(&p.ID, &p.Slug, &p.Name, &p.Description, &p.Schema, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, model.ErrNotFound("project not found: " + slug)
	}
	if err != nil {
		return p, err
	}
	p.CreatedAt = parseTime(created)
	p.UpdatedAt = parseTime(updated)
	return p, nil
}

func (s *Service) loadProjectByID(ctx context.Context, q dbtx, id string) (model.Project, error) {
	var p model.Project
	var created, updated string
	err := q.QueryRowContext(ctx, `SELECT id, slug, name, description, schema_md, created_at, updated_at
		FROM projects WHERE id = ?`, id).Scan(&p.ID, &p.Slug, &p.Name, &p.Description, &p.Schema, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, model.ErrNotFound("project not found")
	}
	if err != nil {
		return p, err
	}
	p.CreatedAt = parseTime(created)
	p.UpdatedAt = parseTime(updated)
	return p, nil
}

func (s *Service) ListProjects(ctx context.Context) ([]model.ProjectInfo, error) {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id, slug, name, description, schema_md, created_at, updated_at FROM projects ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var projects []model.Project
	for rows.Next() {
		var p model.Project
		var created, updated string
		if err := rows.Scan(&p.ID, &p.Slug, &p.Name, &p.Description, &p.Schema, &created, &updated); err != nil {
			return nil, err
		}
		p.CreatedAt = parseTime(created)
		p.UpdatedAt = parseTime(updated)
		// List views intentionally omit the (potentially large) schema;
		// use GetSchema or GetProject when the full document is needed.
		p.Schema = ""
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]model.ProjectInfo, 0, len(projects))
	for _, p := range projects {
		var stats model.ProjectStats
		_ = s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pages WHERE project_id = ? AND status = 'active'`, p.ID).Scan(&stats.Pages)
		_ = s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sources WHERE project_id = ?`, p.ID).Scan(&stats.Sources)
		_ = s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM log_entries WHERE project_id = ?`, p.ID).Scan(&stats.LogEntries)
		out = append(out, model.ProjectInfo{Project: p, Stats: stats})
	}
	return out, nil
}

func (s *Service) GetProject(ctx context.Context, slug string) (model.Project, error) {
	return s.loadProjectBySlug(ctx, s.Store.DB, slug)
}

func (s *Service) CreateProject(ctx context.Context, slug, name, description string) (model.Project, error) {
	slug, err := model.NormalizeSlug(slug)
	if err != nil {
		return model.Project{}, model.ErrValidation("project slug: " + err.Error())
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return model.Project{}, model.ErrValidation("project name is required")
	}
	if utf8.RuneCountInString(name) > 120 {
		return model.Project{}, model.ErrValidation("project name is too long")
	}
	now := s.nowTime()
	p := model.Project{
		ID:          newID(),
		Slug:        slug,
		Name:        name,
		Description: strings.TrimSpace(description),
		Schema:      DefaultSchema(name),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO projects(id, slug, name, description, schema_md, created_at, updated_at)
			VALUES(?, ?, ?, ?, ?, ?, ?)`, p.ID, p.Slug, p.Name, p.Description, p.Schema, timeString(now), timeString(now))
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "unique") {
			return model.ErrSlugConflict(p.Slug)
		}
		return err
	})
	return p, err
}

func (s *Service) UpdateProject(ctx context.Context, slug, name, description string) (model.Project, error) {
	p, err := s.loadProjectBySlug(ctx, s.Store.DB, slug)
	if err != nil {
		return p, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return p, model.ErrValidation("project name is required")
	}
	if utf8.RuneCountInString(name) > 120 {
		return p, model.ErrValidation("project name is too long")
	}
	p.Name = name
	p.Description = strings.TrimSpace(description)
	p.UpdatedAt = s.nowTime()
	_, err = s.Store.DB.ExecContext(ctx, `UPDATE projects SET name = ?, description = ?, updated_at = ? WHERE id = ?`,
		p.Name, p.Description, timeString(p.UpdatedAt), p.ID)
	return p, err
}

func (s *Service) UpdateSchema(ctx context.Context, slug, schema string) error {
	p, err := s.loadProjectBySlug(ctx, s.Store.DB, slug)
	if err != nil {
		return err
	}
	if len(schema) > 256<<10 {
		return model.ErrValidation("schema is too large (max 256 KiB)")
	}
	_, err = s.Store.DB.ExecContext(ctx, `UPDATE projects SET schema_md = ?, updated_at = ? WHERE id = ?`,
		schema, timeString(s.nowTime()), p.ID)
	return err
}

// DeleteProject permanently removes a project and all of its pages, sources,
// history and logs. Search index documents and blobs that are no longer
// referenced are removed as well.
func (s *Service) DeleteProject(ctx context.Context, slug string) error {
	p, err := s.loadProjectBySlug(ctx, s.Store.DB, slug)
	if err != nil {
		return err
	}
	var pageIDs, sourceIDs, shas []string
	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM pages WHERE project_id = ?`, p.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			pageIDs = append(pageIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		rows, err = tx.QueryContext(ctx, `SELECT id, sha256 FROM sources WHERE project_id = ?`, p.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, sha string
			if err := rows.Scan(&id, &sha); err != nil {
				rows.Close()
				return err
			}
			sourceIDs = append(sourceIDs, id)
			shas = append(shas, sha)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		now := timeString(s.nowTime())
		if _, err := tx.ExecContext(ctx, `DELETE FROM search_outbox WHERE project_id = ?`, p.ID); err != nil {
			return err
		}
		for _, id := range pageIDs {
			if err := enqueueOutbox(ctx, tx, model.KindPage, id, p.ID, 0, "delete", now); err != nil {
				return err
			}
		}
		for _, id := range sourceIDs {
			if err := enqueueOutbox(ctx, tx, model.KindSource, id, p.ID, 0, "delete", now); err != nil {
				return err
			}
		}

		// Delete child rows explicitly so foreign key cascades do not depend on
		// table deletion order (page_sources references sources without cascade).
		statements := []struct {
			query string
			args  []any
		}{
			{`DELETE FROM page_sources WHERE page_id IN (SELECT id FROM pages WHERE project_id = ?)
				OR source_id IN (SELECT id FROM sources WHERE project_id = ?)`, []any{p.ID, p.ID}},
			{`DELETE FROM page_links WHERE project_id = ?`, []any{p.ID}},
			{`DELETE FROM page_aliases WHERE project_id = ?`, []any{p.ID}},
			{`DELETE FROM page_revisions WHERE page_id IN (SELECT id FROM pages WHERE project_id = ?)`, []any{p.ID}},
			{`DELETE FROM page_tags WHERE page_id IN (SELECT id FROM pages WHERE project_id = ?)`, []any{p.ID}},
			{`DELETE FROM pages WHERE project_id = ?`, []any{p.ID}},
			{`DELETE FROM sources WHERE project_id = ?`, []any{p.ID}},
			{`DELETE FROM log_entries WHERE project_id = ?`, []any{p.ID}},
			{`DELETE FROM token_grants WHERE project_id = ?`, []any{p.ID}},
			{`DELETE FROM projects WHERE id = ?`, []any{p.ID}},
		}
		for _, stmt := range statements {
			if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, sha := range shas {
		var refs int
		if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sources WHERE sha256 = ?`, sha).Scan(&refs); err != nil {
			s.Logger.Warn("check source blob references failed", "project", slug, "sha256", sha, "error", err)
			continue
		}
		if refs == 0 {
			if err := s.Blobs.Delete(sha); err != nil {
				s.Logger.Warn("delete source blob failed", "project", slug, "sha256", sha, "error", err)
			}
		}
	}
	s.tryFlush(ctx)
	return nil
}

func (s *Service) GetSchema(ctx context.Context, projectSlug string) (model.SchemaInfo, error) {
	p, err := s.loadProjectBySlug(ctx, s.Store.DB, projectSlug)
	if err != nil {
		return model.SchemaInfo{}, err
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT DISTINCT type FROM pages WHERE project_id = ? AND status = 'active' ORDER BY type`, p.ID)
	if err != nil {
		return model.SchemaInfo{}, err
	}
	defer rows.Close()
	types := []string{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return model.SchemaInfo{}, err
		}
		types = append(types, t)
	}
	return model.SchemaInfo{ProjectSlug: p.Slug, Name: p.Name, Description: p.Description, Schema: p.Schema, PageTypes: types}, rows.Err()
}

func DefaultSchema(projectName string) string {
	return fmt.Sprintf(`# %s Wiki Schema

この Wiki は複数ホストのエージェントが共有する記憶基盤です。エージェントはこのスキーマに従って
Wiki を読み、更新し、保守します。

## ページ種別

- overview: プロジェクト全体の入口。主要ページへのリンクと現在の要約を置く。
- decision: 決定事項。背景・決定・影響・却下した案を記録する。
- fact: 検証済みの事実。出典を必ず示す。
- preference: ユーザーやチームの好み・制約。
- runbook: 再現可能な手順。
- entity: サービス、システム、人物、ツールなどの実体。
- concept: 概念、パターン、用語。
- source-summary: 生ソースの要約。
- synthesis: 複数ページを統合した分析や回答。
- note: 上記に当てはまらないメモ。

## 規約

- ページは1つの主題に絞り、タイトルと summary を具体的にする。
- 検索して既存ページを確認してから作成する。同じ主題のページがあれば更新する。
- ページ間は `+"`[[slug]]`"+` または `+"`[[slug|表示名]]`"+` でリンクする。
- 事実・決定には生ソースを関連付け、根拠を示す。ソースは改変しない。
- 秘密情報、認証情報、トークンを保存しない。
- 更新は expected_revision を指定し、競合時は現在の内容を読んで統合する。
- 意味のある変更の後は wiki_append_log で ingest/query/lint/edit を記録する。

## ワークフロー

### 起動時
1. wiki_list_projects と wiki_get_schema で対象プロジェクトと規約を確認する。
2. wiki_search または wiki_list_pages で関連ページを探し、wiki_get_page で読む。

### ingest
1. 必要なら wiki_add_source で生ソースを追加する。
2. 関連ページを検索し、新規ページの作成と既存ページの更新を wiki_apply_changes で一括適用する。
3. 出典、リンク、summary、タグを整え、ログに ingest を追記する。

### query
1. 検索してページを読み、ページの slug とソース ID を根拠に回答する。
2. 再利用価値のある比較や統合は synthesis ページとして保存し、ログに query を追記する。

### lint
1. wiki_lint で未解決リンク、孤立ページ、未参照ソースなどを確認する。
2. 修正をバッチで適用し、矛盾や古い主張を確認する。
3. 結果をログに lint として追記する。
`, projectName)
}
