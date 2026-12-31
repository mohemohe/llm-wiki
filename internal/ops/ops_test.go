package ops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/config"
	"github.com/mohemohe/llm-wiki/internal/export"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/search"
	"github.com/mohemohe/llm-wiki/internal/store"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

func TestExportBackupRestoreDoctor(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(root, "data")
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	blobs, _ := blob.Open(cfg.BlobDir())
	idx, err := search.Open(cfg.SearchDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := wiki.New(st, blobs, idx, wiki.Options{})
	if err := svc.EnsureIndex(ctx); err != nil {
		t.Fatal(err)
	}
	admin := model.Actor{Type: model.ActorAdmin, ID: "admin", Name: "admin", Admin: true}
	if _, err := svc.CreateProject(ctx, admin, "demo", "Demo", "desc"); err != nil {
		t.Fatal(err)
	}
	src, err := svc.AddSource(ctx, admin, "demo", model.AddSourceInput{Title: "Notes", Content: "raw source body"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.CreatePage(ctx, admin, "demo", model.CreatePageInput{Title: "B Page", Body: "B body", SourceIDs: []string{src.ID}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := svc.CreatePage(ctx, admin, "demo", model.CreatePageInput{Title: "A Page", Body: "See [[b-page]] and [[missing]]"})
	if err != nil {
		t.Fatal(err)
	}
	_ = b
	if _, err := svc.AppendLog(ctx, admin, "demo", model.LogInput{Kind: model.LogIngest, Title: "seed", PageRefs: []string{a.ID}}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "export")
	if err := export.Run(ctx, svc, out, "demo"); err != nil {
		t.Fatal(err)
	}
	exported, err := os.ReadFile(filepath.Join(out, "pages", "a-page.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exported), "[b-page](b-page.md)") || !strings.Contains(string(exported), "[[missing]]") {
		t.Fatalf("unexpected exported page:\n%s", exported)
	}
	if _, err := os.Stat(filepath.Join(out, "index.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "raw")); err != nil {
		t.Fatal(err)
	}
	schemaMD, err := os.ReadFile(filepath.Join(out, "schema.md"))
	if err != nil || !strings.Contains(string(schemaMD), "ページ種別") {
		t.Fatalf("schema export missing: %v %s", err, schemaMD)
	}
	// Stop the service before offline operations.
	idx.Close()
	st.Close()
	backupDir := filepath.Join(root, "backup")
	if err := Backup(ctx, cfg, backupDir); err != nil {
		t.Fatal(err)
	}
	findings, err := Doctor(ctx, cfg)
	if err != nil || len(findings) != 0 {
		t.Fatalf("doctor before backup: %v %v", err, findings)
	}
	// Restore into a new data directory and rebuild the index.
	restoreCfg := config.Default()
	restoreCfg.DataDir = filepath.Join(root, "restored")
	if err := os.MkdirAll(restoreCfg.DataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	copyTestFile(t, filepath.Join(backupDir, "wiki.db"), restoreCfg.DBPath())
	if err := copyTree(filepath.Join(backupDir, "blobs"), restoreCfg.BlobDir()); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(restoreCfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	blobs, _ = blob.Open(restoreCfg.BlobDir())
	idx, err = search.Open(restoreCfg.SearchDir())
	if err != nil {
		t.Fatal(err)
	}
	svc = wiki.New(st, blobs, idx, wiki.Options{})
	if _, err := svc.Reindex(ctx); err != nil {
		t.Fatal(err)
	}
	idx.Close()
	st.Close()
	findings, err = Doctor(ctx, restoreCfg)
	if err != nil || len(findings) != 0 {
		t.Fatalf("doctor after restore: %v %v", err, findings)
	}
	// Doctor detects a missing blob.
	srcData, err := os.ReadFile(filepath.Join(restoreCfg.BlobDir(), src.SHA256[:2], src.SHA256[2:]))
	if err != nil {
		t.Fatal(err)
	}
	_ = srcData
	if err := os.Remove(filepath.Join(restoreCfg.BlobDir(), src.SHA256[:2], src.SHA256[2:])); err != nil {
		t.Fatal(err)
	}
	findings, err = Doctor(ctx, restoreCfg)
	if err != nil || len(findings) == 0 || !strings.Contains(strings.Join(findings, "\n"), "blob missing") {
		t.Fatalf("doctor should detect missing blob: %v %v", err, findings)
	}
}

func copyTestFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o640); err != nil {
		t.Fatal(err)
	}
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o640)
	})
}
