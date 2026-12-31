package search

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/analysis/analyzer/custom"
	en "github.com/blevesearch/bleve/v2/analysis/lang/en"
	"github.com/blevesearch/bleve/v2/analysis/token/lowercase"
	"github.com/blevesearch/bleve/v2/mapping"
	"github.com/blevesearch/bleve/v2/search/query"
	ja "github.com/ikawaha/bleveplugin/analysis/lang/ja"
)

// MappingVersion must be bumped whenever the index mapping or analyzers change.
const MappingVersion = "1"

const (
	fieldKind      = "kind"
	fieldProjectID = "project_id"
	fieldEntityID  = "entity_id"
	fieldSlug      = "slug"
	fieldType      = "type"
	fieldTags      = "tags"
	fieldTagsText  = "tags_text"
	fieldTitleJA   = "title_ja"
	fieldTitleEN   = "title_en"
	fieldTitleSort = "title_sort"
	fieldSummaryJA = "summary_ja"
	fieldSummaryEN = "summary_en"
	fieldBodyJA    = "body_ja"
	fieldBodyEN    = "body_en"
	fieldUpdatedAt = "updated_at"
	fieldRevision  = "revision"
)

type Doc struct {
	Kind      string
	ID        string
	ProjectID string
	Slug      string
	Title     string
	Summary   string
	Body      string
	Type      string
	Tags      []string
	Revision  int
	UpdatedAt time.Time
}

func DocID(kind, id string) string { return kind + ":" + id }

type Query struct {
	ProjectID string
	Text      string
	Kind      string
	Type      string
	Tags      []string
	Match     string // all|any
	Sort      string // relevance|updated|title
	Limit     int
	Offset    int
}

type Hit struct {
	Kind  string
	ID    string
	Score float64
}

type Result struct {
	Hits  []Hit
	Total uint64
}

type Index struct {
	mu      sync.RWMutex
	dir     string
	idx     bleve.Index
	created bool
}

func versionPath(dir string) string { return dir + ".mapping-version" }

func Open(dir string) (*Index, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return nil, err
	}
	version, _ := os.ReadFile(versionPath(dir))
	if string(version) != MappingVersion {
		_ = os.RemoveAll(dir)
		_ = os.Remove(versionPath(dir))
	}
	idx, err := bleve.Open(dir)
	created := false
	if err != nil {
		if !errors.Is(err, bleve.ErrorIndexPathDoesNotExist) {
			// A corrupt or incompatible index is rebuilt from the database by
			// the caller. Starting empty is safer than failing to boot.
			_ = os.RemoveAll(dir)
		}
		m, merr := buildMapping()
		if merr != nil {
			return nil, merr
		}
		idx, err = bleve.New(dir, m)
		if err != nil {
			return nil, fmt.Errorf("create bleve index: %w", err)
		}
		created = true
	}
	if err := os.WriteFile(versionPath(dir), []byte(MappingVersion), 0o640); err != nil {
		idx.Close()
		return nil, err
	}
	return &Index{dir: dir, idx: idx, created: created}, nil
}

func (i *Index) Created() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.created
}

func (i *Index) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.idx == nil {
		return nil
	}
	err := i.idx.Close()
	i.idx = nil
	return err
}

func (i *Index) IndexDocs(docs []Doc) error {
	if len(docs) == 0 {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.idx == nil {
		return errors.New("index is closed")
	}
	batch := i.idx.NewBatch()
	for _, d := range docs {
		batch.Index(DocID(d.Kind, d.ID), docMap(d))
	}
	return i.idx.Batch(batch)
}

func (i *Index) Delete(kind, id string) error {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.idx == nil {
		return errors.New("index is closed")
	}
	return i.idx.Delete(DocID(kind, id))
}

func (i *Index) Search(q Query) (Result, error) {
	base, err := buildQuery(q)
	if err != nil {
		return Result{}, err
	}
	size := q.Limit
	if size <= 0 {
		size = 20
	}
	req := bleve.NewSearchRequestOptions(base, size, q.Offset, false)
	switch q.Sort {
	case "updated":
		req.SortBy([]string{"-updated_at"})
	case "title":
		req.SortBy([]string{"title_sort"})
	default:
		// Default relevance ordering.
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.idx == nil {
		return Result{}, errors.New("index is closed")
	}
	res, err := i.idx.Search(req)
	if err != nil {
		return Result{}, err
	}
	out := Result{Total: res.Total}
	for _, h := range res.Hits {
		kind, id, ok := strings.Cut(h.ID, ":")
		if !ok {
			continue
		}
		out.Hits = append(out.Hits, Hit{Kind: kind, ID: id, Score: h.Score})
	}
	return out, nil
}

func (i *Index) DocCount() (uint64, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.idx == nil {
		return 0, errors.New("index is closed")
	}
	return i.idx.DocCount()
}

// Rebuild replaces the on-disk index with a fresh index containing docs.
// It is safe to call while the service is running, but searches are blocked
// while the swap happens.
func (i *Index) Rebuild(docs []Doc) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.idx != nil {
		_ = i.idx.Close()
		i.idx = nil
	}
	tmp := i.dir + ".rebuild"
	_ = os.RemoveAll(tmp)
	m, err := buildMapping()
	if err != nil {
		return err
	}
	idx, err := bleve.New(tmp, m)
	if err != nil {
		return fmt.Errorf("create rebuild index: %w", err)
	}
	batch := idx.NewBatch()
	for _, d := range docs {
		batch.Index(DocID(d.Kind, d.ID), docMap(d))
	}
	if len(docs) > 0 {
		if err := idx.Batch(batch); err != nil {
			idx.Close()
			_ = os.RemoveAll(tmp)
			return err
		}
	}
	if err := idx.Close(); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	_ = os.RemoveAll(i.dir)
	if err := os.Rename(tmp, i.dir); err != nil {
		return fmt.Errorf("swap rebuilt index: %w", err)
	}
	if err := os.WriteFile(versionPath(i.dir), []byte(MappingVersion), 0o640); err != nil {
		return err
	}
	idx, err = bleve.Open(i.dir)
	if err != nil {
		return fmt.Errorf("open rebuilt index: %w", err)
	}
	i.idx = idx
	i.created = false
	return nil
}

func buildMapping() (mapping.IndexMapping, error) {
	im := bleve.NewIndexMapping()
	im.DefaultAnalyzer = "ja_morph"
	if err := im.AddCustomTokenizer("ja_tokenizer", map[string]any{
		"type":      ja.Name,
		"dict":      ja.DictIPA,
		"base_form": true,
		"stop_tags": true,
	}); err != nil {
		return nil, err
	}
	if err := im.AddCustomCharFilter("ja_nfkc", map[string]any{
		"type": ja.NormalizeCharFilterName,
		"form": "nfkc",
	}); err != nil {
		return nil, err
	}
	if err := im.AddCustomAnalyzer("ja_morph", map[string]any{
		"type":          custom.Name,
		"tokenizer":     "ja_tokenizer",
		"char_filters":  []string{"ja_nfkc"},
		"token_filters": []string{ja.StopWordsName, lowercase.Name},
	}); err != nil {
		return nil, err
	}
	dm := im.DefaultMapping
	kw := func(name string) {
		fm := bleve.NewKeywordFieldMapping()
		fm.Store = true
		fm.DocValues = true
		dm.AddFieldMappingsAt(name, fm)
	}
	text := func(name, analyzer string, boost float64) {
		fm := bleve.NewTextFieldMapping()
		fm.Analyzer = analyzer
		fm.IncludeTermVectors = true
		fm.Store = false
		dm.AddFieldMappingsAt(name, fm)
	}
	for _, name := range []string{fieldKind, fieldProjectID, fieldEntityID, fieldSlug, fieldType, fieldTags} {
		kw(name)
	}
	text(fieldTagsText, "ja_morph", 2)
	text(fieldTitleJA, "ja_morph", 4)
	text(fieldTitleEN, en.AnalyzerName, 4)
	text(fieldSummaryJA, "ja_morph", 2)
	text(fieldSummaryEN, en.AnalyzerName, 2)
	text(fieldBodyJA, "ja_morph", 1)
	text(fieldBodyEN, en.AnalyzerName, 1)
	ts := bleve.NewKeywordFieldMapping()
	ts.Store = false
	ts.DocValues = true
	dm.AddFieldMappingsAt(fieldTitleSort, ts)
	dt := bleve.NewDateTimeFieldMapping()
	dt.Store = true
	dt.DocValues = true
	dm.AddFieldMappingsAt(fieldUpdatedAt, dt)
	num := bleve.NewNumericFieldMapping()
	num.Store = true
	num.DocValues = true
	dm.AddFieldMappingsAt(fieldRevision, num)
	im.TypeField = fieldKind
	return im, nil
}

func docMap(d Doc) map[string]any {
	tags := d.Tags
	if tags == nil {
		tags = []string{}
	}
	return map[string]any{
		fieldKind:      d.Kind,
		fieldProjectID: d.ProjectID,
		fieldEntityID:  d.ID,
		fieldSlug:      d.Slug,
		fieldType:      d.Type,
		fieldTags:      tags,
		fieldTagsText:  strings.Join(tags, " "),
		fieldTitleJA:   d.Title,
		fieldTitleEN:   d.Title,
		fieldTitleSort: strings.ToLower(d.Title),
		fieldSummaryJA: d.Summary,
		fieldSummaryEN: d.Summary,
		fieldBodyJA:    d.Body,
		fieldBodyEN:    d.Body,
		fieldUpdatedAt: d.UpdatedAt,
		fieldRevision:  float64(d.Revision),
	}
}

type part struct {
	text   string
	phrase bool
}

func parseParts(s string) []part {
	var parts []part
	var b strings.Builder
	inQuote := false
	flush := func(phrase bool) {
		t := strings.TrimSpace(b.String())
		if t != "" {
			parts = append(parts, part{text: t, phrase: phrase})
		}
		b.Reset()
	}
	for _, r := range s {
		switch {
		case r == '"':
			if inQuote {
				flush(true)
				inQuote = false
			} else {
				flush(false)
				inQuote = true
			}
		case !inQuote && (r == ' ' || r == '\t' || r == '\n' || r == '\u3000'):
			flush(false)
		default:
			b.WriteRune(r)
		}
	}
	flush(inQuote)
	return parts
}

func buildQuery(q Query) (query.Query, error) {
	if strings.TrimSpace(q.Text) == "" {
		return nil, fmt.Errorf("search query is required")
	}
	parts := parseParts(q.Text)
	if len(parts) == 0 {
		return nil, fmt.Errorf("search query is required")
	}
	var groups []query.Query
	for _, p := range parts {
		var fields []query.Query
		add := func(field string, boost float64) {
			var fq query.Query
			if p.phrase {
				m := bleve.NewMatchPhraseQuery(p.text)
				m.SetField(field)
				m.SetBoost(boost)
				fq = m
			} else {
				m := bleve.NewMatchQuery(p.text)
				m.SetField(field)
				m.SetBoost(boost)
				m.SetOperator(query.MatchQueryOperatorAnd)
				fq = m
			}
			fields = append(fields, fq)
		}
		add(fieldTitleJA, 4)
		add(fieldTitleEN, 4)
		add(fieldSummaryJA, 2)
		add(fieldSummaryEN, 2)
		add(fieldBodyJA, 1)
		add(fieldBodyEN, 1)
		add(fieldTagsText, 2)
		groups = append(groups, bleve.NewDisjunctionQuery(fields...))
	}
	var textQuery query.Query
	if q.Match == "any" {
		textQuery = bleve.NewDisjunctionQuery(groups...)
	} else {
		textQuery = bleve.NewConjunctionQuery(groups...)
	}
	filters := []query.Query{textQuery}
	addTerm := func(field, value string) {
		tq := bleve.NewTermQuery(value)
		tq.SetField(field)
		filters = append(filters, tq)
	}
	if q.ProjectID != "" {
		addTerm(fieldProjectID, q.ProjectID)
	}
	if q.Kind != "" {
		addTerm(fieldKind, q.Kind)
	}
	if q.Type != "" {
		addTerm(fieldType, q.Type)
	}
	for _, tag := range q.Tags {
		addTerm(fieldTags, tag)
	}
	if len(filters) == 1 {
		return filters[0], nil
	}
	return bleve.NewConjunctionQuery(filters...), nil
}

func MarshalDoc(d Doc) []byte {
	b, _ := json.Marshal(d)
	return b
}
