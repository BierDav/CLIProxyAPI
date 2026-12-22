package pluginhost

import (
	"context"
	"errors"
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

type panicMCPServer struct{ pluginapi.MCPServer }

func (panicMCPServer) ListMCPTools(context.Context, pluginapi.MCPListToolsRequest) (pluginapi.MCPListToolsResponse, error) {
	panic("boom")
}

func TestGuardedMCPServerOnlyCallsTheCurrentInstance(t *testing.T) {
	client := &mcpTestClient{capabilities: `{"mcp_servers":[{"name":"lib"}]}`}
	plugin, err := registerRPCPlugin(context.Background(), New(), "p", client, pluginabi.MethodPluginRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := New()
	h.loaded["p"] = &loadedPlugin{id: "p", runtimeGeneration: 2}
	guarded := guardedMCPServer{host: h, id: "p", generation: 2, inner: plugin.Capabilities.MCPServer}
	if _, err = guarded.ListMCPTools(context.Background(), pluginapi.MCPListToolsRequest{Server: "lib"}); err != nil {
		t.Fatalf("current instance: %v", err)
	}

	// A replaced instance is not called again.
	h.loaded["p"].runtimeGeneration = 3
	if _, err = guarded.ListMCPTools(context.Background(), pluginapi.MCPListToolsRequest{Server: "lib"}); !errors.Is(err, errMCPPluginGone) {
		t.Fatalf("replaced instance: err = %v", err)
	}

	// An instance quiesced for its replacement or awaiting recovery is not
	// called either.
	h.loaded["p"].runtimeGeneration = 2
	for _, lp := range []*loadedPlugin{{id: "p", runtimeGeneration: 2, homeSuspended: true}, {id: "p", runtimeGeneration: 2, needsRecovery: true}} {
		h.loaded["p"] = lp
		if _, err = guarded.ListMCPTools(context.Background(), pluginapi.MCPListToolsRequest{Server: "lib"}); !errors.Is(err, errMCPPluginGone) {
			t.Fatalf("suspended=%v recovery=%v: err = %v", lp.homeSuspended, lp.needsRecovery, err)
		}
	}

	// A panic fuses the instance and becomes an error; later calls are refused.
	h.loaded["p"] = &loadedPlugin{id: "p", runtimeGeneration: 2}
	panicking := guardedMCPServer{host: h, id: "p", generation: 2, inner: panicMCPServer{}}
	if _, err = panicking.ListMCPTools(context.Background(), pluginapi.MCPListToolsRequest{}); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("panic: err = %v", err)
	}
	if !h.isPluginFused("p") {
		t.Fatal("panic did not fuse the plugin")
	}
	if _, err = guarded.CallMCPTool(context.Background(), pluginapi.MCPCallToolRequest{Server: "lib", Name: "echo"}); !errors.Is(err, errMCPPluginGone) {
		t.Fatalf("fused plugin: err = %v", err)
	}
}
