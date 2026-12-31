package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mohemohe/llm-wiki/internal/tools"
	"github.com/mohemohe/llm-wiki/internal/wiki"
)

const Version = "0.1.0"

// NewServer builds an MCP server exposing the LLM Wiki tools. Authentication
// and actor injection are handled by the HTTP layer.
func NewServer(svc *wiki.Service) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "llm-wiki", Title: "LLM Wiki", Version: Version}, &mcp.ServerOptions{
		Instructions: "Shared LLM Wiki for agent memory. Read wiki_get_schema for the project first, search before writing, cite raw sources, and use wiki_apply_changes for multi-page updates.",
	})
	tools.Register(server, svc)
	return server
}

// RunStdioBridge connects to a remote LLM Wiki MCP endpoint and forwards tool
// calls over stdio. It lets MCP clients that only support stdio use the shared
// server without giving them direct database access.
func RunStdioBridge(ctx context.Context, endpoint, token string) error {
	endpoint = strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(endpoint, "/mcp") {
		endpoint += "/mcp"
	}
	httpClient := &http.Client{Transport: &bearerTransport{token: token, base: http.DefaultTransport}}
	client := mcp.NewClient(&mcp.Implementation{Name: "llm-wiki-bridge", Version: Version}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", endpoint, err)
	}
	defer session.Close()

	var remoteTools []*mcp.Tool
	cursor := ""
	for {
		res, err := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return fmt.Errorf("list remote tools: %w", err)
		}
		remoteTools = append(remoteTools, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	if len(remoteTools) == 0 {
		return errors.New("remote server exposed no tools")
	}
	local := mcp.NewServer(&mcp.Implementation{Name: "llm-wiki-bridge", Title: "LLM Wiki (stdio bridge)", Version: Version}, nil)
	for _, rt := range remoteTools {
		tool := rt
		name := tool.Name
		local.AddTool(&mcp.Tool{
			Name:         tool.Name,
			Title:        tool.Title,
			Description:  tool.Description,
			InputSchema:  tool.InputSchema,
			OutputSchema: tool.OutputSchema,
			Annotations:  tool.Annotations,
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args any = map[string]any{}
			if len(req.Params.Arguments) > 0 && string(req.Params.Arguments) != "null" {
				args = json.RawMessage(req.Params.Arguments)
			}
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil {
				return nil, err
			}
			return res, nil
		})
	}
	return local.Run(ctx, &mcp.StdioTransport{})
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}
