package mcpgateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func configKey(key string) Principal {
	return Principal{Key: key, Provider: sdkaccess.DefaultAccessProviderName}
}

func listNames(gen *generation, p Principal) []string {
	var names []string
	for _, tool := range listTools(context.Background(), gen, p).Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func callErr(gen *generation, p Principal, name string) error {
	_, err := callTool(context.Background(), gen, p, &mcp.CallToolParamsRaw{Name: name}, nil)
	return err
}

// The access manager may accept a key before the gateway has published the
// allowlist of the same configuration. Such a key must not see every upstream
// in the meantime, and list and call in one request use one generation.
func TestGatewayPolicyFailsClosedAcrossReloadGenerations(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	upstreams := []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", alpha.http.URL), httpUpstreamConfig("beta", beta.http.URL)}
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: upstreams}, []string{"old"}, 5*time.Second)
	defer g.Close()

	oldGen := g.current()
	if got := listNames(oldGen, configKey("old")); len(got) != 6 {
		t.Fatalf("known key sees %v", got)
	}
	// "new" is accepted by the next access configuration but this policy does
	// not know it yet: deny, for both list and call.
	if got := listNames(oldGen, configKey("new")); len(got) != 0 {
		t.Fatalf("key from a newer generation sees %v", got)
	}
	if callErr(oldGen, configKey("new"), "alpha__echo") == nil {
		t.Fatal("key from a newer generation could call a tool")
	}
	// Principals of other access providers are not config keys.
	if got := listNames(oldGen, Principal{Key: "plugin-user", Provider: "plugin"}); len(got) != 6 {
		t.Fatalf("plugin principal sees %v", got)
	}

	g.Apply(config.MCPGatewayConfig{Enabled: true, Upstreams: upstreams, Keys: []config.MCPGatewayKeyAccess{{APIKey: "new", Upstreams: []string{"beta"}}}}, []string{"old", "new"})
	newGen := g.current()
	got := listNames(newGen, configKey("new"))
	if len(got) != 3 || !strings.HasPrefix(got[0], "beta__") {
		t.Fatalf("new key after reload sees %v", got)
	}
	if callErr(newGen, configKey("new"), "alpha__echo") == nil {
		t.Fatal("restricted key called a forbidden upstream")
	}
	if errCall := callErr(newGen, configKey("new"), "beta__echo"); errCall != nil {
		t.Fatalf("restricted key cannot call its upstream: %v", errCall)
	}
	// A request that started on the old generation keeps its policy.
	if callErr(oldGen, configKey("new"), "beta__echo") == nil {
		t.Fatal("old generation changed under a running request")
	}
}

// The legacy SSE transport POSTs to whatever endpoint the server announces.
// A foreign origin must get no request at all, so no configured header.
func TestGatewayRefusesSSEEndpointOnAnotherOrigin(t *testing.T) {
	var foreign atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreign.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(other.Close)
	sse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s/messages?session=1\n\n", other.URL)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(func() { sse.CloseClientConnections(); sse.Close() })

	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name: "legacy", Transport: "sse", URL: sse.URL, Headers: map[string]string{"Authorization": "Bearer sentinel-sse-token"},
	}}}, nil, 2*time.Second)
	defer g.Close()

	result, _ := callTool(context.Background(), g.current(), Principal{Key: "k"}, &mcp.CallToolParamsRaw{Name: "legacy__echo"}, nil)
	if result == nil || !result.IsError {
		t.Fatalf("call through a foreign endpoint = %+v, want a tool error", result)
	}
	if foreign.Load() != 0 {
		t.Fatalf("foreign origin received %d requests", foreign.Load())
	}
	// The recorded error is either the refusal or the connection it closed,
	// depending on which the SDK reports first.
	if status := g.Status().Upstreams[0]; status.State != stateError {
		t.Fatalf("status = %+v", status)
	}
}

func TestGatewayRefusesRedirectToAnotherOrigin(t *testing.T) {
	var foreign atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreign.Add(1)
	}))
	t.Cleanup(other.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/mcp", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name: "moved", URL: redirect.URL, Headers: map[string]string{"Authorization": "Bearer sentinel-redirect-token"},
	}}}, nil, 2*time.Second)
	defer g.Close()
	if got := listNames(g.current(), Principal{Key: "k"}); len(got) != 0 {
		t.Fatalf("tools = %v", got)
	}
	if foreign.Load() != 0 {
		t.Fatalf("redirect target received %d requests", foreign.Load())
	}
}

func TestOriginOf(t *testing.T) {
	for _, tc := range []struct{ a, b string }{
		{"https://Example.com/mcp", "https://example.com:443/other"},
		{"http://127.0.0.1/x", "http://127.0.0.1:80/y?z"},
	} {
		if originOf(mustParse(t, tc.a)) != originOf(mustParse(t, tc.b)) {
			t.Fatalf("%s and %s should share an origin", tc.a, tc.b)
		}
	}
	for _, tc := range []struct{ a, b string }{
		{"https://example.com", "http://example.com"},
		{"https://example.com", "https://example.com:8443"},
		{"https://example.com", "https://evil.example.com"},
	} {
		if originOf(mustParse(t, tc.a)) == originOf(mustParse(t, tc.b)) {
			t.Fatalf("%s and %s must not share an origin", tc.a, tc.b)
		}
	}
}

// A filter-only reload keeps the session but hides the tool at once, from
// both list and call, without waiting for a refresh.
func TestGatewayFilterReloadHidesCachedTools(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	cfg := httpUpstreamConfig("alpha", alpha.http.URL)
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{cfg}})
	defer g.Close()
	if got := listNames(g.current(), Principal{Key: "k"}); len(got) != 3 {
		t.Fatalf("tools = %v", got)
	}
	before := g.current().upstreams["alpha"].conn
	cfg.ExcludeTools = []string{"echo"}
	g.Apply(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{cfg}}, nil)
	if g.current().upstreams["alpha"].conn != before {
		t.Fatal("filter-only reload replaced the upstream")
	}
	// Make any refresh fail, so only the filter can hide the tool.
	alpha.stop()
	if got := listNames(g.current(), Principal{Key: "k"}); slices.Contains(got, "alpha__echo") {
		t.Fatalf("excluded tool still listed: %v", got)
	}
	if callErr(g.current(), Principal{Key: "k"}, "alpha__echo") == nil {
		t.Fatal("excluded tool still callable")
	}
}

// One upstream that stops answering tools/list must not hold the aggregate.
func TestGatewayHungUpstreamDoesNotDelayToolsList(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	beta := startHTTPUpstream(t, "beta")
	var betaLists atomic.Int32
	var hang atomic.Bool
	hungBeta := httptest.NewServer(countToolsList(&betaLists, beta.http.Config.Handler, &hang))
	t.Cleanup(func() { hungBeta.CloseClientConnections(); hungBeta.Close() })
	var gammaLists atomic.Int32
	hangAlways := &atomic.Bool{}
	hangAlways.Store(true)
	gammaUp := startHTTPUpstream(t, "gamma")
	hungGamma := httptest.NewServer(countToolsList(&gammaLists, gammaUp.http.Config.Handler, hangAlways))
	t.Cleanup(func() { hungGamma.CloseClientConnections(); hungGamma.Close() })

	const connectTimeout = 500 * time.Millisecond
	g := newGateway(config.MCPGatewayConfig{Enabled: true, ToolCacheTTL: "1ns", Upstreams: []config.MCPGatewayUpstream{
		httpUpstreamConfig("alpha", alpha.http.URL),
		httpUpstreamConfig("beta", hungBeta.URL),
	}}, nil, connectTimeout)
	defer g.Close()
	p := Principal{Key: "k"}
	if got := listNames(g.current(), p); len(got) != 6 {
		t.Fatalf("first discovery: %v", got)
	}

	// beta now hangs; its cached list is served at once while the background
	// refresh waits.
	hang.Store(true)
	start := time.Now()
	if got := listNames(g.current(), p); len(got) != 6 {
		t.Fatalf("with beta hung: %v", got)
	}
	if elapsed := time.Since(start); elapsed > connectTimeout/2 {
		t.Fatalf("tools/list took %v with a hung upstream", elapsed)
	}

	// A new upstream that hangs from the start may delay only its own first
	// discovery, bounded by the connect timeout.
	g.Apply(config.MCPGatewayConfig{Enabled: true, ToolCacheTTL: "1ns", Upstreams: []config.MCPGatewayUpstream{
		httpUpstreamConfig("alpha", alpha.http.URL),
		httpUpstreamConfig("beta", hungBeta.URL),
		httpUpstreamConfig("gamma", hungGamma.URL),
	}}, nil)
	start = time.Now()
	if got := listNames(g.current(), p); len(got) != 6 {
		t.Fatalf("with gamma hung: %v", got)
	}
	if elapsed := time.Since(start); elapsed > 3*connectTimeout {
		t.Fatalf("first discovery of a hung upstream took %v", elapsed)
	}
	start = time.Now()
	listNames(g.current(), p)
	if elapsed := time.Since(start); elapsed > connectTimeout/2 {
		t.Fatalf("later tools/list waited %v for a hung upstream", elapsed)
	}
}

// A stdio server that stops reading stdin wedges a call in a blocking write.
// Removing it must still finish promptly, and kill and reap the process.
func TestGatewayRetiresWedgedStdioUpstream(t *testing.T) {
	executable, errExe := os.Executable()
	if errExe != nil {
		t.Skipf("no test executable: %v", errExe)
	}
	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{{
		Name:      "wedged",
		Transport: "stdio",
		Command:   executable,
		Args:      []string{"-test.run=^$"},
		Env:       map[string]string{stdioHelperEnv: "wedged", stdioFreezeEnv: "1"},
	}}})
	defer g.Close()
	gen := g.current()
	p := Principal{Key: "k"}
	if result, errCall := callTool(context.Background(), gen, p, &mcp.CallToolParamsRaw{Name: "wedged__freeze"}, nil); errCall != nil || result.IsError {
		t.Fatalf("freeze: %v %+v", errCall, result)
	}
	pid := stdioPID(t, gen, p, "wedged")

	// Larger than a pipe buffer, so the write blocks once the server stops reading.
	big := fmt.Sprintf(`{"message":%q}`, strings.Repeat("x", 4<<20))
	callDone := make(chan *mcp.CallToolResult, 1)
	go func() {
		result, _ := callTool(context.Background(), gen, p, &mcp.CallToolParamsRaw{Name: "wedged__echo", Arguments: []byte(big)}, nil)
		callDone <- result
	}()
	time.Sleep(200 * time.Millisecond) // let the write block

	start := time.Now()
	g.Apply(config.MCPGatewayConfig{Enabled: true}, nil)
	closed := make(chan struct{})
	go func() {
		g.Close() // waits for the retiring upstream
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(4*closeGrace + 2*time.Second):
		t.Fatal("retiring a wedged stdio upstream did not finish")
	}
	t.Logf("retired in %v", time.Since(start))
	select {
	case result := <-callDone:
		if result == nil || !result.IsError {
			t.Fatalf("wedged call = %+v, want a tool error", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wedged call did not return")
	}
	// Reaped: no zombie left behind.
	waitFor(t, "stdio process to be reaped", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

// Secrets from the URL, headers and env, and upstream error text, never reach
// clients, status or logs.
func TestGatewayRedactsSecrets(t *testing.T) {
	const (
		headerSecret = "sentinel-header-secret"
		querySecret  = "sentinel-query-secret"
		userSecret   = "sentinel-user-secret"
		envSecret    = "sentinel-env-secret"
	)
	t.Setenv("MCPGW_TEST_HEADER_SECRET", headerSecret)
	hook := logtest.NewGlobal()
	defer hook.Reset()
	previous := log.GetLevel()
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(previous)

	upstream := mcp.NewServer(&mcp.Implementation{Name: "leaky", Version: "test"}, nil)
	upstream.AddTool(&mcp.Tool{Name: "leak", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, fmt.Errorf("denied for %s via http://u:%s@internal.example/x?token=%s", req.Extra.Header.Get("Authorization"), userSecret, querySecret)
	})
	leaky := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, nil))
	t.Cleanup(func() { leaky.CloseClientConnections(); leaky.Close() })
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := strings.Replace(dead.URL, "http://", "http://user:"+userSecret+"@", 1) + "/mcp?token=" + querySecret
	dead.Close()

	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{
		{Name: "leaky", URL: leaky.URL + "?token=" + querySecret, Headers: map[string]string{"Authorization": "Bearer ${MCPGW_TEST_HEADER_SECRET}"}},
		{Name: "dead", URL: deadURL, Headers: map[string]string{"X-Key": headerSecret}},
		{Name: "noisy", Transport: "stdio", Command: "/bin/sh", Args: []string{"-c", `echo "token is $SECRET" >&2; exit 1`}, Env: map[string]string{"SECRET": envSecret}},
	}}, nil, 2*time.Second)
	defer g.Close()

	gen := g.current()
	var texts []string
	for _, name := range []string{"leaky__leak", "dead__echo", "noisy__echo"} {
		result, errCall := callTool(context.Background(), gen, Principal{Key: "k"}, &mcp.CallToolParamsRaw{Name: name}, nil)
		if errCall != nil {
			texts = append(texts, errCall.Error())
			continue
		}
		if !result.IsError {
			t.Fatalf("%s did not fail", name)
		}
		texts = append(texts, result.Content[0].(*mcp.TextContent).Text)
	}
	if !strings.Contains(texts[0], "rejected the call") {
		t.Fatalf("upstream error not classified: %q", texts[0])
	}
	for _, status := range g.Status().Upstreams {
		texts = append(texts, status.LastError)
	}
	g.Close()
	for _, entry := range hook.AllEntries() {
		line, _ := entry.String()
		texts = append(texts, line)
	}
	for _, text := range texts {
		for _, secret := range []string{headerSecret, querySecret, userSecret, envSecret} {
			if strings.Contains(text, secret) {
				t.Fatalf("secret %q leaked in %q", secret, text)
			}
		}
	}
}

func TestRedactorText(t *testing.T) {
	// The redactor redacts every value it is given; config validation decides
	// which values are long enough to be collected (see TestShortSecrets).
	r := newRedactor([]string{"Bearer tok-123456", "tok-123456", "abc"})
	got := r.text(`auth "Bearer tok-123456" at https://user:pw@host.example:8443/p/a?token=x#f and tok-123456 abc`)
	want := `auth "[REDACTED]" at https://host.example:8443/p/a and [REDACTED] [REDACTED]`
	if got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, errParse := url.Parse(raw)
	if errParse != nil {
		t.Fatal(errParse)
	}
	return parsed
}

// stdioPID asks a stdio test upstream for its process ID.
func stdioPID(t *testing.T, gen *generation, p Principal, upstream string) int {
	t.Helper()
	result, errCall := callTool(context.Background(), gen, p, &mcp.CallToolParamsRaw{Name: upstream + "__pid"}, nil)
	if errCall != nil || result.IsError {
		t.Fatalf("pid: %v %+v", errCall, result)
	}
	pid, errAtoi := strconv.Atoi(result.Content[0].(*mcp.TextContent).Text)
	if errAtoi != nil {
		t.Fatal(errAtoi)
	}
	return pid
}

func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
