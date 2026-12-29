package mcpgateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	stdioHelperEnv = "MCPGATEWAY_TEST_STDIO_UPSTREAM"
	stdioFreezeEnv = "MCPGATEWAY_TEST_STDIO_FREEZE"
	stdioHangEnv   = "MCPGATEWAY_TEST_STDIO_HANG_PIDFILE"
)

type freezableReader struct {
	frozen *atomic.Bool
	r      io.ReadCloser
}

func (f *freezableReader) Read(p []byte) (int, error) {
	if f.frozen.Load() {
		// A sleep, not select{}: the runtime would report a deadlock and exit.
		time.Sleep(time.Hour)
	}
	return f.r.Read(p)
}

func (f *freezableReader) Close() error { return f.r.Close() }

// TestMain lets the test binary double as a stdio upstream MCP server.
func TestMain(m *testing.M) {
	if pidFile := os.Getenv(stdioHangEnv); pidFile != "" {
		// A child that ignores SIGTERM and never answers initialize.
		signal.Ignore(syscall.SIGTERM)
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	if name := os.Getenv(stdioHelperEnv); name != "" {
		server := newUpstreamMCPServer(name)
		mcp.AddTool(server, &mcp.Tool{Name: "pid"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strconv.Itoa(os.Getpid())}}}, nil, nil
		})
		var transport mcp.Transport = &mcp.StdioTransport{}
		if os.Getenv(stdioFreezeEnv) != "" {
			// "freeze" makes the process stop reading stdin for good, like a
			// wedged stdio server.
			var frozen atomic.Bool
			mcp.AddTool(server, &mcp.Tool{Name: "freeze"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
				frozen.Store(true)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "frozen"}}}, nil, nil
			})
			transport = &mcp.IOTransport{Reader: &freezableReader{frozen: &frozen, r: os.Stdin}, Writer: os.Stdout}
		}
		if errRun := server.Run(context.Background(), transport); errRun != nil {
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

// newTestGateway builds a gateway with a short connect timeout.
func newTestGateway(cfg config.MCPGatewayConfig) *Gateway {
	return newGateway(cfg, nil, 5*time.Second)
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
		g.ServeHTTP(w, r, Principal{Key: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")})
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
	if result.CacheScope != "private" {
		t.Fatalf("tools/list cacheScope = %q, want %q", result.CacheScope, "private")
	}
	// The gateway's own upload tool is covered in uploads_test.go.
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		if tool.Name != uploadToolName {
			names = append(names, tool.Name)
		}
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

func TestGatewayNamespacesAndRoutesTools(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{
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
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{alphaCfg, betaCfg}})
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
	g := newTestGateway(config.MCPGatewayConfig{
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
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true})
	defer g.Close()
	recorder := httptest.NewRecorder()
	g.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")), Principal{})
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}

	g.Apply(config.MCPGatewayConfig{Enabled: false}, nil)
	recorder = httptest.NewRecorder()
	g.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")), Principal{Key: "key"})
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

	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{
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
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{alphaCfg}})
	session := connectClient(t, startGateway(t, g).URL, "key")

	if got := toolNames(t, session); len(got) != 3 {
		t.Fatalf("before reload: %v", got)
	}
	alphaBefore := g.gen.upstreams["alpha"].conn

	g.Apply(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{alphaCfg, httpUpstreamConfig("beta", beta.http.URL)}}, nil)
	if g.gen.upstreams["alpha"].conn != alphaBefore {
		t.Fatal("unchanged upstream was replaced on reload")
	}
	if got := toolNames(t, session); len(got) != 6 {
		t.Fatalf("after adding beta: %v", got)
	}
	if text, _ := callText(t, session, "beta__echo", map[string]any{"message": "new"}); text != "beta:new" {
		t.Fatalf("beta__echo = %q", text)
	}

	g.Apply(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("beta", beta.http.URL)}}, nil)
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
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", alpha.http.URL)}})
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
	var lists atomic.Int32
	counting := httptest.NewServer(countToolsList(&lists, alpha.http.Config.Handler, nil))
	t.Cleanup(func() { counting.CloseClientConnections(); counting.Close() })
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, ToolCacheTTL: "1m", Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", counting.URL)}})
	defer g.Close()
	u := g.gen.upstreams["alpha"].conn
	var clock atomic.Int64
	clock.Store(time.Unix(1_700_000_000, 0).UnixNano())
	u.now = func() time.Time { return time.Unix(0, clock.Load()) }

	ctx := context.Background()
	if tools := u.listTools(ctx, time.Minute); len(tools) != 3 {
		t.Fatalf("first discovery: %d tools", len(tools))
	}
	if tools := u.listTools(ctx, time.Minute); len(tools) != 3 || lists.Load() != 1 {
		t.Fatalf("within TTL: %d tools, %d upstream lists; want cached", len(tools), lists.Load())
	}
	clock.Add(int64(2 * time.Minute))
	if tools := u.listTools(ctx, time.Minute); len(tools) != 3 {
		t.Fatalf("after TTL the cached list is served at once, got %d tools", len(tools))
	}
	waitFor(t, "background refresh after TTL", func() bool { return lists.Load() == 2 })
}

// countToolsList counts tools/list requests and, while hang is set, holds them
// until the client gives up.
func countToolsList(count *atomic.Int32, next http.Handler, hang *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"tools/list"`)) {
				count.Add(1)
				if hang != nil && hang.Load() {
					<-r.Context().Done()
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGatewayToolCallTimeoutIsAToolError(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	cfg := httpUpstreamConfig("alpha", alpha.http.URL)
	cfg.Timeout = "200ms"
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{cfg}})
	session := connectClient(t, startGateway(t, g).URL, "key")
	toolNames(t, session)
	text, isErr := callText(t, session, "alpha__block", nil)
	if !isErr || !strings.Contains(text, "did not answer in time") {
		t.Fatalf("blocked call = %q (isError %v), want a timeout tool error", text, isErr)
	}
}

func TestGatewayStdioUpstream(t *testing.T) {
	executable, errExe := os.Executable()
	if errExe != nil {
		t.Skipf("no test executable: %v", errExe)
	}
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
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

func TestDeferredDiscoveryAndCalls(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	cfg := httpUpstreamConfig("alpha", alpha.http.URL)
	cfg.IncludeTools = []string{"echo"}
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{cfg, httpUpstreamConfig("beta", beta.http.URL)}, Keys: []config.MCPGatewayKeyAccess{{APIKey: "one", Upstreams: []string{"alpha"}}, {APIKey: "none"}}})
	url := startGateway(t, g).URL + "?tools=deferred"
	session := connectClient(t, url, "one")
	if got := toolNames(t, session); !slices.Equal(got, []string{invokeName, discoverName}) {
		t.Fatal(got)
	}
	if got := toolNames(t, connectClient(t, url, "none")); len(got) != 0 {
		t.Fatal(got)
	}
	if text, _ := callText(t, session, discoverName, map[string]any{}); text != "alpha" {
		t.Fatal(text)
	}
	if text, _ := callText(t, session, discoverName, map[string]any{"service": "alpha"}); text != "alpha__echo" {
		t.Fatal(text)
	}
	if text, _ := callText(t, session, discoverName, map[string]any{"name": "alpha__echo"}); !strings.Contains(text, "inputSchema") {
		t.Fatal(text)
	}
	args := map[string]any{"name": "alpha__echo", "arguments": map[string]string{"message": "ok"}}
	if text, _ := callText(t, session, invokeName, args); text != "alpha:ok" {
		t.Fatal(text)
	}
	for _, name := range []string{"beta__echo", "alpha__block", invokeName} {
		args["name"] = name
		for _, method := range []string{discoverName, invokeName} {
			if _, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: method, Arguments: args}); err == nil {
				t.Fatalf("%s allowed %s", method, name)
			}
		}
	}
}
