package mcpgateway

import (
	"context"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const discoverName = uploadUpstream + toolSeparator + "discover"
const invokeName = uploadUpstream + toolSeparator + "call"

var discoverTool = &mcp.Tool{
	Name:        discoverName,
	Description: "List available services. Pass service to list its tools, then name to get an exact input schema for gateway__call.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"service": map[string]any{"type": "string"},
		"name":    map[string]any{"type": "string", "description": "Full service__tool name."},
	}, "additionalProperties": false},
	Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
}

var invokeTool = &mcp.Tool{
	Name:        invokeName,
	Description: "Run the service__tool from gateway__discover with its arguments. Writes take effect immediately. Get explicit permission for external changes.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"name":      map[string]any{"type": "string"},
		"arguments": map[string]any{"type": "object", "additionalProperties": true},
	}, "required": []string{"name", "arguments"}, "additionalProperties": false},
}

func discover(ctx context.Context, gen *generation, principal Principal, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var args struct{ Service, Name string }
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "expected service or name"}
	}
	if args.Name != "" {
		args.Service, _ = splitToolName(args.Name)
	}
	names := []string{}
	for _, e := range gen.allowedUpstreams(principal) {
		if args.Service == "" && args.Name == "" {
			names = append(names, e.name())
			continue
		}
		if e.name() != args.Service {
			continue
		}
		for _, t := range e.tools(ctx, gen.settings.toolTTL) {
			if args.Name == "" {
				names = append(names, t.tool.Name)
				continue
			}
			if t.tool.Name == args.Name {
				encoded, err := json.Marshal(t.tool)
				if err != nil {
					return nil, err
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}}}, nil
			}
		}
	}
	if args.Name != "" {
		return nil, unknownTool(args.Name)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Join(names, "\n")}}}, nil
}

// Keep the original request metadata and run the same policy and upload
// resolution as a direct call. Gateway tools cannot invoke one another.
func unwrapInvocation(params *mcp.CallToolParamsRaw) error {
	var args struct {
		Name      string
		Arguments json.RawMessage
	}
	if json.Unmarshal(params.Arguments, &args) != nil || args.Name == "" || len(args.Arguments) == 0 || args.Arguments[0] != '{' || strings.HasPrefix(args.Name, uploadUpstream+toolSeparator) {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "expected a service tool name and an arguments object"}
	}
	params.Name = args.Name
	params.Arguments = args.Arguments
	return nil
}
