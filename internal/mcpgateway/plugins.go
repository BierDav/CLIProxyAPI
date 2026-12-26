package mcpgateway

// Plugin servers (docs/mcp-gateway.md, "Plugin servers"): MCP servers that
// CLIProxyAPI plugins declare. Each one becomes a native upstream whose
// in-process server forwards tools/list and tools/call to the plugin, so
// prefixes, key access, filters and caching work as for any other upstream.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	log "github.com/sirupsen/logrus"
)

// PluginBackend is the part of a plugin the gateway calls.
type PluginBackend interface {
	// ListTools returns the server's tools as MCP Tool objects.
	ListTools(ctx context.Context) ([]json.RawMessage, error)
	// CallTool runs one tool and returns an MCP CallToolResult object.
	CallTool(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error)
}

// PluginServer is one MCP server provided by a plugin.
type PluginServer struct {
	// Name is the upstream name and tool prefix.
	Name        string
	Title       string
	Description string
	// PluginID names the providing plugin in logs and status.
	PluginID string
	// Revision changes when the plugin instance changes; a new revision
	// reconnects the upstream.
	Revision string
	Backend  PluginBackend
}

// SetPluginServers replaces the plugin servers and reapplies the last
// configuration. Configured upstreams win name conflicts.
func (g *Gateway) SetPluginServers(servers []PluginServer) {
	if g == nil {
		return
	}
	g.applyMu.Lock()
	defer g.applyMu.Unlock()
	g.mu.Lock()
	g.pluginServers = append([]PluginServer(nil), servers...)
	cfg, keys := g.lastConfig, g.lastClientKeys
	g.mu.Unlock()
	g.applyLocked(cfg, keys)
}

// appendPluginSpecs adds a native upstream for each plugin server whose name
// is free.
func appendPluginSpecs(next *settings, servers []PluginServer) {
	taken := make(map[string]bool, len(next.upstreams))
	for _, spec := range next.upstreams {
		taken[strings.ToLower(spec.Name)] = true
	}
	for _, server := range servers {
		folded := strings.ToLower(server.Name)
		switch {
		case server.Backend == nil || !validUpstreamName(server.Name):
			log.WithField("component", "mcp-gateway").Warnf("mcp gateway: ignoring plugin %s server with invalid name %q", server.PluginID, server.Name)
			continue
		case folded == uploadUpstream || taken[folded]:
			log.WithField("component", "mcp-gateway").Warnf("mcp gateway: plugin %s server %q conflicts with a configured upstream and was skipped", server.PluginID, server.Name)
			continue
		}
		taken[folded] = true
		server := server
		next.upstreams = append(next.upstreams, upstreamSpec{
			Name:        server.Name,
			Transport:   transportNative,
			fingerprint: fingerprint([]string{"plugin", server.PluginID, server.Revision, server.Title, server.Description}),
			native:      func() *mcp.Server { return newPluginMCPServer(server) },
		})
	}
}

// fingerprint hashes the identity of a plugin server, so a change to it
// reconnects the upstream.
func fingerprint(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// newPluginMCPServer returns an in-process MCP server that answers
// tools/list and tools/call from the plugin on every request, so tool changes
// in the plugin show up on the next refresh.
func newPluginMCPServer(p PluginServer) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: p.Name, Title: p.Title, Version: p.Revision}, &mcp.ServerOptions{
		Instructions: p.Description,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				return listPluginTools(ctx, p)
			case "tools/call":
				call, ok := req.(*mcp.CallToolRequest)
				if !ok || call.Params == nil {
					return nil, fmt.Errorf("invalid tools/call request")
				}
				return callPluginTool(ctx, p, call.Params.Name, call.Params.Arguments), nil
			}
			return next(ctx, method, req)
		}
	})
	return srv
}

func listPluginTools(ctx context.Context, p PluginServer) (*mcp.ListToolsResult, error) {
	raw, err := p.Backend.ListTools(ctx)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: list tools: %w", p.PluginID, err)
	}
	out := &mcp.ListToolsResult{Tools: make([]*mcp.Tool, 0, len(raw))}
	for _, item := range raw {
		var tool mcp.Tool
		if errDecode := json.Unmarshal(item, &tool); errDecode != nil || tool.Name == "" {
			log.WithField("component", "mcp-gateway").Warnf("mcp gateway: plugin %s server %s returned an invalid tool: %v", p.PluginID, p.Name, errDecode)
			continue
		}
		if tool.InputSchema == nil {
			tool.InputSchema = map[string]any{"type": "object"}
		}
		out.Tools = append(out.Tools, &tool)
	}
	return out, nil
}

// callPluginTool runs a tool. Plugin failures become tool errors, so the
// client sees the reason instead of a protocol error.
func callPluginTool(ctx context.Context, p PluginServer, name string, arguments json.RawMessage) *mcp.CallToolResult {
	raw, err := p.Backend.CallTool(ctx, name, arguments)
	if err != nil {
		return toolError(fmt.Sprintf("plugin %s could not run %s: %v", p.PluginID, name, err))
	}
	var result mcp.CallToolResult
	if errDecode := json.Unmarshal(raw, &result); errDecode != nil {
		return toolError(fmt.Sprintf("plugin %s returned an invalid result for %s: %v", p.PluginID, name, errDecode))
	}
	if result.Content == nil {
		result.Content = []mcp.Content{}
	}
	return &result
}

func toolError(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
