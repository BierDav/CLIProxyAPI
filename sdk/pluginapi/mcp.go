package pluginapi

import (
	"context"

	"github.com/MoeForge/moego/json"
)

// MCPServer lets a plugin serve MCP tools through the host's MCP gateway
// (fork patch "plugin-mcp", docs/mcp-gateway.md "Plugin servers"). Each
// declared server becomes one gateway upstream; its tools are exposed as
// "<server>__<tool>". The host forwards tools/list and tools/call to the
// plugin and handles everything else (client keys, filters, caching).
//
// ABI 1 plugins declare it with capabilities.mcp_servers in the
// plugin.register result and answer the mcp.tools.list and mcp.tools.call
// methods. ABI 2 has no binding for it yet.
type MCPServer interface {
	// MCPServers lists the servers the plugin declared at registration.
	MCPServers() []MCPServerInfo
	// ListMCPTools returns the current tools of one server.
	ListMCPTools(context.Context, MCPListToolsRequest) (MCPListToolsResponse, error)
	// CallMCPTool runs one tool of one server.
	CallMCPTool(context.Context, MCPCallToolRequest) (MCPCallToolResponse, error)
}

// MCPServerInfo describes one plugin MCP server.
type MCPServerInfo struct {
	// Name is the gateway upstream name and tool prefix: letters, digits and
	// '-', at most 32 characters.
	Name string `json:"name"`
	// Title is a human-readable server name.
	Title string `json:"title,omitempty"`
	// Description explains the server to MCP clients.
	Description string `json:"description,omitempty"`
}

// MCPListToolsRequest asks for the tools of one server.
type MCPListToolsRequest struct {
	Server string `json:"server"`
}

// MCPListToolsResponse lists tools as MCP Tool objects (name, description,
// inputSchema, outputSchema, annotations, ...).
type MCPListToolsResponse struct {
	Tools []json.RawMessage `json:"tools"`
}

// MCPCallToolRequest runs one tool.
type MCPCallToolRequest struct {
	Server string `json:"server"`
	// Name is the tool name without the gateway prefix.
	Name string `json:"name"`
	// Arguments is the JSON object of tool arguments.
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// MCPCallToolResponse carries an MCP CallToolResult object (content,
// structuredContent, isError). Tool failures belong in the result with
// isError set; an RPC error reports that the plugin could not run the tool.
type MCPCallToolResponse struct {
	Result json.RawMessage `json:"result"`
}
