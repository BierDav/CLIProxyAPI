package mcpgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const stdioHelperEnv = "MCPGATEWAY_TEST_STDIO_UPSTREAM"

// TestMain lets the test binary double as a stdio upstream MCP server.
func TestMain(m *testing.M) {
	if name := os.Getenv(stdioHelperEnv); name != "" {
		server := newUpstreamMCPServer(name)
		if errRun := server.Run(context.Background(), &mcp.StdioTransport{}); errRun != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type echoArgs struct {
	Message string `json:"message"`
}

// newUpstreamMCPServer returns an upstream with tools "echo", "dotted.name"
// and "block" (which waits for cancellation).
func newUpstreamMCPServer(name string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: name, Version: "test"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "echo", Description: "echo from " + name}, func(_ context.Context, _ *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + ":" + args.Message}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "dotted.name"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + ":dotted"}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "block"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	})
	return server
}

type testUpstream struct {
	server *mcp.Server
	http   *httptest.Server
}

func startHTTPUpstream(t *testing.T, name string) *testUpstream {
	t.Helper()
	server := newUpstreamMCPServer(name)
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	up := &testUpstream{server: server, http: httpServer}
	t.Cleanup(up.stop)
	return up
}

func (u *testUpstream) stop() {
	u.http.CloseClientConnections()
	u.http.Close()
}

func httpUpstreamConfig(name, url string) config.MCPGatewayUpstream {
	return config.MCPGatewayUpstream{Name: name, URL: url}
}

// startGateway serves g over HTTP. The bearer token is used as the principal,
// standing in for the proxy's access manager.
func startGateway(t *testing.T, g *Gateway) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.ServeHTTP(w, r, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		g.Close()
	})
	return server
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(req)
}

func connectClient(t *testing.T, url, key string) *mcp.ClientSession {
	t.Helper()
	return connectClientVersion(t, url, key, "")
}

func connectClientVersion(t *testing.T, url, key, protocolVersion string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, errConnect := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   url,
		HTTPClient: &http.Client{Transport: bearerTransport{token: key}},
	}, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
	if errConnect != nil {
		t.Fatalf("connect to gateway: %v", errConnect)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, errList := session.ListTools(ctx, nil)
	if errList != nil {
		t.Fatalf("tools/list: %v", errList)
	}
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func callText(t *testing.T, session *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, errCall := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if errCall != nil {
		t.Fatalf("tools/call %s: %v", name, errCall)
	}
	var texts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	return strings.Join(texts, "\n"), result.IsError
}

// Clients that still speak the session-based protocol work against the
// stateless endpoint, which never issues an Mcp-Session-Id.
func TestGatewayServesLegacyProtocolClients(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", alpha.http.URL)}})
	url := startGateway(t, g).URL
	for _, version := range []string{"2025-03-26", "2025-06-18", "2025-11-25"} {
		session := connectClientVersion(t, url, "key", version)
		if session.ID() != "" {
			t.Fatalf("%s: gateway issued session id %q", version, session.ID())
		}
		if text, isErr := callText(t, session, "alpha__echo", map[string]any{"message": version}); isErr || text != "alpha:"+version {
			t.Fatalf("%s: alpha__echo = %q (isError %v)", version, text, isErr)
		}
	}
}

func TestGatewayNamespacesAndRoutesTools(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{
		httpUpstreamConfig("alpha", alpha.http.URL),
		httpUpstreamConfig("beta", beta.http.URL),
	}})
	session := connectClient(t, startGateway(t, g).URL, "key")

	got := toolNames(t, session)
	want := []string{"alpha__block", "alpha__dotted_name_" + shortHash("alpha", "dotted.name"), "alpha__echo", "beta__block", "beta__dotted_name_" + shortHash("beta", "dotted.name"), "beta__echo"}
	if !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	for _, upstream := range []string{"alpha", "beta"} {
		if text, isErr := callText(t, session, upstream+"__echo", map[string]any{"message": "hi"}); isErr || text != upstream+":hi" {
			t.Fatalf("%s__echo = %q (isError %v)", upstream, text, isErr)
		}
	}
	if text, isErr := callText(t, session, "beta__dotted_name_"+shortHash("beta", "dotted.name"), nil); isErr || text != "beta:dotted" {
		t.Fatalf("sanitized tool = %q (isError %v)", text, isErr)
	}
	if _, errCall := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "gamma__echo"}); errCall == nil {
		t.Fatal("call to unknown upstream succeeded")
	}
}

func TestGatewayIncludeExcludeTools(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	alphaCfg := httpUpstreamConfig("alpha", alpha.http.URL)
	alphaCfg.IncludeTools = []string{"echo"}
	betaCfg := httpUpstreamConfig("beta", beta.http.URL)
	betaCfg.ExcludeTools = []string{"block", "dotted.name"}
	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{alphaCfg, betaCfg}})
	session := connectClient(t, startGateway(t, g).URL, "key")
	if got := toolNames(t, session); !slices.Equal(got, []string{"alpha__echo", "beta__echo"}) {
		t.Fatalf("tools = %v", got)
	}
	if _, errCall := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "alpha__block"}); errCall == nil {
		t.Fatal("call to excluded tool succeeded")
	}
}

func TestGatewayKeyAllowlist(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	g := New(config.MCPGatewayConfig{
		Enabled: true,
		Upstreams: []config.MCPGatewayUpstream{
			httpUpstreamConfig("alpha", alpha.http.URL),
			httpUpstreamConfig("beta", beta.http.URL),
		},
		Keys: []config.MCPGatewayKeyAccess{
			{APIKey: "alpha-only", Upstreams: []string{"alpha"}},
			{APIKey: "nothing"},
		},
	})
	url := startGateway(t, g).URL

	restricted := connectClient(t, url, "alpha-only")
	for _, name := range toolNames(t, restricted) {
		if !strings.HasPrefix(name, "alpha__") {
			t.Fatalf("restricted key sees %q", name)
		}
	}
	if _, errCall := restricted.CallTool(context.Background(), &mcp.CallToolParams{Name: "beta__echo"}); errCall == nil {
		t.Fatal("restricted key called a forbidden upstream")
	}
	if text, _ := callText(t, restricted, "alpha__echo", map[string]any{"message": "ok"}); text != "alpha:ok" {
		t.Fatalf("alpha__echo = %q", text)
	}

	if got := toolNames(t, connectClient(t, url, "nothing")); len(got) != 0 {
		t.Fatalf("key with an empty allowlist sees %v", got)
	}
	if got := toolNames(t, connectClient(t, url, "unlisted")); len(got) != 6 {
		t.Fatalf("unlisted key sees %d tools, want 6", len(got))
	}
}

func TestGatewayRejectsMissingPrincipalAndDisabled(t *testing.T) {
	g := New(config.MCPGatewayConfig{Enabled: true})
	defer g.Close()
	recorder := httptest.NewRecorder()
	g.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")), "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}

	g.Apply(config.MCPGatewayConfig{Enabled: false})
	recorder = httptest.NewRecorder()
	g.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")), "key")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", recorder.Code)
	}
}

func TestGatewayKeepsWorkingWhenAnUpstreamIsDown(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{
		httpUpstreamConfig("alpha", alpha.http.URL),
		httpUpstreamConfig("beta", beta.http.URL),
		httpUpstreamConfig("dead", deadURL),
	}})
	session := connectClient(t, startGateway(t, g).URL, "key")

	if got := toolNames(t, session); len(got) != 6 {
		t.Fatalf("tools = %v, want the 6 tools of alpha and beta", got)
	}
	text, isErr := callText(t, session, "dead__echo", map[string]any{"message": "x"})
	if !isErr || !strings.Contains(text, `"dead"`) {
		t.Fatalf("dead upstream call = %q (isError %v), want a tool error", text, isErr)
	}

	// beta goes away after its tools were listed: the call is a tool error and
	// alpha is unaffected.
	beta.stop()
	text, isErr = callText(t, session, "beta__echo", map[string]any{"message": "x"})
	if !isErr || !strings.Contains(text, `"beta"`) {
		t.Fatalf("stopped upstream call = %q (isError %v), want a tool error", text, isErr)
	}
	if text, isErr := callText(t, session, "alpha__echo", map[string]any{"message": "still"}); isErr || text != "alpha:still" {
		t.Fatalf("alpha__echo = %q (isError %v)", text, isErr)
	}

	status := g.Status()
	states := map[string]upstreamStatus{}
	for _, s := range status.Upstreams {
		states[s.Name] = s
	}
	if states["alpha"].State != stateConnected || states["alpha"].ToolCount != 3 {
		t.Fatalf("alpha status = %+v", states["alpha"])
	}
	if states["dead"].State != stateError || states["dead"].LastError == "" {
		t.Fatalf("dead status = %+v", states["dead"])
	}
}

func TestGatewayHotReloadAddsAndRemovesUpstreams(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	alphaCfg := httpUpstreamConfig("alpha", alpha.http.URL)
	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{alphaCfg}})
	session := connectClient(t, startGateway(t, g).URL, "key")

	if got := toolNames(t, session); len(got) != 3 {
		t.Fatalf("before reload: %v", got)
	}
	alphaBefore := g.upstreams["alpha"]

	g.Apply(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{alphaCfg, httpUpstreamConfig("beta", beta.http.URL)}})
	if g.upstreams["alpha"] != alphaBefore {
		t.Fatal("unchanged upstream was replaced on reload")
	}
	if got := toolNames(t, session); len(got) != 6 {
		t.Fatalf("after adding beta: %v", got)
	}
	if text, _ := callText(t, session, "beta__echo", map[string]any{"message": "new"}); text != "beta:new" {
		t.Fatalf("beta__echo = %q", text)
	}

	g.Apply(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("beta", beta.http.URL)}})
	got := toolNames(t, session)
	if len(got) != 3 || !strings.HasPrefix(got[0], "beta__") {
		t.Fatalf("after removing alpha: %v", got)
	}
	if _, errCall := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "alpha__echo"}); errCall == nil {
		t.Fatal("removed upstream still callable")
	}
}

func TestGatewayRefreshesOnToolListChanged(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", alpha.http.URL)}})
	session := connectClient(t, startGateway(t, g).URL, "key")
	if got := toolNames(t, session); len(got) != 3 {
		t.Fatalf("tools = %v", got)
	}

	alpha.server.AddTool(&mcp.Tool{Name: "late", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "late"}}}, nil
	})
	// The notification arrives asynchronously on the upstream's event stream.
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(toolNames(t, session), "alpha__late") {
		if time.Now().After(deadline) {
			t.Fatal("tools/list_changed did not refresh the cached tool list")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestGatewayToolCacheTTL(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	g := New(config.MCPGatewayConfig{Enabled: true, ToolCacheTTL: "1m", Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", alpha.http.URL)}})
	defer g.Close()
	u := g.upstreams["alpha"]
	now := time.Unix(1_700_000_000, 0)
	u.now = func() time.Time { return now }

	ctx := context.Background()
	if _, errList := u.listTools(ctx); errList != nil {
		t.Fatal(errList)
	}
	// Remove a tool without notifying sessions, as an upstream without
	// list_changed support would.
	alpha.server.RemoveTools("block")
	u.mu.Lock()
	u.toolsStale = false
	u.mu.Unlock()

	tools, _ := u.listTools(ctx)
	if len(tools) != 3 {
		t.Fatalf("within TTL: %d tools, want cached 3", len(tools))
	}
	now = now.Add(2 * time.Minute)
	tools, _ = u.listTools(ctx)
	if len(tools) != 2 {
		t.Fatalf("after TTL: %d tools, want refreshed 2", len(tools))
	}
}

func TestGatewayToolCallTimeoutIsAToolError(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	cfg := httpUpstreamConfig("alpha", alpha.http.URL)
	cfg.Timeout = "200ms"
	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{cfg}})
	session := connectClient(t, startGateway(t, g).URL, "key")
	toolNames(t, session)
	text, isErr := callText(t, session, "alpha__block", nil)
	if !isErr || !strings.Contains(text, "deadline") {
		t.Fatalf("blocked call = %q (isError %v), want a timeout tool error", text, isErr)
	}
}

func TestGatewayStdioUpstream(t *testing.T) {
	executable, errExe := os.Executable()
	if errExe != nil {
		t.Skipf("no test executable: %v", errExe)
	}
	g := New(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name:      "local",
		Transport: "stdio",
		Command:   executable,
		Args:      []string{"-test.run=^$"},
		Env:       map[string]string{stdioHelperEnv: "local"},
	}}})
	session := connectClient(t, startGateway(t, g).URL, "key")
	if got := toolNames(t, session); !slices.Contains(got, "local__echo") {
		t.Fatalf("tools = %v", got)
	}
	if text, isErr := callText(t, session, "local__echo", map[string]any{"message": "pipe"}); isErr || text != "local:pipe" {
		t.Fatalf("local__echo = %q (isError %v)", text, isErr)
	}
}
