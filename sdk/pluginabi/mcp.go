package pluginabi

// ABI 1 methods of the plugin MCP server capability (fork patch
// "plugin-mcp", see pluginapi.MCPServer).
const (
	// MethodMCPToolsList asks a plugin for the tools of one declared server.
	MethodMCPToolsList = "mcp.tools.list"
	// MethodMCPToolsCall runs one tool of one declared server.
	MethodMCPToolsCall = "mcp.tools.call"
)
