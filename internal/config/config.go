package config

import (
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	DataDir        string
	Listen         string
	PublicURL      string
	MaxUploadBytes int64
	SessionTTL     time.Duration
}

func Default() Config {
	c := Config{
		DataDir:        "./data",
		Listen:         "127.0.0.1:8080",
		PublicURL:      "http://localhost:8080",
		MaxUploadBytes: 10 << 20,
		SessionTTL:     7 * 24 * time.Hour,
	}
	if v := os.Getenv("LLM_WIKI_DATA_DIR"); v != "" {
		c.DataDir = v
	}
	if v := os.Getenv("LLM_WIKI_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("LLM_WIKI_PUBLIC_URL"); v != "" {
		c.PublicURL = v
	}
	if v := os.Getenv("LLM_WIKI_MAX_UPLOAD_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			c.MaxUploadBytes = n
		}
	}
	if v := os.Getenv("LLM_WIKI_SESSION_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			c.SessionTTL = d
		}
	}
	return c
}

func (c *Config) Bind(fs *flag.FlagSet) {
	fs.StringVar(&c.DataDir, "data-dir", c.DataDir, "data directory (env LLM_WIKI_DATA_DIR)")
	fs.StringVar(&c.Listen, "listen", c.Listen, "listen address (env LLM_WIKI_LISTEN)")
	fs.StringVar(&c.PublicURL, "public-url", c.PublicURL, "public base URL used for secure cookies (env LLM_WIKI_PUBLIC_URL)")
	fs.Int64Var(&c.MaxUploadBytes, "max-upload-bytes", c.MaxUploadBytes, "maximum raw source size in bytes (env LLM_WIKI_MAX_UPLOAD_BYTES)")
	fs.DurationVar(&c.SessionTTL, "session-ttl", c.SessionTTL, "web session lifetime (env LLM_WIKI_SESSION_TTL)")
}

func (c Config) DBPath() string     { return filepath.Join(c.DataDir, "wiki.db") }
func (c Config) BlobDir() string    { return filepath.Join(c.DataDir, "blobs") }
func (c Config) SearchDir() string  { return filepath.Join(c.DataDir, "search.bleve") }
func (c Config) LockPath() string   { return filepath.Join(c.DataDir, "llm-wiki.lock") }
func (c Config) SecureCookies() bool { return strings.HasPrefix(strings.ToLower(c.PublicURL), "https://") }
