package pluginhost

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// mcpTestClient is an ABI 1 plugin that declares MCP servers and records the
// MCP calls it receives.
type mcpTestClient struct {
	capabilities string
	calls        map[string][]byte
}

func (c *mcpTestClient) Call(_ context.Context, method string, request []byte) ([]byte, error) {
	if c.calls == nil {
		c.calls = map[string][]byte{}
	}
	c.calls[method] = append([]byte(nil), request...)
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		return []byte(`{"ok":true,"result":{"schema_version":7,"metadata":{"Name":"mcp-test","Version":"1.0.0","Author":"test","GitHubRepository":"https://github.com/router-for-me/CLIProxyAPI"},"capabilities":` + c.capabilities + `}}`), nil
	case pluginabi.MethodMCPToolsList:
		return []byte(`{"ok":true,"result":{"tools":[{"name":"echo","inputSchema":{"type":"object"}}]}}`), nil
	case pluginabi.MethodMCPToolsCall:
		return []byte(`{"ok":true,"result":{"result":{"content":[{"type":"text","text":"hi"}]}}}`), nil
	}
	return []byte(`{"ok":false,"error":{"code":"unknown_method","message":"unknown method"}}`), nil
}

func (c *mcpTestClient) Shutdown() {}

func TestRPCPluginDeclaresMCPServers(t *testing.T) {
	client := &mcpTestClient{capabilities: `{"mcp_servers":[{"name":"library","title":"Library"},{"name":"bad name"},{"name":"library"},{"name":"mail"}]}`}
	plugin, err := registerRPCPlugin(context.Background(), New(), "mcp-test", client, pluginabi.MethodPluginRegister, nil)
	if err != nil {
		t.Fatalf("registerRPCPlugin() error = %v", err)
	}
	server := plugin.Capabilities.MCPServer
	if server == nil {
		t.Fatal("MCPServer capability not set")
	}
	infos := server.MCPServers()
	if len(infos) != 2 || infos[0].Name != "library" || infos[0].Title != "Library" || infos[1].Name != "mail" {
		t.Fatalf("MCPServers() = %+v, want library and mail", infos)
	}

	tools, err := server.ListMCPTools(context.Background(), pluginapi.MCPListToolsRequest{Server: "library"})
	if err != nil || len(tools.Tools) != 1 || !strings.Contains(string(tools.Tools[0]), `"echo"`) {
		t.Fatalf("ListMCPTools() = %+v, %v", tools, err)
	}
	result, err := server.CallMCPTool(context.Background(), pluginapi.MCPCallToolRequest{Server: "library", Name: "echo", Arguments: json.RawMessage(`{"x":1}`)})
	if err != nil || !strings.Contains(string(result.Result), `"hi"`) {
		t.Fatalf("CallMCPTool() = %s, %v", result.Result, err)
	}
	var sent map[string]any
	if errDecode := json.Unmarshal(client.calls[pluginabi.MethodMCPToolsCall], &sent); errDecode != nil {
		t.Fatal(errDecode)
	}
	if sent["server"] != "library" || sent["name"] != "echo" || sent["arguments"].(map[string]any)["x"] != float64(1) {
		t.Fatalf("mcp.tools.call request = %v", sent)
	}
}

func TestRPCPluginWithoutMCPServers(t *testing.T) {
	for _, caps := range []string{`{"management_api":true}`, `{"management_api":true,"mcp_servers":"not a list"}`} {
		client := &mcpTestClient{capabilities: caps}
		plugin, err := registerRPCPlugin(context.Background(), New(), "plain", client, pluginabi.MethodPluginRegister, nil)
		if err != nil {
			t.Fatalf("%s: registerRPCPlugin() error = %v", caps, err)
		}
		if plugin.Capabilities.MCPServer != nil {
			t.Fatalf("%s: MCPServer capability set", caps)
		}
		if plugin.Capabilities.ManagementAPI == nil {
			t.Fatalf("%s: other capabilities lost", caps)
		}
	}
}
