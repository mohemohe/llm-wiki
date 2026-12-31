package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"github.com/mohemohe/llm-wiki/internal/auth"
	"github.com/mohemohe/llm-wiki/internal/blob"
	"github.com/mohemohe/llm-wiki/internal/config"
	"github.com/mohemohe/llm-wiki/internal/export"
	mcpserver "github.com/mohemohe/llm-wiki/internal/mcp"
	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/ops"
	"github.com/mohemohe/llm-wiki/internal/search"
	"github.com/mohemohe/llm-wiki/internal/store"
	"github.com/mohemohe/llm-wiki/internal/web"
	"github.com/mohemohe/llm-wiki/internal/wiki"
	"github.com/mohemohe/llm-wiki/internal/httpapi"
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
	case "admin":
		if len(args) < 2 {
			return errors.New("usage: llm-wiki admin init|passwd")
		}
		switch args[1] {
		case "init":
			return cmdAdminInit(args[2:])
		case "passwd":
			return cmdAdminPasswd(args[2:])
		default:
			return fmt.Errorf("unknown admin command: %s", args[1])
		}
	case "token":
		if len(args) < 2 {
			return errors.New("usage: llm-wiki token create|list|revoke")
		}
		switch args[1] {
		case "create":
			return cmdTokenCreate(args[2:])
		case "list":
			return cmdTokenList(args[2:])
		case "revoke":
			return cmdTokenRevoke(args[2:])
		default:
			return fmt.Errorf("unknown token command: %s", args[1])
		}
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
  llm-wiki admin init|passwd [flags]
  llm-wiki token create|list|revoke [flags]
  llm-wiki project create|list [flags]
  llm-wiki reindex [flags]
  llm-wiki export --out DIR [--project SLUG] [flags]
  llm-wiki backup --out DIR [flags]
  llm-wiki doctor [flags]
  llm-wiki mcp-stdio --server URL --token TOKEN
  llm-wiki version

Data flags: --data-dir, --listen, --public-url, --max-upload-bytes, --session-ttl
(or LLM_WIKI_DATA_DIR, LLM_WIKI_LISTEN, LLM_WIKI_PUBLIC_URL,
 LLM_WIKI_MAX_UPLOAD_BYTES, LLM_WIKI_SESSION_TTL).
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
	authMgr := auth.New(st, cfg.SessionTTL)
	hasAdmin, err := authMgr.HasAdmin(ctx)
	if err != nil {
		return err
	}
	if !hasAdmin {
		return errors.New("admin user is not initialized; run `llm-wiki admin init` first")
	}
	mcpServer := mcpserver.NewServer(svc)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{
		// The server is normally reached through a reverse proxy on localhost
		// with the public Host header, which trips the SDK's localhost DNS
		// rebinding guard. Authentication is enforced by the bearer token.
		Logger:                     logger,
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        cfg.MaxUploadBytes + (1 << 20),
		SessionTimeout:             30 * time.Minute,
	})
	api := &httpapi.API{Service: svc, Auth: authMgr, Logger: logger}
	webHandler, err := web.New(svc, authMgr, logger, cfg.SecureCookies())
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
	mux.Handle("/mcp", api.RequireToken(mcpHandler))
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
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = authMgr.CleanupSessions(ctx)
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
		logger.Info("llm-wiki listening", "addr", cfg.Listen, "public_url", cfg.PublicURL)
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

func readLine(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := stdinReader.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

var stdinReader = bufio.NewReader(os.Stdin)

func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	return readLine("")
}

func cmdAdminInit(args []string) error {
	cfg, fs := configFlags("admin init")
	username := fs.String("username", "admin", "admin username")
	if err := fs.Parse(args); err != nil {
		return err
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	pw, err := readPassword("password: ")
	if err != nil {
		return err
	}
	pw2, err := readPassword("confirm password: ")
	if err != nil {
		return err
	}
	if pw != pw2 {
		return errors.New("passwords do not match")
	}
	u, err := auth.New(st, cfg.SessionTTL).InitAdmin(context.Background(), *username, pw)
	if err != nil {
		return err
	}
	fmt.Printf("admin initialized: %s (%s)\n", u.Username, u.ID)
	return nil
}

func cmdAdminPasswd(args []string) error {
	cfg, fs := configFlags("admin passwd")
	username := fs.String("username", "admin", "admin username")
	if err := fs.Parse(args); err != nil {
		return err
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	mgr := auth.New(st, cfg.SessionTTL)
	u, err := mgr.GetAdminByUsername(context.Background(), *username)
	if err != nil {
		return err
	}
	pw, err := readPassword("new password: ")
	if err != nil {
		return err
	}
	pw2, err := readPassword("confirm password: ")
	if err != nil {
		return err
	}
	if pw != pw2 {
		return errors.New("passwords do not match")
	}
	if err := mgr.ChangePassword(context.Background(), u.ID, pw); err != nil {
		return err
	}
	fmt.Println("password updated")
	return nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func cmdTokenCreate(args []string) error {
	cfg, fs := configFlags("token create")
	name := fs.String("name", "", "token name")
	var grants stringList
	fs.Var(&grants, "grant", "project:access (repeatable), e.g. demo:write")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" || len(grants) == 0 {
		return errors.New("--name and at least one --grant project:access are required")
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	gmap := map[string]string{}
	for _, g := range grants {
		slug, access, ok := strings.Cut(g, ":")
		if !ok || (access != model.AccessRead && access != model.AccessWrite) {
			return fmt.Errorf("invalid grant %q; use project:read or project:write", g)
		}
		var id string
		err := st.DB.QueryRow(`SELECT id FROM projects WHERE slug = ?`, strings.TrimSpace(slug)).Scan(&id)
		if err != nil {
			return fmt.Errorf("project %q: %w", slug, err)
		}
		gmap[id] = access
	}
	plain, tok, err := auth.New(st, cfg.SessionTTL).CreateToken(context.Background(), *name, gmap)
	if err != nil {
		return err
	}
	fmt.Printf("token (shown once): %s\nid: %s\n", plain, tok.ID)
	return nil
}

func cmdTokenList(args []string) error {
	cfg, fs := configFlags("token list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	tokens, err := auth.New(st, cfg.SessionTTL).ListTokens(context.Background())
	if err != nil {
		return err
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].Name < tokens[j].Name })
	for _, t := range tokens {
		status := "active"
		if t.RevokedAt != nil {
			status = "revoked"
		}
		var grants []string
		for _, g := range t.Grants {
			grants = append(grants, g.ProjectSlug+":"+g.Access)
		}
		fmt.Printf("%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Prefix, status, strings.Join(grants, ","))
	}
	return nil
}

func cmdTokenRevoke(args []string) error {
	cfg, fs := configFlags("token revoke")
	id := fs.String("id", "", "token ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" {
		return errors.New("--id is required")
	}
	lock, err := store.AcquireLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	if err := auth.New(st, cfg.SessionTTL).RevokeToken(context.Background(), *id); err != nil {
		return err
	}
	fmt.Println("token revoked")
	return nil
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
	admin := model.Actor{Type: model.ActorAdmin, ID: "cli", Name: "cli", Admin: true}
	p, err := svc.CreateProject(context.Background(), admin, *slug, *name, *description)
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
	admin := model.Actor{Type: model.ActorAdmin, ID: "cli", Name: "cli", Admin: true}
	projects, err := svc.ListProjects(context.Background(), admin)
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
	token := fs.String("token", os.Getenv("LLM_WIKI_TOKEN"), "API token (env LLM_WIKI_TOKEN)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *server == "" || *token == "" {
		return errors.New("--server and --token (or LLM_WIKI_SERVER and LLM_WIKI_TOKEN) are required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return mcpserver.RunStdioBridge(ctx, *server, *token)
}
