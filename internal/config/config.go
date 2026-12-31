package config

import (
	"flag"
	"os"
	"path/filepath"
	"strconv"
)

type Config struct {
	DataDir        string
	Listen         string
	MaxUploadBytes int64
}

func Default() Config {
	c := Config{
		DataDir:        "./data",
		Listen:         "127.0.0.1:8080",
		MaxUploadBytes: 10 << 20,
	}
	if v := os.Getenv("LLM_WIKI_DATA_DIR"); v != "" {
		c.DataDir = v
	}
	if v := os.Getenv("LLM_WIKI_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("LLM_WIKI_MAX_UPLOAD_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			c.MaxUploadBytes = n
		}
	}
	return c
}

func (c *Config) Bind(fs *flag.FlagSet) {
	fs.StringVar(&c.DataDir, "data-dir", c.DataDir, "data directory (env LLM_WIKI_DATA_DIR)")
	fs.StringVar(&c.Listen, "listen", c.Listen, "listen address (env LLM_WIKI_LISTEN)")
	fs.Int64Var(&c.MaxUploadBytes, "max-upload-bytes", c.MaxUploadBytes, "maximum raw source size in bytes (env LLM_WIKI_MAX_UPLOAD_BYTES)")
}

func (c Config) DBPath() string    { return filepath.Join(c.DataDir, "wiki.db") }
func (c Config) BlobDir() string   { return filepath.Join(c.DataDir, "blobs") }
func (c Config) SearchDir() string { return filepath.Join(c.DataDir, "search.bleve") }
func (c Config) LockPath() string  { return filepath.Join(c.DataDir, "llm-wiki.lock") }
