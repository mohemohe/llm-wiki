package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/config"
	"github.com/mohemohe/llm-wiki/internal/search"
	"github.com/mohemohe/llm-wiki/internal/store"
)

// Backup copies the canonical database snapshot and raw blobs into outDir.
// The Bleve index is intentionally excluded because it can be rebuilt.
func Backup(ctx context.Context, cfg config.Config, outDir string) error {
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return err
	}
	dbOut := filepath.Join(outDir, "wiki.db")
	if _, err := os.Stat(dbOut); err == nil {
		return fmt.Errorf("backup target already exists: %s", dbOut)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	if _, err := st.DB.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		st.Close()
		return err
	}
	quoted := strings.ReplaceAll(dbOut, "'", "''")
	if _, err := st.DB.ExecContext(ctx, `VACUUM INTO '`+quoted+`'`); err != nil {
		st.Close()
		return fmt.Errorf("snapshot database: %w", err)
	}
	if err := st.Close(); err != nil {
		return err
	}
	if err := copyDir(cfg.BlobDir(), filepath.Join(outDir, "blobs")); err != nil {
		return err
	}
	manifest := fmt.Sprintf("created_at: %s\nrestore: stop the server, remove wiki.db-wal/wiki.db-shm, copy wiki.db and blobs/ into the data directory, then run `llm-wiki reindex`\n", time.Now().UTC().Format(time.RFC3339))
	return os.WriteFile(filepath.Join(outDir, "BACKUP.txt"), []byte(manifest), 0o640)
}

func copyDir(src, dst string) error {
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return os.MkdirAll(dst, 0o750)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory: %s", src)
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		return copyFile(path, target)
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// Doctor checks database integrity, blob references, pending outbox rows and
// search index consistency. It returns human-readable findings and does not
// repair anything.
func Doctor(ctx context.Context, cfg config.Config) ([]string, error) {
	var findings []string
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return nil, err
	}
	defer st.Close()
	var integrity string
	if err := st.DB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return nil, err
	}
	if integrity != "ok" {
		findings = append(findings, "sqlite integrity_check failed: "+integrity)
	}
	blobs, err := blob.Open(cfg.BlobDir())
	if err != nil {
		return nil, err
	}
	rows, err := st.DB.QueryContext(ctx, `SELECT id, sha256 FROM sources`)
	if err != nil {
		return nil, err
	}
	var missing []string
	for rows.Next() {
		var id, sha string
		if err := rows.Scan(&id, &sha); err != nil {
			rows.Close()
			return nil, err
		}
		if !blobs.Exists(sha) {
			missing = append(missing, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, id := range missing {
		findings = append(findings, "source blob missing: "+id)
	}
	var pending int
	if err := st.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM search_outbox`).Scan(&pending); err != nil {
		return nil, err
	}
	if pending > 0 {
		findings = append(findings, fmt.Sprintf("%d search outbox row(s) pending; run llm-wiki reindex", pending))
	}
	var pages, sources int
	_ = st.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pages WHERE status = 'active'`).Scan(&pages)
	_ = st.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sources`).Scan(&sources)
	version, _ := os.ReadFile(cfg.SearchDir() + ".mapping-version")
	if _, err := os.Stat(cfg.SearchDir()); err != nil {
		if pages+sources > 0 {
			findings = append(findings, "search index is missing; run llm-wiki reindex")
		}
	} else if string(version) != search.MappingVersion {
		if pages+sources > 0 {
			findings = append(findings, "search index mapping version is stale; run llm-wiki reindex")
		}
	} else {
		idx, err := search.Open(cfg.SearchDir())
		if err != nil {
			findings = append(findings, "cannot open search index: "+err.Error())
		} else {
			count, cerr := idx.DocCount()
			idx.Close()
			if cerr != nil {
				findings = append(findings, "cannot read search index count: "+cerr.Error())
			} else if count != uint64(pages+sources) {
				findings = append(findings, fmt.Sprintf("search index has %d documents, expected %d; run llm-wiki reindex", count, pages+sources))
			}
		}
	}
	return findings, nil
}
