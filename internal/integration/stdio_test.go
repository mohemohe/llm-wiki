package integration

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStdioBridgeForwardsTools(t *testing.T) {
	env := newEnv(t)
	bin := filepath.Join(t.TempDir(), "llm-wiki")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "./cmd/llm-wiki")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build bridge binary: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.Command(bin, "mcp-stdio", "--server", env.ts.URL, "--token", env.token)
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect stdio bridge: %v", err)
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 16 {
		t.Fatalf("list bridged tools: %v count=%d", err, len(tools.Tools))
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "wiki_create_page",
		Arguments: map[string]any{
			"project": "demo", "title": "Bridge Page", "body": "created through stdio bridge",
		},
	})
	if err != nil {
		t.Fatalf("call bridged tool: %v", err)
	}
	if res.IsError {
		t.Fatalf("bridged tool returned error: %+v", res.Content)
	}
}
