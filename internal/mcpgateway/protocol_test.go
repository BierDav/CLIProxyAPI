package mcpgateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// The endpoint serves only the stateless 2026-07-28 revision.
func TestGatewayRejectsLegacyDownstreamClients(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", alpha.http.URL)}})
	url := startGateway(t, g).URL

	for _, version := range []string{"2025-03-26", "2025-06-18", "2025-11-25"} {
		client := mcp.NewClient(&mcp.Implementation{Name: "legacy", Version: "test"}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, errConnect := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: url, HTTPClient: &http.Client{Transport: bearerTransport{token: "key"}},
		}, &mcp.ClientSessionOptions{ProtocolVersion: version})
		cancel()
		if errConnect == nil {
			t.Fatalf("%s client connected to a 2026-07-28-only endpoint", version)
		}
	}

	// A current client works and never gets a protocol session.
	session := connectClient(t, url, "key")
	if session.ID() != "" {
		t.Fatalf("gateway issued session id %q", session.ID())
	}
	if text, isErr := callText(t, session, "alpha__echo", map[string]any{"message": "modern"}); isErr || text != "alpha:modern" {
		t.Fatalf("alpha__echo = %q (isError %v)", text, isErr)
	}

	post := func(method string, headers map[string]string, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer key")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		resp, errDo := http.DefaultClient.Do(req)
		if errDo != nil {
			t.Fatal(errDo)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	readBody := func(resp *http.Response) string {
		raw, _ := readAll(resp)
		return raw
	}
	current := map[string]string{"MCP-Protocol-Version": ProtocolVersion}
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

	for _, tc := range []struct {
		name     string
		method   string
		headers  map[string]string
		body     string
		status   int
		contains string
	}{
		{"standalone GET stream", http.MethodGet, current, "", http.StatusMethodNotAllowed, "only POST"},
		{"session DELETE", http.MethodDelete, current, "", http.StatusMethodNotAllowed, "only POST"},
		{"session header", http.MethodPost, map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Session-Id": "abc"}, initialize, http.StatusBadRequest, "sessions are not supported"},
		{"resume header", http.MethodPost, map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Last-Event-ID": "1"}, initialize, http.StatusBadRequest, "resumable"},
		{"legacy version header", http.MethodPost, map[string]string{"MCP-Protocol-Version": "2025-06-18"}, initialize, http.StatusBadRequest, `"supported":["2026-07-28"]`},
		{"missing version header", http.MethodPost, nil, initialize, http.StatusBadRequest, "-32022"},
	} {
		resp := post(tc.method, tc.headers, tc.body)
		body := readBody(resp)
		if resp.StatusCode != tc.status || !strings.Contains(body, tc.contains) {
			t.Fatalf("%s: status %d body %s; want %d containing %q", tc.name, resp.StatusCode, body, tc.status, tc.contains)
		}
	}

	// initialize under the current header is still a legacy call.
	resp := post(http.MethodPost, map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": "initialize"}, initialize)
	if body := readBody(resp); resp.StatusCode == http.StatusOK && !strings.Contains(body, `"error"`) {
		t.Fatalf("initialize accepted: %d %s", resp.StatusCode, body)
	}
}

// legacyUpstream serves only the session-based revisions. Swapping its
// handler forgets every session, as a restarted server would.
type legacyUpstream struct {
	server  *mcp.Server
	handler atomic.Pointer[http.Handler]
	http    *httptest.Server
	calls   atomic.Int32
}

func startLegacyUpstream(t *testing.T) *legacyUpstream {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "legacy", Version: "test"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{"2025-11-25", "2025-06-18"},
	})
	up := &legacyUpstream{server: server}
	mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
		up.calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "legacy:" + args.Message}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "progress"}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		if token := req.Params.GetProgressToken(); token != nil {
			for i := 1; i <= 3; i++ {
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: float64(i), Total: 3, Message: "step"})
			}
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "sample"}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		_, errSample := req.Session.CreateMessage(ctx, &mcp.CreateMessageParams{MaxTokens: 10, Messages: []*mcp.SamplingMessage{{Role: "user", Content: &mcp.TextContent{Text: "hi"}}}})
		if errSample == nil {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sampled"}}}, nil, nil
		}
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "sampling refused: " + errSample.Error()}}}, nil, nil
	})
	up.reset()
	up.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*up.handler.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(func() { up.http.CloseClientConnections(); up.http.Close() })
	return up
}

func (u *legacyUpstream) reset() {
	var h http.Handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return u.server }, nil)
	u.handler.Store(&h)
}

// A legacy upstream is reached through its initialize handshake on one
// shared session; an expired session is re-initialized for tools/list, but a
// tools/call is never retried.
func TestGatewayLegacyUpstreamSession(t *testing.T) {
	legacy := startLegacyUpstream(t)
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, ToolCacheTTL: "1ns", Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("legacy", legacy.http.URL)}})
	session := connectClient(t, startGateway(t, g).URL, "key")
	if got := toolNames(t, session); len(got) != 3 {
		t.Fatalf("tools = %v", got)
	}
	if status := g.Status().Upstreams[0]; status.Protocol != "2025-11-25" || status.State != stateConnected {
		t.Fatalf("status = %+v, want the negotiated legacy revision", status)
	}
	if text, isErr := callText(t, session, "legacy__echo", map[string]any{"message": "one"}); isErr || text != "legacy:one" {
		t.Fatalf("legacy__echo = %q (isError %v)", text, isErr)
	}

	// The upstream forgets its sessions. A tools/call is not retried: the
	// client gets a tool error and the tool did not run.
	legacy.reset()
	before := legacy.calls.Load()
	text, isErr := callText(t, session, "legacy__echo", map[string]any{"message": "two"})
	if !isErr || !strings.Contains(text, "did not run") || legacy.calls.Load() != before {
		t.Fatalf("call on an expired session = %q (isError %v, calls %d -> %d)", text, isErr, before, legacy.calls.Load())
	}
	// The next request re-initializes.
	if text, isErr := callText(t, session, "legacy__echo", map[string]any{"message": "three"}); isErr || text != "legacy:three" {
		t.Fatalf("after re-initialize: %q (isError %v)", text, isErr)
	}

	// tools/list on an expired session is re-initialized and retried once.
	legacy.reset()
	conn := g.current().upstreams["legacy"].conn
	if errRefresh := conn.refreshTools(); errRefresh != nil {
		t.Fatalf("tools/list on an expired session was not retried: %v", errRefresh)
	}
}

// Progress of an in-flight call is relayed in that request's response stream,
// from legacy and current upstreams alike.
func TestGatewayRelaysProgress(t *testing.T) {
	legacy := startLegacyUpstream(t)
	modern := mcp.NewServer(&mcp.Implementation{Name: "modern", Version: "test"}, nil)
	mcp.AddTool(modern, &mcp.Tool{Name: "progress"}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		if token := req.Params.GetProgressToken(); token != nil {
			for i := 1; i <= 3; i++ {
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: float64(i), Total: 3})
			}
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil, nil
	})
	modernHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return modern }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(func() { modernHTTP.CloseClientConnections(); modernHTTP.Close() })

	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{
		httpUpstreamConfig("legacy", legacy.http.URL),
		httpUpstreamConfig("modern", modernHTTP.URL),
	}})
	url := startGateway(t, g).URL

	var mu sync.Mutex
	got := map[string][]float64{}
	// The client SDK hands notifications to the handler asynchronously, so
	// they may arrive after the call returns; each one signals here.
	arrived := make(chan struct{}, 16)
	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			token := req.Params.ProgressToken.(string)
			got[token] = append(got[token], req.Params.Progress)
			mu.Unlock()
			arrived <- struct{}{}
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, errConnect := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: url, HTTPClient: &http.Client{Transport: bearerTransport{token: "key"}},
	}, nil)
	if errConnect != nil {
		t.Fatal(errConnect)
	}
	defer func() { _ = session.Close() }()
	for _, upstream := range []string{"legacy", "modern"} {
		params := &mcp.CallToolParams{Name: upstream + "__progress"}
		params.SetProgressToken("token-" + upstream)
		result, errCall := session.CallTool(ctx, params)
		if errCall != nil || result.IsError {
			t.Fatalf("%s progress call: %v %+v", upstream, errCall, result)
		}
	}
	for received := 0; received < 6; received++ {
		select {
		case <-arrived:
		case <-ctx.Done():
			received = 6
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, upstream := range []string{"legacy", "modern"} {
		if values := got["token-"+upstream]; len(values) != 3 {
			t.Fatalf("progress for %s = %v, want 3 notifications under the client's token (all: %v)", upstream, values, got)
		}
	}
}

// A legacy upstream's server-to-client request (here sampling) cannot be
// relayed in 2026-07-28 and is answered with an error at once.
func TestGatewayAnswersLegacyServerRequestsWithError(t *testing.T) {
	legacy := startLegacyUpstream(t)
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("legacy", legacy.http.URL)}})
	session := connectClient(t, startGateway(t, g).URL, "key")
	start := time.Now()
	text, isErr := callText(t, session, "legacy__sample", nil)
	if !isErr || !strings.Contains(text, "sampling refused") {
		t.Fatalf("sampling call = %q (isError %v)", text, isErr)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("sampling request took %v to be refused", elapsed)
	}
}

func readAll(resp *http.Response) (string, error) {
	raw, errRead := io.ReadAll(resp.Body)
	return string(raw), errRead
}
