package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// postMCP sends one stateless 2026-07-28 request to /mcp.
func postMCP(t *testing.T, s *Server, key, method string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"t","version":"1"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", method)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	recorder := httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, req)
	return recorder
}

func postMCPDiscover(t *testing.T, s *Server, key string) *httptest.ResponseRecorder {
	t.Helper()
	return postMCP(t, s, key, "server/discover")
}

func TestMCPGatewayRouteAuthReloadAndStatus(t *testing.T) {
	upstreamURL := startMCPUpstream(t)
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}}}
	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	s := newTestServerWithConfig(t, cfg)
	t.Cleanup(s.closeMCPGateway)

	if got := postMCPDiscover(t, s, "test-key").Code; got != http.StatusNotFound {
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
		if got := postMCPDiscover(t, s, tc.key); got.Code != tc.want {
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
	}, nil)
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

	// An upload URL takes the file without an API key, over the full stack.
	result, errCall = session.CallTool(ctx, &mcp.CallToolParams{Name: "gateway__upload_file"})
	if errCall != nil || result.IsError {
		t.Fatalf("gateway__upload_file: %v %+v", errCall, result)
	}
	uploadURL, _ := result.StructuredContent.(map[string]any)["upload_url"].(string)
	if !strings.HasPrefix(uploadURL, proxy.URL+"/mcp/uploads/") {
		t.Fatalf("upload_url = %q", uploadURL)
	}
	uploadReq, _ := http.NewRequest(http.MethodPut, uploadURL, strings.NewReader("file bytes"))
	uploadResp, errUpload := http.DefaultClient.Do(uploadReq)
	if errUpload != nil {
		t.Fatal(errUpload)
	}
	_ = uploadResp.Body.Close()
	if uploadResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d", uploadResp.StatusCode)
	}
	// A rejected request uses the URL up too, so a logged path is dead.
	result, _ = session.CallTool(ctx, &mcp.CallToolParams{Name: "gateway__upload_file"})
	rejectedURL, _ := result.StructuredContent.(map[string]any)["upload_url"].(string)
	for _, method := range []string{http.MethodDelete, http.MethodPut} {
		uploadReq, _ = http.NewRequest(method, rejectedURL, strings.NewReader("x"))
		uploadResp, errUpload = http.DefaultClient.Do(uploadReq)
		if errUpload != nil {
			t.Fatal(errUpload)
		}
		_ = uploadResp.Body.Close()
		if want := map[string]int{http.MethodDelete: http.StatusMethodNotAllowed, http.MethodPut: http.StatusNotFound}[method]; uploadResp.StatusCode != want {
			t.Fatalf("%s after a rejected request: %d, want %d", method, uploadResp.StatusCode, want)
		}
	}
	uploadReq, _ = http.NewRequest(http.MethodPut, proxy.URL+"/mcp/uploads/guessed", strings.NewReader("x"))
	if uploadResp, errUpload = http.DefaultClient.Do(uploadReq); errUpload != nil || uploadResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown upload token: %v %v", errUpload, uploadResp)
	}
	_ = uploadResp.Body.Close()

	// The download route is public too: an unknown token is 404, not 401.
	downloadResp, errDownload := http.Get(proxy.URL + "/mcp/downloads/guessed")
	if errDownload != nil || downloadResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown download token: %v %v", errDownload, downloadResp)
	}
	if text, _ := io.ReadAll(downloadResp.Body); !strings.Contains(string(text), "download URL") {
		t.Fatalf("unknown download token: %q", text)
	}
	_ = downloadResp.Body.Close()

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
	recorder := postMCPDiscover(t, s, "your-api-key-1")
	if recorder.Code != http.StatusForbidden || recorder.Header().Get("X-CPA-SAFE-MODE") != "example-api-key" {
		t.Fatalf("status = %d headers = %v body = %s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
}

// postMCPToolsList returns the HTTP status and whether the docs tool is listed.
func postMCPToolsList(t *testing.T, s *Server, key string) (int, bool) {
	t.Helper()
	recorder := postMCP(t, s, key, "tools/list")
	return recorder.Code, strings.Contains(recorder.Body.String(), "docs__search")
}

// Two overlapping reloads must leave the access keys and the MCP policy on the
// same configuration, and the window between publishing the two fails closed.
func TestMCPGatewayOverlappingReloadsKeepAccessAndPolicyTogether(t *testing.T) {
	upstreamURL := startMCPUpstream(t)
	gateway := proxyconfig.MCPGatewayConfig{Enabled: true, Upstreams: []proxyconfig.MCPGatewayUpstream{{Name: "docs", URL: upstreamURL}}}
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"key-0"}}, MCPGateway: gateway}
	s := newTestServerWithConfig(t, cfg)
	t.Cleanup(s.closeMCPGateway)
	if code, sees := postMCPToolsList(t, s, "key-0"); code != http.StatusOK || !sees {
		t.Fatalf("initial key: status %d, sees %v", code, sees)
	}

	withKey := func(key string) *proxyconfig.Config {
		next := s.getConfig().CloneForRuntime()
		next.APIKeys = []string{key}
		next.MCPGateway = gateway
		return next
	}
	cfgA, cfgB := withKey("key-a"), withKey("key-b")

	paused := make(chan struct{})
	release := make(chan struct{})
	var first atomic.Bool
	mcpPolicyPublishHook = func() {
		if first.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
	}
	t.Cleanup(func() { mcpPolicyPublishHook = nil })

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		s.UpdateClients(cfgA)
	}()
	<-paused
	// Reload A has published its keys but not its policy: key-a authenticates
	// but sees nothing.
	if code, sees := postMCPToolsList(t, s, "key-a"); code != http.StatusOK || sees {
		t.Fatalf("key-a during the publish window: status %d, sees %v; want 200 with no tools", code, sees)
	}
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		s.UpdateClients(cfgB)
	}()
	// B waits for A's publication; it cannot interleave its keys or policy.
	select {
	case <-doneB:
		t.Fatal("reload B finished while reload A was still publishing")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-doneA
	<-doneB

	// Whichever reload published last, a key the access manager accepts is
	// known to the MCP policy.
	for _, key := range []string{"key-0", "key-a", "key-b"} {
		code, sees := postMCPToolsList(t, s, key)
		if code == http.StatusOK && !sees {
			t.Fatalf("%s is accepted but the MCP policy is on another configuration", key)
		}
	}
	if code, sees := postMCPToolsList(t, s, "key-b"); code != http.StatusOK || !sees {
		t.Fatalf("key-b after both reloads: status %d, sees %v", code, sees)
	}
}

// The account linking routes of the removed built-in connectors are gone;
// their integrations are plugins now.
func TestMCPGatewayLinkingRoutesRemoved(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}}}
	s := newTestServerWithConfig(t, cfg)
	t.Cleanup(s.closeMCPGateway)
	for _, path := range []string{"/mcp-gateway.html", "/mcp-gateway/callback?state=x", "/v8/management/mcp-gateway/connectors"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer test-password")
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, rec.Code)
		}
	}
	// The status route stays: the dashboard's MCP page reads it.
	req := httptest.NewRequest(http.MethodGet, "/v8/management/mcp-gateway/status", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-password")
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v8/management/mcp-gateway/status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// The gateway status names upstreams and their errors, so neither route lets
// a browser or proxy cache it.
func TestMCPGatewayStatusNoStore(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}}}
	s := newTestServerWithConfig(t, cfg)
	t.Cleanup(s.closeMCPGateway)
	for _, path := range []string{"/v0/management/mcp-gateway/status", "/v8/management/mcp-gateway/status"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer test-password")
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s = %d, Cache-Control %q, want 200 and no-store", path, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}
}
