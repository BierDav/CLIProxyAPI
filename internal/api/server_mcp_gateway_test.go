package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func startMCPUpstream(t *testing.T) string {
	t.Helper()
	upstream := mcp.NewServer(&mcp.Implementation{Name: "docs", Version: "test"}, nil)
	upstream.AddTool(&mcp.Tool{Name: "search", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found"}}}, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil))
	t.Cleanup(func() {
		httpServer.CloseClientConnections()
		httpServer.Close()
	})
	return httpServer.URL
}

type mcpKeyTransport struct{ key string }

func (k mcpKeyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+k.key)
	return http.DefaultTransport.RoundTrip(req)
}

func postMCPInitialize(t *testing.T, s *Server, key string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	recorder := httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, req)
	return recorder
}

func TestMCPGatewayRouteAuthReloadAndStatus(t *testing.T) {
	upstreamURL := startMCPUpstream(t)
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}}}
	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	s := newTestServerWithConfig(t, cfg)
	t.Cleanup(s.closeMCPGateway)

	if got := postMCPInitialize(t, s, "test-key").Code; got != http.StatusNotFound {
		t.Fatalf("disabled gateway status = %d, want 404", got)
	}

	// Enable the gateway through the regular hot-reload path.
	next := s.getConfig().CloneForRuntime()
	next.MCPGateway = proxyconfig.MCPGatewayConfig{
		Enabled:   true,
		Upstreams: []proxyconfig.MCPGatewayUpstream{{Name: "docs", URL: upstreamURL}},
	}
	s.UpdateClients(next)

	for _, tc := range []struct {
		name string
		key  string
		want int
	}{
		{"missing key", "", http.StatusUnauthorized},
		{"wrong key", "nope", http.StatusUnauthorized},
		{"valid key", "test-key", http.StatusOK},
	} {
		if got := postMCPInitialize(t, s, tc.key); got.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d, body %s", tc.name, got.Code, tc.want, got.Body.String())
		}
	}

	// A real client over the full middleware stack (logging, compression, auth).
	proxy := httptest.NewServer(s.engine)
	t.Cleanup(func() {
		proxy.CloseClientConnections()
		proxy.Close()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil)
	session, errConnect := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   proxy.URL + "/mcp",
		HTTPClient: &http.Client{Transport: mcpKeyTransport{key: "test-key"}},
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-06-18"})
	if errConnect != nil {
		t.Fatalf("connect: %v", errConnect)
	}
	defer func() { _ = session.Close() }()
	result, errCall := session.CallTool(ctx, &mcp.CallToolParams{Name: "docs__search"})
	if errCall != nil || result.IsError {
		t.Fatalf("docs__search: %v %+v", errCall, result)
	}
	if text, ok := result.Content[0].(*mcp.TextContent); !ok || text.Text != "found" {
		t.Fatalf("docs__search content = %+v", result.Content)
	}

	req := httptest.NewRequest(http.MethodGet, "/v0/management/mcp-gateway/status", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	recorder := httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status endpoint without management key = %d, want 401", recorder.Code)
	}
	req.Header.Set("Authorization", "Bearer test-password")
	recorder = httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status endpoint = %d: %s", recorder.Code, recorder.Body.String())
	}
	var status struct {
		Enabled   bool `json:"enabled"`
		Upstreams []struct {
			Name      string `json:"name"`
			State     string `json:"state"`
			ToolCount int    `json:"tool_count"`
		} `json:"upstreams"`
	}
	if errDecode := json.Unmarshal(recorder.Body.Bytes(), &status); errDecode != nil {
		t.Fatal(errDecode)
	}
	if !status.Enabled || len(status.Upstreams) != 1 || status.Upstreams[0].Name != "docs" || status.Upstreams[0].State != "connected" || status.Upstreams[0].ToolCount != 1 {
		t.Fatalf("status = %s", recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "test-key") {
		t.Fatal("status leaks a client key")
	}
}

func TestMCPGatewayConfigParses(t *testing.T) {
	cfg, errParse := proxyconfig.ParseConfigBytes([]byte(`
api-keys: [k]
mcp-gateway:
  enabled: true
  tool-cache-ttl: 2m
  upstreams:
    - name: docs
      url: https://mcp.example.com/mcp
      headers: {Authorization: "Bearer ${DOCS_TOKEN}"}
      exclude-tools: [delete]
      timeout: 60s
    - name: local
      transport: stdio
      command: npx
      args: [-y, some-mcp-server]
  keys:
    - api-key: k
      upstreams: [docs]
`))
	if errParse != nil {
		t.Fatal(errParse)
	}
	gw := cfg.MCPGateway
	if !gw.Enabled || gw.ToolCacheTTL != "2m" || len(gw.Upstreams) != 2 || gw.Upstreams[1].Transport != "stdio" || gw.Upstreams[0].Timeout != "60s" || len(gw.Keys) != 1 {
		t.Fatalf("parsed = %+v", gw)
	}
}

// The section survives the v8 layout and a v8 configuration write, which the
// management API performs on every config change.
func TestMCPGatewayConfigSurvivesV8Save(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\naccess:\n  api-keys: [k]\nmcp-gateway:\n  enabled: true\n  upstreams:\n    - name: docs\n      url: https://mcp.example.com/mcp\n"
	if errWrite := os.WriteFile(path, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := proxyconfig.LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	if !cfg.MCPGateway.Enabled || len(cfg.MCPGateway.Upstreams) != 1 || len(cfg.APIKeys) != 1 {
		t.Fatalf("loaded = %+v keys=%v", cfg.MCPGateway, cfg.APIKeys)
	}
	cfg.MCPGateway.Upstreams[0].ExcludeTools = []string{"delete"}
	if errSave := proxyconfig.SaveConfigPreserveComments(path, cfg, true); errSave != nil {
		t.Fatal(errSave)
	}
	reloaded, errReload := proxyconfig.LoadConfig(path)
	if errReload != nil {
		t.Fatal(errReload)
	}
	if !reloaded.MCPGateway.Enabled || len(reloaded.MCPGateway.Upstreams) != 1 || len(reloaded.MCPGateway.Upstreams[0].ExcludeTools) != 1 {
		saved, _ := os.ReadFile(path)
		t.Fatalf("after save: %+v\n%s", reloaded.MCPGateway, saved)
	}
}

// Template API keys put the proxy in safe mode; /mcp is a proxy endpoint and
// must be blocked like /v1.
func TestMCPGatewayBlockedInExampleAPIKeySafeMode(t *testing.T) {
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"your-api-key-1"}}}
	cfg.MCPGateway = proxyconfig.MCPGatewayConfig{Enabled: true, Upstreams: []proxyconfig.MCPGatewayUpstream{{Name: "docs", URL: startMCPUpstream(t)}}}
	s := newTestServerWithConfig(t, cfg, WithExampleAPIKeySafeMode())
	t.Cleanup(s.closeMCPGateway)
	recorder := postMCPInitialize(t, s, "your-api-key-1")
	if recorder.Code != http.StatusForbidden || recorder.Header().Get("X-CPA-SAFE-MODE") != "example-api-key" {
		t.Fatalf("status = %d headers = %v body = %s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
}
