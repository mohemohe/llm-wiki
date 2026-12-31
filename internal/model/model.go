package model

import "time"

const (
	StatusActive  = "active"
	StatusDeleted = "deleted"

	ActorAdmin = "admin"
	ActorToken = "token"

	AccessRead  = "read"
	AccessWrite = "write"

	KindPage   = "page"
	KindSource = "source"

	LogIngest = "ingest"
	LogQuery  = "query"
	LogLint   = "lint"
	LogEdit   = "edit"
	LogNote   = "note"
)

// Actor identifies who is performing an operation. Admin actors can do
// everything; token actors are limited to the projects in Grants.
type Actor struct {
	Type   string
	ID     string
	Name   string
	Admin  bool
	Grants map[string]string // project ID -> read|write
}

func (a Actor) CanRead(projectID string) bool {
	if a.Admin {
		return true
	}
	_, ok := a.Grants[projectID]
	return ok
}

func (a Actor) CanWrite(projectID string) bool {
	if a.Admin {
		return true
	}
	return a.Grants[projectID] == AccessWrite
}

type Project struct {
	ID          string    `json:"id"`
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Schema      string    `json:"schema,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type ProjectStats struct {
	Pages      int `json:"pages"`
	Sources    int `json:"sources"`
	LogEntries int `json:"log_entries"`
}

type ProjectAccess struct {
	Project
	Access string       `json:"access"`
	Stats  ProjectStats `json:"stats"`
}

type Page struct {
	ID            string     `json:"id"`
	ProjectID     string     `json:"project_id"`
	ProjectSlug   string     `json:"project"`
	Slug          string     `json:"slug"`
	Title         string     `json:"title"`
	Type          string     `json:"type"`
	Summary       string     `json:"summary"`
	Body          string     `json:"body"`
	Tags          []string   `json:"tags"`
	SourceIDs     []string   `json:"source_ids"`
	Status        string     `json:"status"`
	Revision      int        `json:"revision"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	CreatedByType string     `json:"created_by_type"`
	CreatedByID   string     `json:"created_by_id"`
	UpdatedByType string     `json:"updated_by_type"`
	UpdatedByID   string     `json:"updated_by_id"`
	DeletedAt     *time.Time `json:"deleted_at,omitempty"`
}

type PageSummary struct {
	ID          string    `json:"id"`
	ProjectSlug string    `json:"project"`
	Slug        string    `json:"slug"`
	Title       string    `json:"title"`
	Type        string    `json:"type"`
	Summary     string    `json:"summary"`
	Tags        []string  `json:"tags"`
	SourceCount int       `json:"source_count"`
	Status      string    `json:"status"`
	Revision    int       `json:"revision"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type PageRef struct {
	ID     string `json:"id"`
	Slug   string `json:"slug"`
	Title  string `json:"title"`
	Type   string `json:"type"`
	Status string `json:"status"`
}

type Link struct {
	Target   string `json:"target"`
	Label    string `json:"label"`
	Resolved bool   `json:"resolved"`
	PageID   string `json:"page_id,omitempty"`
	PageSlug string `json:"page_slug,omitempty"`
	Status   string `json:"status,omitempty"`
}

type PageDetail struct {
	Page       Page       `json:"page"`
	Outgoing   []Link     `json:"outgoing_links"`
	Backlinks  []PageRef  `json:"backlinks"`
	Sources    []Source   `json:"sources"`
	RevisionOf *int       `json:"requested_revision,omitempty"`
}

type Revision struct {
	PageID     string    `json:"page_id"`
	Revision   int       `json:"revision"`
	Slug       string    `json:"slug"`
	Title      string    `json:"title"`
	Type       string    `json:"type"`
	Summary    string    `json:"summary"`
	Body       string    `json:"body"`
	Tags       []string  `json:"tags"`
	SourceIDs  []string  `json:"source_ids"`
	Status     string    `json:"status"`
	ChangeNote string    `json:"change_note"`
	ActorType  string    `json:"actor_type"`
	ActorID    string    `json:"actor_id"`
	CreatedAt  time.Time `json:"created_at"`
}

type HistoryEntry struct {
	Revision   int       `json:"revision"`
	Slug       string    `json:"slug"`
	Title      string    `json:"title"`
	Type       string    `json:"type"`
	Summary    string    `json:"summary"`
	Status     string    `json:"status"`
	ChangeNote string    `json:"change_note"`
	ActorType  string    `json:"actor_type"`
	ActorID    string    `json:"actor_id"`
	CreatedAt  time.Time `json:"created_at"`
}

type HistoryResult struct {
	PageID   string         `json:"page_id"`
	Slug     string         `json:"slug"`
	Entries  []HistoryEntry `json:"entries"`
	DiffFrom int            `json:"diff_from,omitempty"`
	DiffTo   int            `json:"diff_to,omitempty"`
	Diff     string         `json:"diff,omitempty"`
}

type Source struct {
	ID               string    `json:"id"`
	ProjectID        string    `json:"project_id"`
	ProjectSlug      string    `json:"project"`
	Title            string    `json:"title"`
	URI              string    `json:"uri"`
	MediaType        string    `json:"media_type"`
	SHA256           string    `json:"sha256"`
	Size             int64     `json:"size"`
	IsText           bool      `json:"is_text"`
	OriginalFilename string    `json:"original_filename,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	CreatedByType    string    `json:"created_by_type"`
	CreatedByID      string    `json:"created_by_id"`
}

type SourceContent struct {
	Source     Source `json:"source"`
	Content    string `json:"content,omitempty"`
	Offset     int    `json:"offset"`
	TotalBytes int    `json:"total_bytes"`
	Truncated  bool   `json:"truncated"`
}

type LogEntry struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id"`
	Kind       string    `json:"kind"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	PageRefs   []string  `json:"page_refs"`
	SourceRefs []string  `json:"source_refs"`
	ActorType  string    `json:"actor_type"`
	ActorID    string    `json:"actor_id"`
	CreatedAt  time.Time `json:"created_at"`
}

type LintFinding struct {
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	PageID   string `json:"page_id,omitempty"`
	PageSlug string `json:"page_slug,omitempty"`
	SourceID string `json:"source_id,omitempty"`
	Target   string `json:"target,omitempty"`
}

type LintReport struct {
	ProjectSlug string         `json:"project"`
	Findings    []LintFinding `json:"findings"`
	GeneratedAt time.Time      `json:"generated_at"`
}

type SearchInput struct {
	Query  string   `json:"query"`
	Kind   string   `json:"kind,omitempty"`
	Type   string   `json:"type,omitempty"`
	Tags   []string `json:"tags,omitempty"`
	Match  string   `json:"match,omitempty"` // all (default) or any
	Sort   string   `json:"sort,omitempty"`  // relevance (default), updated, title
	Limit  int      `json:"limit,omitempty"`
	Offset int      `json:"offset,omitempty"`
}

type SearchHit struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	Slug      string    `json:"slug,omitempty"`
	Title     string    `json:"title"`
	Summary   string    `json:"summary,omitempty"`
	Type      string    `json:"type,omitempty"`
	Tags      []string  `json:"tags,omitempty"`
	Snippet   string    `json:"snippet,omitempty"`
	Revision  int       `json:"revision,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	SourceID  string    `json:"source_id,omitempty"`
	Score     float64   `json:"score"`
}

type SearchResult struct {
	Project string      `json:"project"`
	Query   string      `json:"query"`
	Hits    []SearchHit `json:"hits"`
	Total   uint64      `json:"total"`
	Limit   int         `json:"limit"`
	Offset  int         `json:"offset"`
}

type ListPagesInput struct {
	Type   string `json:"type,omitempty"`
	Tag    string `json:"tag,omitempty"`
	Sort   string `json:"sort,omitempty"` // type (default), title, updated
	Limit  int    `json:"limit,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

type ListPagesResult struct {
	Project string        `json:"project"`
	Pages   []PageSummary `json:"pages"`
	Total   int           `json:"total"`
	Limit   int           `json:"limit"`
	Offset  int           `json:"offset"`
}

type CreatePageInput struct {
	Title      string   `json:"title"`
	Slug       string   `json:"slug,omitempty"`
	Type       string   `json:"type,omitempty"`
	Summary    string   `json:"summary,omitempty"`
	Body       string   `json:"body"`
	Tags       []string `json:"tags,omitempty"`
	SourceIDs  []string `json:"source_ids,omitempty"`
	ChangeNote string   `json:"change_note,omitempty"`
}

type UpdatePageInput struct {
	Title      *string   `json:"title,omitempty"`
	Slug       *string   `json:"slug,omitempty"`
	Type       *string   `json:"type,omitempty"`
	Summary    *string   `json:"summary,omitempty"`
	Body       *string   `json:"body,omitempty"`
	Tags       *[]string `json:"tags,omitempty"`
	SourceIDs  *[]string `json:"source_ids,omitempty"`
	ChangeNote string    `json:"change_note,omitempty"`
}

type AddSourceInput struct {
	Title            string `json:"title"`
	URI              string `json:"uri,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	Content          string `json:"content,omitempty"`
	OriginalFilename string `json:"original_filename,omitempty"`
}

type LogInput struct {
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Body       string   `json:"body,omitempty"`
	PageRefs   []string `json:"page_refs,omitempty"`
	SourceRefs []string `json:"source_refs,omitempty"`
}

type BatchOperation struct {
	Op               string    `json:"op"` // create_page, update_page, delete_page
	OpID             string    `json:"op_id,omitempty"`
	Ref              string    `json:"ref,omitempty"` // page ID or current slug
	ExpectedRevision int       `json:"expected_revision,omitempty"`
	Title            *string   `json:"title,omitempty"`
	Slug             *string   `json:"slug,omitempty"`
	Type             *string   `json:"type,omitempty"`
	Summary          *string   `json:"summary,omitempty"`
	Body             *string   `json:"body,omitempty"`
	Tags             *[]string `json:"tags,omitempty"`
	SourceIDs        *[]string `json:"source_ids,omitempty"`
	ChangeNote       string    `json:"change_note,omitempty"`
	Reason           string    `json:"reason,omitempty"`
}

type BatchInput struct {
	Operations []BatchOperation `json:"operations"`
	Log        *LogInput        `json:"log,omitempty"`
}

type BatchResult struct {
	Results []BatchOpResult `json:"results"`
	Log     *LogEntry       `json:"log,omitempty"`
}

type BatchOpResult struct {
	OpID     string `json:"op_id,omitempty"`
	Op       string `json:"op"`
	PageID   string `json:"page_id,omitempty"`
	Slug     string `json:"slug,omitempty"`
	Revision int    `json:"revision,omitempty"`
	Status   string `json:"status,omitempty"`
}

type SchemaInfo struct {
	ProjectSlug string   `json:"project"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Schema      string   `json:"schema"`
	PageTypes   []string `json:"page_types"`
}

type LogListResult struct {
	Entries []LogEntry `json:"entries"`
	Total   int        `json:"total"`
	Limit   int        `json:"limit"`
	Offset  int        `json:"offset"`
}

type ReindexResult struct {
	Pages   int `json:"pages"`
	Sources int `json:"sources"`
}
