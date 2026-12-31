package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/config"
	"github.com/mohemohe/llm-wiki/internal/export"
	"github.com/mohemohe/llm-wiki/internal/httpapi"
	mcpserver "github.com/mohemohe/llm-wiki/internal/mcp"
	"github.com/mohemohe/llm-wiki/internal/ops"
	"github.com/mohemohe/llm-wiki/internal/search"
	"github.com/mohemohe/llm-wiki/internal/store"
	"github.com/mohemohe/llm-wiki/internal/web"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

const version = "0.1.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	switch args[0] {
	case "serve":
		return cmdServe(args[1:])

	case "project":
		if len(args) < 2 {
			return errors.New("usage: llm-wiki project create|list")
		}
		switch args[1] {
		case "create":
			return cmdProjectCreate(args[2:])
		case "list":
			return cmdProjectList(args[2:])
		default:
			return fmt.Errorf("unknown project command: %s", args[1])
		}
	case "reindex":
		return cmdReindex(args[1:])
	case "export":
		return cmdExport(args[1:])
	case "backup":
		return cmdBackup(args[1:])
	case "doctor":
		return cmdDoctor(args[1:])
	case "mcp-stdio":
		return cmdMCPStdio(args[1:])
	case "version", "--version", "-version":
		fmt.Println(version)
		return nil
	case "help", "--help", "-h":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command: %s", args[0])
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `llm-wiki - shared LLM Wiki for agents

Usage:
  llm-wiki serve [flags]
  llm-wiki project create|list [flags]
  llm-wiki reindex [flags]
  llm-wiki export --out DIR [--project SLUG] [flags]
  llm-wiki backup --out DIR [flags]
  llm-wiki doctor [flags]
  llm-wiki mcp-stdio --server URL
  llm-wiki version

Data flags: --data-dir, --listen, --max-upload-bytes
(or LLM_WIKI_DATA_DIR, LLM_WIKI_LISTEN, LLM_WIKI_MAX_UPLOAD_BYTES).
Offline commands acquire an exclusive lock on the data directory and therefore
cannot run while the server is running.`)
}

func configFlags(name string) (*config.Config, *flag.FlagSet) {
	cfg := config.Default()
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfg.Bind(fs)
	return &cfg, fs
}

func openStoreAndBlob(cfg *config.Config) (*store.Store, *blob.Store, error) {
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return nil, nil, err
	}
	blobs, err := blob.Open(cfg.BlobDir())
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	return st, blobs, nil
}

func cmdServe(args []string) error {
	cfg, fs := configFlags("serve")
	if err := fs.Parse(args); err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, blobs, err := openStoreAndBlob(cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	idx, err := search.Open(cfg.SearchDir())
	if err != nil {
		return err
	}
	defer idx.Close()
	svc := wiki.New(st, blobs, idx, wiki.Options{Logger: logger, MaxUploadBytes: cfg.MaxUploadBytes})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := svc.EnsureIndex(ctx); err != nil {
		return fmt.Errorf("initialize search index: %w", err)
	}
	mcpServer := mcpserver.NewServer(svc)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{
		// The server is normally reached through a reverse proxy on localhost
		// with the public Host header, which trips the SDK's localhost DNS
		// rebinding guard.
		Logger:                     logger,
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        cfg.MaxUploadBytes + (1 << 20),
		SessionTimeout:             30 * time.Minute,
	})
	api := &httpapi.API{Service: svc, Logger: logger}
	webHandler, err := web.New(svc, logger)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := st.DB.PingContext(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable","reason":"database"}`))
			return
		}
		if _, err := idx.DocCount(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable","reason":"search"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.Handle("/api/v1/", api.Handler())
	mux.Handle("/mcp", mcpHandler)
	mux.Handle("/", webHandler.Handler())

	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := svc.FlushSearch(ctx); err != nil && ctx.Err() == nil {
					logger.Warn("search outbox flush failed", "error", err)
				}
			}
		}
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           httpapi.SecurityHeaders(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("llm-wiki listening", "addr", cfg.Listen)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func cmdReindex(args []string) error {
	cfg, fs := configFlags("reindex")
	if err := fs.Parse(args); err != nil {
		return err
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, blobs, err := openStoreAndBlob(cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	idx, err := search.Open(cfg.SearchDir())
	if err != nil {
		return err
	}
	defer idx.Close()
	svc := wiki.New(st, blobs, idx, wiki.Options{Logger: slog.Default()})
	res, err := svc.Reindex(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("reindexed %d pages and %d sources\n", res.Pages, res.Sources)
	return nil
}

func cmdProjectCreate(args []string) error {
	cfg, fs := configFlags("project create")
	slug := fs.String("slug", "", "project slug")
	name := fs.String("name", "", "project name")
	description := fs.String("description", "", "project description")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *slug == "" || *name == "" {
		return errors.New("--slug and --name are required")
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, blobs, err := openStoreAndBlob(cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	svc := wiki.New(st, blobs, nil, wiki.Options{Logger: slog.Default()})
	p, err := svc.CreateProject(context.Background(), *slug, *name, *description)
	if err != nil {
		return err
	}
	fmt.Printf("project created: %s (%s)\n", p.Slug, p.ID)
	return nil
}

func cmdProjectList(args []string) error {
	cfg, fs := configFlags("project list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, blobs, err := openStoreAndBlob(cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	svc := wiki.New(st, blobs, nil, wiki.Options{Logger: slog.Default()})
	projects, err := svc.ListProjects(context.Background())
	if err != nil {
		return err
	}
	for _, p := range projects {
		fmt.Printf("%s\t%s\tpages=%d sources=%d\n", p.Slug, p.Name, p.Stats.Pages, p.Stats.Sources)
	}
	return nil
}

func cmdExport(args []string) error {
	cfg, fs := configFlags("export")
	out := fs.String("out", "", "output directory")
	project := fs.String("project", "", "project slug (all projects when omitted)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("--out is required")
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, blobs, err := openStoreAndBlob(cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	svc := wiki.New(st, blobs, nil, wiki.Options{Logger: slog.Default()})
	if err := export.Run(context.Background(), svc, *out, *project); err != nil {
		return err
	}
	fmt.Printf("exported to %s\n", *out)
	return nil
}

func cmdBackup(args []string) error {
	cfg, fs := configFlags("backup")
	out := fs.String("out", "", "backup directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("--out is required")
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	if err := ops.Backup(context.Background(), *cfg, *out); err != nil {
		return err
	}
	fmt.Printf("backup written to %s\n", *out)
	return nil
}

func cmdDoctor(args []string) error {
	cfg, fs := configFlags("doctor")
	if err := fs.Parse(args); err != nil {
		return err
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	findings, err := ops.Doctor(context.Background(), *cfg)
	if err != nil {
		return err
	}
	if len(findings) == 0 {
		fmt.Println("ok: no problems found")
		return nil
	}
	for _, f := range findings {
		fmt.Println("-", f)
	}
	return fmt.Errorf("doctor found %d issue(s)", len(findings))
}

func cmdMCPStdio(args []string) error {
	fs := flag.NewFlagSet("mcp-stdio", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	server := fs.String("server", os.Getenv("LLM_WIKI_SERVER"), "LLM Wiki base URL (env LLM_WIKI_SERVER)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *server == "" {
		return errors.New("--server (or LLM_WIKI_SERVER) is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return mcpserver.RunStdioBridge(ctx, *server)
}
