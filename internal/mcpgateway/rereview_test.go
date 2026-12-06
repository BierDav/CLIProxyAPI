package mcpgateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// A stdio child that ignores SIGTERM and never finishes initialize must still
// be killed and reaped before Close returns, whether it is removed by a
// reload or by shutdown.
func TestGatewayReapsStdioChildStuckInInitialize(t *testing.T) {
	executable, errExe := os.Executable()
	if errExe != nil {
		t.Skipf("no test executable: %v", errExe)
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name:      "stuck",
		Transport: "stdio",
		Command:   executable,
		Args:      []string{"-test.run=^$"},
		Env:       map[string]string{stdioHangEnv: pidFile},
	}}}, nil, time.Minute) // the handshake alone would wait a minute
	defer g.Close()

	listed := make(chan []string, 1)
	go func() { listed <- listNames(g.current(), Principal{Key: "k"}) }()
	var pid int
	waitFor(t, "stdio child to start", func() bool {
		raw, errRead := os.ReadFile(pidFile)
		if errRead != nil {
			return false
		}
		pid, _ = strconv.Atoi(string(raw))
		return pid > 0
	})

	start := time.Now()
	g.Apply(config.MCPGatewayConfig{Enabled: true}, nil) // retire it during initialize
	closed := make(chan struct{})
	go func() {
		g.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3*closeGrace + time.Second):
		t.Fatal("Close did not return while a stdio child was stuck in initialize")
	}
	if !processGone(pid) {
		t.Fatalf("stdio child %d still exists (alive or unreaped) after Close returned in %v", pid, time.Since(start))
	}
	select {
	case got := <-listed:
		if len(got) != 0 {
			t.Fatalf("tools from a stuck upstream: %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tools/list waiting on the stuck upstream did not return")
	}
}

// Filters belong to a configuration generation: a request on the old
// generation keeps the old filters while a newer one applies, and an
// include-only reload exposes exactly the included tools.
func TestGatewayFiltersArePerGeneration(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	cfg := httpUpstreamConfig("alpha", alpha.http.URL)
	cfg.ExcludeTools = []string{"echo"}
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{cfg}})
	defer g.Close()
	p := Principal{Key: "k"}
	oldGen := g.current()
	if got := listNames(oldGen, p); slices.Contains(got, "alpha__echo") || !slices.Contains(got, "alpha__block") {
		t.Fatalf("old generation tools = %v", got)
	}
	// alpha__block waits for cancellation, so it is listed but never called.

	cfg.ExcludeTools = nil
	cfg.IncludeTools = []string{"echo"}
	g.Apply(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{cfg}}, nil)
	newGen := g.current()
	if newGen.upstreams["alpha"].conn != oldGen.upstreams["alpha"].conn {
		t.Fatal("filter-only reload replaced the connection")
	}
	if got := listNames(newGen, p); !slices.Equal(got, []string{"alpha__echo"}) {
		t.Fatalf("include-only generation tools = %v", got)
	}
	if callErr(newGen, p, "alpha__block") == nil {
		t.Fatal("include-only generation could call an excluded tool")
	}
	// The old generation is unchanged by the reload.
	if got := listNames(oldGen, p); slices.Contains(got, "alpha__echo") || !slices.Contains(got, "alpha__block") {
		t.Fatalf("old generation changed after reload: %v", got)
	}
	if callErr(oldGen, p, "alpha__echo") == nil {
		t.Fatal("old generation could call a tool it excluded")
	}
	dotted := "alpha__dotted_name_" + shortHash("alpha", "dotted.name")
	if errCall := callErr(oldGen, p, dotted); errCall != nil {
		t.Fatalf("old generation call to a tool it exposes: %v", errCall)
	}
}

// A first discovery whose stdio write is stuck behind a wedged call must not
// hold tools/list past the bound, and the wedged child is killed so the
// blocked I/O ends.
func TestGatewayBoundsBlockedStdioDiscovery(t *testing.T) {
	executable, errExe := os.Executable()
	if errExe != nil {
		t.Skipf("no test executable: %v", errExe)
	}
	const connectTimeout = 500 * time.Millisecond
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name:      "wedged",
		Transport: "stdio",
		Command:   executable,
		Args:      []string{"-test.run=^$"},
		Env:       map[string]string{stdioHelperEnv: "wedged", stdioFreezeEnv: "1"},
	}}}, nil, connectTimeout)
	defer g.Close()
	gen := g.current()
	p := Principal{Key: "k"}
	pid := stdioPID(t, gen, p, "wedged")
	if result, errCall := callTool(context.Background(), gen, p, &mcp.CallToolParamsRaw{Name: "wedged__freeze"}, nil); errCall != nil || result.IsError {
		t.Fatalf("freeze: %v %+v", errCall, result)
	}
	big := fmt.Sprintf(`{"message":%q}`, strings.Repeat("x", 4<<20))
	callDone := make(chan *mcp.CallToolResult, 1)
	go func() {
		result, _ := callTool(context.Background(), gen, p, &mcp.CallToolParamsRaw{Name: "wedged__echo", Arguments: []byte(big)}, nil)
		callDone <- result
	}()
	time.Sleep(200 * time.Millisecond) // let the write block and hold the write lock

	// Force a first discovery while the write lock is held.
	conn := gen.upstreams["wedged"].conn
	conn.mu.Lock()
	conn.discovered = false
	conn.toolsStale = true
	conn.mu.Unlock()
	start := time.Now()
	listNames(gen, p)
	if elapsed := time.Since(start); elapsed > connectTimeout+closeGrace+time.Second {
		t.Fatalf("blocked first discovery held tools/list for %v", elapsed)
	}
	select {
	case result := <-callDone:
		if result == nil || !result.IsError {
			t.Fatalf("wedged call = %+v, want a tool error", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wedged call was not released")
	}
	waitFor(t, "wedged child to be reaped", func() bool { return processGone(pid) })
}

// Background refreshes take at most maxBackgroundRefreshes slots, and a slot
// held by an upstream that never answers is released by the deadline.
func TestGatewayBackgroundRefreshSlots(t *testing.T) {
	const upstreamCount = 6
	const connectTimeout = 500 * time.Millisecond
	var hang atomic.Bool
	var inFlight, maxInFlight atomic.Int32
	var upstreams []config.MCPGatewayUpstream
	for i := range upstreamCount {
		name := fmt.Sprintf("u%d", i)
		up := startHTTPUpstream(t, name)
		var lists atomic.Int32
		counted := countToolsList(&lists, up.http.Config.Handler, nil)
		hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hang.Load() && r.Method == http.MethodPost && isToolsList(r) {
				current := inFlight.Add(1)
				for {
					seen := maxInFlight.Load()
					if current <= seen || maxInFlight.CompareAndSwap(seen, current) {
						break
					}
				}
				<-r.Context().Done()
				inFlight.Add(-1)
				return
			}
			counted.ServeHTTP(w, r)
		}))
		t.Cleanup(func() { hung.CloseClientConnections(); hung.Close() })
		upstreams = append(upstreams, httpUpstreamConfig(name, hung.URL))
	}
	g := newGateway(config.MCPGatewayConfig{Enabled: true, ToolCacheTTL: "1ns", Upstreams: upstreams}, nil, connectTimeout)
	defer g.Close()
	p := Principal{Key: "k"}
	if got := listNames(g.current(), p); len(got) != 3*upstreamCount {
		t.Fatalf("first discovery: %d tools", len(got))
	}

	hang.Store(true)
	start := time.Now()
	if got := listNames(g.current(), p); len(got) != 3*upstreamCount {
		t.Fatalf("cached tools while refreshes hang: %d", len(got))
	}
	if elapsed := time.Since(start); elapsed > connectTimeout/2 {
		t.Fatalf("tools/list waited %v for background refreshes", elapsed)
	}
	waitFor(t, "background refreshes to fill the slots", func() bool { return inFlight.Load() == maxBackgroundRefreshes })
	time.Sleep(100 * time.Millisecond)
	if got := maxInFlight.Load(); got > maxBackgroundRefreshes {
		t.Fatalf("%d refreshes ran at once, limit %d", got, maxBackgroundRefreshes)
	}
	// The hung refreshes hit their deadline and give their slots back.
	hang.Store(false)
	waitFor(t, "refresh slots to be released", func() bool { return len(g.refreshSem) == 0 && inFlight.Load() == 0 })
}

func isToolsList(r *http.Request) bool {
	body, errRead := readAndRestoreBody(r)
	return errRead == nil && strings.Contains(string(body), `"tools/list"`)
}

// Upstream error results are redacted too, text and structured content alike.
func TestGatewayRedactsUpstreamErrorResults(t *testing.T) {
	const secret = "sentinel-error-result-secret"
	upstream := mcp.NewServer(&mcp.Implementation{Name: "echoing", Version: "test"}, nil)
	upstream.AddTool(&mcp.Tool{Name: "fail", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		auth := req.Extra.Header.Get("Authorization")
		return &mcp.CallToolResult{
			IsError:           true,
			Content:           []mcp.Content{&mcp.TextContent{Text: "rejected credentials " + auth}},
			StructuredContent: map[string]any{"sent": auth, "nested": []any{auth}},
		}, nil
	})
	server := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil))
	t.Cleanup(func() { server.CloseClientConnections(); server.Close() })
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name: "echoing", URL: server.URL, Headers: map[string]string{"Authorization": "Bearer " + secret},
	}}})
	defer g.Close()
	result, errCall := callTool(context.Background(), g.current(), Principal{Key: "k"}, &mcp.CallToolParamsRaw{Name: "echoing__fail"}, nil)
	if errCall != nil || !result.IsError {
		t.Fatalf("fail: %v %+v", errCall, result)
	}
	raw, errMarshal := json.Marshal(result)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("secret leaked in error result: %s", raw)
	}
	if !strings.Contains(string(raw), "rejected credentials") || !strings.Contains(string(raw), "nested") {
		t.Fatalf("error result lost its content: %s", raw)
	}
}

// Header credentials too short to redact are refused at validation; short
// env values are flags, not secrets, and do not mangle output.
func TestShortSecrets(t *testing.T) {
	for _, headers := range []map[string]string{
		{"X-Api-Key": "abc"},
		{"Authorization": "Bearer ab"},
	} {
		if _, errSpec := normalizeUpstream(config.MCPGatewayUpstream{Name: "short", URL: "https://example.com", Headers: headers}); errSpec == nil {
			t.Fatalf("short header credential %v accepted", headers)
		}
	}
	spec, errSpec := normalizeUpstream(config.MCPGatewayUpstream{Name: "flags", Transport: "stdio", Command: "server", Env: map[string]string{"DEBUG": "1", "TOKEN": "long-enough"}})
	if errSpec != nil {
		t.Fatal(errSpec)
	}
	r := newRedactor(spec.secrets)
	if got := r.text("debug 1 with long-enough"); got != "debug 1 with [REDACTED]" {
		t.Fatalf("text = %q", got)
	}
}

// A same-origin legacy SSE exchange works and carries the configured headers
// on every request: the event stream and the posted messages.
func TestGatewaySameOriginSSECarriesHeaders(t *testing.T) {
	const header = "Bearer sse-header-value"
	upstream := newUpstreamMCPServer("legacy")
	var mu sync.Mutex
	var seen []string
	sseHandler := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return upstream }, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		sseHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { server.CloseClientConnections(); server.Close() })
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name: "legacy", Transport: "sse", URL: server.URL, Headers: map[string]string{"Authorization": header},
	}}})
	defer g.Close()
	result, errCall := callTool(context.Background(), g.current(), Principal{Key: "k"}, &mcp.CallToolParamsRaw{Name: "legacy__echo", Arguments: []byte(`{"message":"over sse"}`)}, nil)
	if errCall != nil || result.IsError || result.Content[0].(*mcp.TextContent).Text != "legacy:over sse" {
		t.Fatalf("legacy__echo: %v %+v", errCall, result)
	}
	mu.Lock()
	defer mu.Unlock()
	var gets, posts int
	for _, entry := range seen {
		method, auth, _ := strings.Cut(entry, " ")
		if auth != header {
			t.Fatalf("request without the configured header: %q", entry)
		}
		switch method {
		case http.MethodGet:
			gets++
		case http.MethodPost:
			posts++
		}
	}
	if gets == 0 || posts == 0 {
		t.Fatalf("requests = %v, want the event stream and posted messages", seen)
	}
}

func readAndRestoreBody(r *http.Request) ([]byte, error) {
	body, errRead := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, errRead
}
