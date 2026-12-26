package mcpgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// A downstream client that gives up on a tool call closes its request stream,
// which the 2026-07-28 transport defines as cancelling the request. The
// gateway must pass that on, so the upstream call stops too.
func TestGatewayCancelsUpstreamCallWhenClientCancels(t *testing.T) {
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	// Without cancellation the call would block the gateway's shutdown; let
	// the tool return so a failing run ends instead of hanging.
	release := make(chan struct{})
	server := mcp.NewServer(&mcp.Implementation{Name: "slow", Version: "test"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "wait"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			cancelled <- struct{}{}
			return nil, nil, ctx.Err()
		case <-release:
			return &mcp.CallToolResult{}, nil, nil
		}
	})
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(func() {
		upstream.CloseClientConnections()
		upstream.Close()
	})

	g := newTestGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{
		httpUpstreamConfig("slow", upstream.URL),
	}})
	session := connectClient(t, startGateway(t, g).URL, "key")

	ctx, cancel := context.WithCancel(context.Background())
	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		_, _ = session.CallTool(ctx, &mcp.CallToolParams{Name: "slow__wait"})
	}()
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("upstream tool never started")
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("upstream call was not cancelled after the client cancelled")
	}
	<-callDone
}
