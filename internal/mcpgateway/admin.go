package mcpgateway

import (
	"context"
	"fmt"
	"sort"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Management helpers for the gateway page. They bypass the client key policy
// and are reachable only through management routes.

// UpstreamStatus returns the status of the named upstream, if it is served.
func (g *Gateway) UpstreamStatus(name string) (upstreamStatus, bool) {
	gen := g.current()
	e, ok := gen.upstreams[name]
	if !ok {
		return upstreamStatus{}, false
	}
	return e.conn.status(e.visibleCount()), true
}

// UpstreamTools lists the exposed names of the named upstream's visible tools
// from its cache, discovering them first if needed.
func (g *Gateway) UpstreamTools(ctx context.Context, name string) []string {
	gen := g.current()
	e, ok := gen.upstreams[name]
	if !ok {
		return nil
	}
	tools := e.tools(ctx, gen.settings.toolTTL)
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.tool.Name)
	}
	sort.Strings(names)
	return names
}

// CallUpstreamTool calls tool, by its upstream name, on the named upstream.
func (g *Gateway) CallUpstreamTool(ctx context.Context, name, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	gen := g.current()
	e, ok := gen.upstreams[name]
	if !ok {
		return nil, fmt.Errorf("upstream %q is not served", name)
	}
	if args == nil {
		args = map[string]any{}
	}
	for k, v := range e.spec.fixedArgs {
		args[k] = v
	}
	result, err := e.conn.callTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args}, e.spec.Timeout, nil)
	if err != nil {
		return nil, fmt.Errorf("%s", e.conn.redact.error(err))
	}
	if result.IsError {
		result = e.conn.sanitizeErrorResult(result)
	}
	return result, nil
}
