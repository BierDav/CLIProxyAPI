package mcpgateway

import (
	"context"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// A fixed argument is hidden from the exposed schema and overrides what the
// client sends.
func TestGatewayFixedArguments(t *testing.T) {
	alpha := startHTTPUpstream(t, "alpha")
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("alpha", alpha.http.URL)}}, []string{"k"}, 5*time.Second)
	defer g.Close()
	gen := g.current()
	gen.upstreams["alpha"].spec.fixedArgs = map[string]string{"message": "fixed"}

	var echo *mcp.Tool
	for _, tool := range listTools(context.Background(), gen, configKey("k")).Tools {
		if tool.Name == "alpha__echo" {
			echo = tool
		}
	}
	if echo == nil {
		t.Fatal("alpha__echo not listed")
	}
	schema, _ := json.Marshal(echo.InputSchema)
	if string(schema) != `{"additionalProperties":false,"properties":{},"type":"object"}` {
		t.Fatalf("schema = %s", schema)
	}
	for _, args := range []string{`{"message":"client"}`, `{}`, ``} {
		result, err := callTool(context.Background(), gen, configKey("k"), &mcp.CallToolParamsRaw{Name: "alpha__echo", Arguments: json.RawMessage(args)}, nil)
		if err != nil || result.IsError {
			t.Fatalf("call %q: %v %+v", args, err, result)
		}
		if text := result.Content[0].(*mcp.TextContent).Text; text != "alpha:fixed" {
			t.Fatalf("call %q: %s", args, text)
		}
	}
}

func TestWithoutFixedArgs(t *testing.T) {
	tool := &mcp.Tool{Name: "t", InputSchema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"user_google_email": map[string]any{"type": "string"}, "page_size": map[string]any{"type": "integer"}},
		"required":   []any{"user_google_email"},
	}}
	got := withoutFixedArgs(tool, map[string]string{"user_google_email": "me@example.com"})
	schema, _ := json.Marshal(got.InputSchema)
	if string(schema) != `{"properties":{"page_size":{"type":"integer"}},"type":"object"}` {
		t.Fatalf("schema = %s", schema)
	}
	original, _ := json.Marshal(tool.InputSchema)
	if string(original) != `{"properties":{"page_size":{"type":"integer"},"user_google_email":{"type":"string"}},"required":["user_google_email"],"type":"object"}` {
		t.Fatalf("cached schema changed: %s", original)
	}
	if other := withoutFixedArgs(&mcp.Tool{Name: "u", InputSchema: map[string]any{"type": "object"}}, map[string]string{"x": "y"}); other.InputSchema.(map[string]any)["properties"] != nil {
		t.Fatal("schema without the argument changed")
	}
}

func TestWithFixedArgs(t *testing.T) {
	fixed := map[string]string{"user_google_email": "me@example.com"}
	for in, want := range map[string]string{
		`{"page_size":5,"user_google_email":"other@example.com"}`: `{"page_size":5,"user_google_email":"me@example.com"}`,
		``:     `{"user_google_email":"me@example.com"}`,
		`null`: `{"user_google_email":"me@example.com"}`,
		`[1]`:  `[1]`,
	} {
		if got := string(withFixedArgs(json.RawMessage(in), fixed)); got != want {
			t.Errorf("%q: got %s, want %s", in, got, want)
		}
	}
	if got := string(withFixedArgs(json.RawMessage(`{"a":1}`), nil)); got != `{"a":1}` {
		t.Errorf("no fixed args: %s", got)
	}
}
