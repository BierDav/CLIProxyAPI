package mcpgateway

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type fakePluginBackend struct {
	tools    atomic.Value // []json.RawMessage
	listErr  error
	callErr  error
	lastArgs atomic.Value // string
}

func newFakePluginBackend(tools ...string) *fakePluginBackend {
	b := &fakePluginBackend{}
	b.setTools(tools...)
	return b
}

func (b *fakePluginBackend) setTools(tools ...string) {
	raw := make([]json.RawMessage, 0, len(tools))
	for _, tool := range tools {
		raw = append(raw, json.RawMessage(tool))
	}
	b.tools.Store(raw)
}

func (b *fakePluginBackend) ListTools(context.Context) ([]json.RawMessage, error) {
	if b.listErr != nil {
		return nil, b.listErr
	}
	return b.tools.Load().([]json.RawMessage), nil
}

func (b *fakePluginBackend) CallTool(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if b.callErr != nil {
		return nil, b.callErr
	}
	b.lastArgs.Store(string(args))
	return json.RawMessage(`{"content":[{"type":"text","text":"ran ` + name + `"}],"structuredContent":{"ok":true}}`), nil
}

// pluginGatewaySession returns a client session on a gateway serving the
// given plugin servers.
func pluginGatewaySession(t *testing.T, servers []PluginServer) (*Gateway, *mcp.ClientSession) {
	t.Helper()
	g := newGateway(config.MCPGatewayConfig{Enabled: true}, []string{"key"}, defaultConnectTimeout)
	t.Cleanup(g.Close)
	g.SetPluginServers(servers)
	return g, connectClient(t, startGateway(t, g).URL, "key")
}

func TestPluginServerToolsAreExposedAndCalled(t *testing.T) {
	backend := newFakePluginBackend(`{"name":"search","description":"find","inputSchema":{"type":"object","properties":{"q":{"type":"string"}}}}`, `{"name":""}`, `not json`)
	_, cs := pluginGatewaySession(t, []PluginServer{{Name: "library", PluginID: "lib", Revision: "1", Backend: backend}})

	if names := toolNames(t, cs); len(names) != 1 || names[0] != "library__search" {
		t.Fatalf("tools = %v, want [library__search]", names)
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "library__search", Arguments: map[string]any{"q": "dune"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 1 || res.Content[0].(*mcp.TextContent).Text != "ran search" {
		t.Fatalf("result = %+v", res)
	}
	if got, _ := backend.lastArgs.Load().(string); !strings.Contains(got, `"dune"`) {
		t.Fatalf("plugin got arguments %q", got)
	}
}

// Upload refs may expand to maxExpandedBytes in one call, above the 16 MiB
// message limit of the SDK's in-memory transport.
func TestPluginServerLargeArguments(t *testing.T) {
	backend := newFakePluginBackend(`{"name":"submit","inputSchema":{"type":"object"}}`)
	g, cs := pluginGatewaySession(t, []PluginServer{{Name: "moodle", PluginID: "moodle", Revision: "1", Backend: backend}})
	size := maxUploadBytes / 2
	if err := g.uploads.reserve(size); err != nil {
		t.Fatal(err)
	}
	ref, _ := g.uploads.store(make([]byte, size))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "moodle__submit", Arguments: map[string]any{"file": ref}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("result = %+v", res)
	}
	if got, _ := backend.lastArgs.Load().(string); len(got) < base64.StdEncoding.EncodedLen(size) {
		t.Fatalf("plugin got %d bytes of arguments", len(got))
	}
}

func TestPluginServerCallFailureIsToolError(t *testing.T) {
	backend := newFakePluginBackend(`{"name":"search","inputSchema":{"type":"object"}}`)
	backend.callErr = errors.New("plugin crashed")
	_, cs := pluginGatewaySession(t, []PluginServer{{Name: "library", PluginID: "lib", Revision: "1", Backend: backend}})
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "library__search", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "plugin crashed") {
		t.Fatalf("result = %+v", res)
	}
}

func TestPluginServersYieldToConfiguredNamesAndReconnectOnRevision(t *testing.T) {
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("taken", "http://127.0.0.1:1")}}, []string{"key"}, defaultConnectTimeout)
	t.Cleanup(g.Close)
	a := newFakePluginBackend(`{"name":"one","inputSchema":{"type":"object"}}`)
	g.SetPluginServers([]PluginServer{
		{Name: "taken", PluginID: "x", Revision: "1", Backend: a},
		{Name: uploadUpstream, PluginID: "x", Revision: "1", Backend: a},
		{Name: "bad_name", PluginID: "x", Revision: "1", Backend: a},
		{Name: "lib", PluginID: "x", Revision: "1", Backend: a},
	})
	gen := g.current()
	if _, ok := gen.upstreams["lib"]; !ok || len(gen.upstreams) != 2 {
		t.Fatalf("upstreams = %v, want taken and lib", keysOf(gen.upstreams))
	}
	first := gen.upstreams["lib"].conn

	// A configuration reload keeps the plugin server and its connection.
	g.Apply(config.MCPGatewayConfig{Enabled: true}, []string{"key"})
	if got := g.current().upstreams["lib"]; got == nil || got.conn != first {
		t.Fatal("reload dropped or reconnected the plugin server")
	}
	// A new plugin revision reconnects; removing the plugin removes it.
	g.SetPluginServers([]PluginServer{{Name: "lib", PluginID: "x", Revision: "2", Backend: a}})
	if got := g.current().upstreams["lib"]; got == nil || got.conn == first {
		t.Fatal("new revision kept the old connection")
	}
	g.SetPluginServers(nil)
	if _, ok := g.current().upstreams["lib"]; ok {
		t.Fatal("removed plugin server still served")
	}
	// A disabled gateway serves no plugin servers.
	g.SetPluginServers([]PluginServer{{Name: "lib", PluginID: "x", Revision: "2", Backend: a}})
	g.Apply(config.MCPGatewayConfig{Enabled: false}, nil)
	if len(g.current().upstreams) != 0 {
		t.Fatal("disabled gateway serves plugin servers")
	}
}

func keysOf(m map[string]*entry) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
