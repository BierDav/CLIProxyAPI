// Package mcpgateway serves one MCP endpoint that aggregates the tools of
// several upstream MCP servers. It runs the Streamable HTTP transport in
// stateless mode, so any proxy replica can serve any request.
package mcpgateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

// Gateway holds the upstreams and serves the MCP endpoint.
type Gateway struct {
	mu        sync.RWMutex
	settings  settings
	upstreams map[string]*upstream
	closed    bool

	handler http.Handler
}

// New returns a gateway configured from cfg.
func New(cfg config.MCPGatewayConfig) *Gateway {
	g := &Gateway{upstreams: make(map[string]*upstream)}
	g.handler = mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{
		Stateless: true,
		// The endpoint always requires a client API key, and it usually runs
		// behind an ingress or sidecar that connects over loopback with the
		// public Host header, which this check would reject.
		DisableLocalhostProtection: true,
	})
	g.Apply(cfg)
	return g
}

// Apply reconciles the gateway with a new configuration. Unchanged upstreams
// keep their sessions; removed or reconnected ones are closed.
func (g *Gateway) Apply(cfg config.MCPGatewayConfig) {
	if g == nil {
		return
	}
	next, errs := normalizeSettings(cfg)
	for _, errSetting := range errs {
		log.WithField("component", "mcp-gateway").Warnf("mcp gateway: ignoring invalid configuration: %v", errSetting)
	}
	if !next.enabled {
		next.upstreams = nil
	}

	var stale []*upstream
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	upstreams := make(map[string]*upstream, len(next.upstreams))
	for _, spec := range next.upstreams {
		if current, ok := g.upstreams[spec.Name]; ok && sameConnection(current.spec, spec) {
			current.update(spec, next.toolTTL)
			upstreams[spec.Name] = current
			continue
		}
		upstreams[spec.Name] = newUpstream(spec, next.toolTTL)
	}
	for name, current := range g.upstreams {
		if upstreams[name] != current {
			stale = append(stale, current)
		}
	}
	g.settings = next
	g.upstreams = upstreams
	g.mu.Unlock()

	for _, u := range stale {
		go u.close()
	}
}

// Close disconnects every upstream and stops stdio processes.
func (g *Gateway) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	upstreams := g.upstreams
	g.upstreams = nil
	g.mu.Unlock()
	var wg sync.WaitGroup
	for _, u := range upstreams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u.close()
		}()
	}
	wg.Wait()
}

// Enabled reports whether the endpoint is enabled.
func (g *Gateway) Enabled() bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.settings.enabled && !g.closed
}

type principalKey struct{}

// ServeHTTP serves the MCP endpoint for an authenticated principal (the client
// API key as resolved by the access manager). An empty principal is rejected.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request, principal string) {
	if !g.Enabled() {
		http.Error(w, "MCP gateway is not enabled", http.StatusNotFound)
		return
	}
	if principal == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcp"`)
		http.Error(w, "missing or invalid API key", http.StatusUnauthorized)
		return
	}
	g.handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, principal)))
}

// serverFor builds the per-request server. Stateless mode gives every request
// its own session, so the principal is bound here rather than looked up later.
func (g *Gateway) serverFor(r *http.Request) *mcp.Server {
	principal, _ := r.Context().Value(principalKey{}).(string)
	server := mcp.NewServer(&mcp.Implementation{Name: "cliproxy-mcp-gateway", Version: "1"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				return g.listTools(ctx, principal), nil
			case "tools/call":
				call, ok := req.(*mcp.CallToolRequest)
				if !ok || call.Params == nil {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing tool call parameters"}
				}
				return g.callTool(ctx, principal, call.Params)
			}
			return next(ctx, method, req)
		}
	})
	return server
}

// allowedUpstreams returns the upstreams principal may use, sorted by name.
func (g *Gateway) allowedUpstreams(principal string) []*upstream {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]*upstream, 0, len(g.upstreams))
	for name, u := range g.upstreams {
		if g.settings.allows(principal, name) {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name() < out[j].name() })
	return out
}

func (g *Gateway) lookupUpstream(principal, name string) (*upstream, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	u, ok := g.upstreams[name]
	if !ok || !g.settings.allows(principal, name) {
		return nil, false
	}
	return u, true
}

// listTools aggregates the tools of every allowed upstream. An upstream that
// cannot be reached contributes its last known tools, or none.
func (g *Gateway) listTools(ctx context.Context, principal string) *mcp.ListToolsResult {
	upstreams := g.allowedUpstreams(principal)
	lists := make([][]exposedTool, len(upstreams))
	var wg sync.WaitGroup
	for i, u := range upstreams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tools, errList := u.listTools(ctx)
			if errList != nil {
				log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.name()}).Debugf("mcp gateway: tools/list served from cache: %v", errList)
			}
			lists[i] = tools
		}()
	}
	wg.Wait()
	result := &mcp.ListToolsResult{Tools: []*mcp.Tool{}}
	for _, tools := range lists {
		for _, t := range tools {
			result.Tools = append(result.Tools, t.tool)
		}
	}
	return result
}

// Call outcomes logged for every tool call.
const (
	outcomeOK            = "ok"
	outcomeToolError     = "tool_error"
	outcomeUpstreamError = "upstream_error"
	outcomeUnknownTool   = "unknown_tool"
	outcomeTimeout       = "timeout"
	outcomeCanceled      = "canceled"
)

func (g *Gateway) callTool(ctx context.Context, principal string, params *mcp.CallToolParamsRaw) (*mcp.CallToolResult, error) {
	start := time.Now()
	upstreamName, _ := splitToolName(params.Name)
	outcome := outcomeOK
	defer func() {
		log.WithFields(log.Fields{
			"component":   "mcp-gateway",
			"key_id":      KeyID(principal),
			"upstream":    upstreamName,
			"tool":        params.Name,
			"duration_ms": time.Since(start).Milliseconds(),
			"outcome":     outcome,
		}).Info("mcp tool call")
	}()

	u, ok := g.lookupUpstream(principal, upstreamName)
	if !ok {
		// Unknown and forbidden upstreams look the same to the client.
		outcome = outcomeUnknownTool
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", params.Name)}
	}
	original, found, errResolve := u.resolveTool(ctx, params.Name)
	if errResolve != nil && !found {
		outcome = classifyError(ctx, errResolve)
		return upstreamErrorResult(upstreamName, errResolve), nil
	}
	if !found {
		outcome = outcomeUnknownTool
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", params.Name)}
	}

	forward := &mcp.CallToolParams{Meta: forwardableMeta(params.Meta), Name: original}
	if len(params.Arguments) > 0 {
		forward.Arguments = params.Arguments
	}
	result, errCall := u.callTool(ctx, forward)
	if errCall != nil {
		outcome = classifyError(ctx, errCall)
		return upstreamErrorResult(upstreamName, errCall), nil
	}
	if result.IsError {
		outcome = outcomeToolError
	}
	return result, nil
}

// forwardableMeta drops the keys that belong to the downstream connection:
// reserved protocol keys (the upstream session negotiates its own) and the
// progress token (progress is not relayed).
func forwardableMeta(meta mcp.Meta) mcp.Meta {
	var out mcp.Meta
	for key, value := range meta {
		if key == "progressToken" || strings.HasPrefix(key, "io.modelcontextprotocol/") {
			continue
		}
		if out == nil {
			out = mcp.Meta{}
		}
		out[key] = value
	}
	return out
}

func classifyError(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return outcomeTimeout
	case errors.Is(err, context.Canceled) || ctx.Err() != nil:
		return outcomeCanceled
	default:
		return outcomeUpstreamError
	}
}

// upstreamErrorResult reports an unreachable or failing upstream as a tool
// error, so the client's model sees it instead of a protocol failure.
func upstreamErrorResult(upstream string, err error) *mcp.CallToolResult {
	var wireErr *jsonrpc.Error
	text := fmt.Sprintf("MCP upstream %q is unavailable: %v", upstream, err)
	if errors.As(err, &wireErr) {
		text = fmt.Sprintf("MCP upstream %q rejected the call: %s", upstream, wireErr.Message)
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// KeyID identifies a client API key in logs without revealing it.
func KeyID(principal string) string {
	if principal == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(principal))
	return "sha256:" + hex.EncodeToString(sum[:6])
}

// Status is the read-only view served by the management status endpoint.
type Status struct {
	Enabled      bool             `json:"enabled"`
	ToolCacheTTL string           `json:"tool_cache_ttl"`
	Upstreams    []upstreamStatus `json:"upstreams"`
}

// Status reports every configured upstream.
func (g *Gateway) Status() Status {
	if g == nil {
		return Status{Upstreams: []upstreamStatus{}}
	}
	g.mu.RLock()
	out := Status{Enabled: g.settings.enabled && !g.closed, ToolCacheTTL: g.settings.toolTTL.String(), Upstreams: []upstreamStatus{}}
	upstreams := make([]*upstream, 0, len(g.upstreams))
	for _, u := range g.upstreams {
		upstreams = append(upstreams, u)
	}
	g.mu.RUnlock()
	for _, u := range upstreams {
		out.Upstreams = append(out.Upstreams, u.status())
	}
	sort.Slice(out.Upstreams, func(i, j int) bool { return out.Upstreams[i].Name < out.Upstreams[j].Name })
	return out
}
