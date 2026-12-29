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

// maxBackgroundRefreshes bounds concurrent background tool-list refreshes.
const maxBackgroundRefreshes = 4

// generation is one applied configuration: the access policy and the
// upstreams it governs. It is immutable once published, and a request uses a
// single generation throughout.
type generation struct {
	settings  settings
	upstreams map[string]*entry
}

// entry is an upstream as one generation sees it: the shared connection plus
// this generation's filters and call timeout.
type entry struct {
	conn *upstream
	spec upstreamSpec
}

func (e *entry) name() string { return e.conn.id }

// tools returns the cached tools this generation's filters expose.
func (e *entry) tools(ctx context.Context, ttl time.Duration) []exposedTool {
	all := e.conn.listTools(ctx, ttl)
	out := make([]exposedTool, 0, len(all))
	for _, t := range all {
		if e.spec.toolVisible(t.original) {
			out = append(out, t)
		}
	}
	return out
}

func (e *entry) visibleCount() int {
	n := 0
	for _, t := range e.conn.cachedTools() {
		if e.spec.toolVisible(t.original) {
			n++
		}
	}
	return n
}

func (gen *generation) allowedUpstreams(principal Principal) []*entry {
	out := make([]*entry, 0, len(gen.upstreams))
	for name, e := range gen.upstreams {
		if gen.settings.allows(principal, name) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name() < out[j].name() })
	return out
}

func (gen *generation) lookupUpstream(principal Principal, name string) (*entry, bool) {
	e, ok := gen.upstreams[name]
	if !ok || !gen.settings.allows(principal, name) {
		return nil, false
	}
	return e, true
}

// Gateway holds the upstreams and serves the MCP endpoint.
type Gateway struct {
	mu       sync.RWMutex
	gen      *generation
	closed   bool
	retiring sync.WaitGroup // upstreams removed by a reload, still closing

	connectTimeout time.Duration
	refreshSem     chan struct{}
	handler        http.Handler
	uploads        *uploads
	downloads      *downloads

	// applyMu serializes Apply and SetPluginServers, so reapplying the last
	// configuration for new plugin servers never overwrites a newer one.
	applyMu sync.Mutex
	// lastConfig and lastClientKeys are the configuration of the last Apply,
	// reapplied when the plugin servers change (plugins.go).
	lastConfig     config.MCPGatewayConfig
	lastClientKeys []string
	pluginServers  []PluginServer
}

// New returns a gateway configured from cfg. clientKeys are the config API
// keys of the same configuration (see settings.clientKeys).
func New(cfg config.MCPGatewayConfig, clientKeys []string) *Gateway {
	return newGateway(cfg, clientKeys, defaultConnectTimeout)
}

func newGateway(cfg config.MCPGatewayConfig, clientKeys []string, connectTimeout time.Duration) *Gateway {
	g := &Gateway{
		gen:            &generation{upstreams: map[string]*entry{}},
		connectTimeout: connectTimeout,
		refreshSem:     make(chan struct{}, maxBackgroundRefreshes),
		uploads:        newUploads(),
		downloads:      newDownloads(),
	}
	g.handler = mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{
		Stateless: true,
		// The endpoint always requires a client API key, and it usually runs
		// behind an ingress or sidecar that connects over loopback with the
		// public Host header, which this check would reject. Validate the
		// public Host and Origin at the ingress instead.
		DisableLocalhostProtection: true,
		// A client cancels a request by closing its response stream; pass
		// that on so the upstream call stops too.
		PropagateRequestCancellation: true,
	})
	g.Apply(cfg, clientKeys)
	return g
}

// Apply reconciles the gateway with a new configuration. Unchanged upstreams
// keep their sessions; removed or reconnected ones are retired.
func (g *Gateway) Apply(cfg config.MCPGatewayConfig, clientKeys []string) {
	if g == nil {
		return
	}
	g.applyMu.Lock()
	defer g.applyMu.Unlock()
	g.applyLocked(cfg, clientKeys)
}

// applyLocked is Apply; callers hold g.applyMu.
func (g *Gateway) applyLocked(cfg config.MCPGatewayConfig, clientKeys []string) {
	next, errs := normalizeSettings(cfg, clientKeys)
	for _, errSetting := range errs {
		log.WithField("component", "mcp-gateway").Warnf("mcp gateway: ignoring invalid configuration: %v", errSetting)
	}
	if !next.enabled {
		next.upstreams = nil
	}

	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.lastConfig, g.lastClientKeys = cfg, append([]string(nil), clientKeys...)
	if next.enabled {
		appendPluginSpecs(&next, g.pluginServers)
	}
	// Connections are shared across generations; filters and timeouts are
	// not, so a request still on the old generation keeps the old ones.
	upstreams := make(map[string]*entry, len(next.upstreams))
	for _, spec := range next.upstreams {
		conn := (*upstream)(nil)
		if current, ok := g.gen.upstreams[spec.Name]; ok && sameConnection(current.conn.spec, spec) {
			conn = current.conn
		} else {
			conn = newUpstream(spec, g.connectTimeout, g.refreshSem)
		}
		upstreams[spec.Name] = &entry{conn: conn, spec: spec}
	}
	for name, current := range g.gen.upstreams {
		if next, ok := upstreams[name]; !ok || next.conn != current.conn {
			g.retire(current.conn)
		}
	}
	g.gen = &generation{settings: next, upstreams: upstreams}
	g.mu.Unlock()
}

// retire closes u in the background; Close waits for it. Callers hold g.mu.
func (g *Gateway) retire(u *upstream) {
	g.retiring.Add(1)
	go func() {
		defer g.retiring.Done()
		u.close()
	}()
}

// Close disconnects every upstream, stops stdio processes and waits for
// upstreams retired by earlier reloads.
func (g *Gateway) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		for _, e := range g.gen.upstreams {
			g.retire(e.conn)
		}
		g.gen = &generation{settings: g.gen.settings, upstreams: map[string]*entry{}}
	}
	g.mu.Unlock()
	g.retiring.Wait()
}

func (g *Gateway) current() *generation {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.gen
}

// Enabled reports whether the endpoint is enabled.
func (g *Gateway) Enabled() bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.gen.settings.enabled && !g.closed
}

type principalKey struct{}

// ProtocolVersion is the preferred stateless MCP revision served by /mcp.
// Earlier Streamable HTTP revisions (2025-11-25, 2025-06-18, 2025-03-26) are
// also accepted in stateless mode so clients that have not adopted 2026-07-28
// yet (such as Codex) can connect.
const ProtocolVersion = "2026-07-28"

// ServeHTTP serves the MCP endpoint for an authenticated principal. An empty
// key is rejected.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request, principal Principal) {
	if !g.Enabled() {
		http.Error(w, "MCP gateway is not enabled", http.StatusNotFound)
		return
	}
	if principal.Key == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcp"`)
		http.Error(w, "missing or invalid API key", http.StatusUnauthorized)
		return
	}
	// Ask reverse proxies not to buffer the request-scoped SSE stream.
	w.Header().Set("X-Accel-Buffering", "no")
	ctx := context.WithValue(r.Context(), principalKey{}, principal)
	ctx = context.WithValue(ctx, baseURLKey{}, requestBase(g.current().settings.publicURL, r))
	g.handler.ServeHTTP(w, r.WithContext(ctx))
}

// serverFor builds the per-request server. Stateless mode gives every request
// its own session, so the principal and the configuration generation are
// bound here: list and call in one request see the same policy.
func (g *Gateway) serverFor(r *http.Request) *mcp.Server {
	principal, _ := r.Context().Value(principalKey{}).(Principal)
	gen := g.current()
	deferred := r.URL.Query().Get("tools") == "deferred"
	server := mcp.NewServer(&mcp.Implementation{Name: "cliproxy-mcp-gateway", Version: "1"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				if deferred && len(gen.allowedUpstreams(principal)) > 0 {
					return &mcp.ListToolsResult{Tools: []*mcp.Tool{discoverTool, invokeTool, uploadTool}, Cacheable: mcp.Cacheable{CacheScope: "private"}}, nil
				}
				result := listTools(ctx, gen, principal)
				// Refs only help with tools the key may call.
				if len(gen.allowedUpstreams(principal)) > 0 {
					result.Tools = append(result.Tools, uploadTool)
				}
				return result, nil
			case "tools/call":
				call, ok := req.(*mcp.CallToolRequest)
				if !ok || call.Params == nil {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing tool call parameters"}
				}
				if call.Params.Name == uploadToolName {
					if len(gen.allowedUpstreams(principal)) == 0 {
						return nil, unknownTool(call.Params.Name)
					}
					return g.callUploadTool(ctx), nil
				}
				// Expand refs only for calls the key may make; callTool
				// rejects the others.
				params := *call.Params
				if deferred && len(gen.allowedUpstreams(principal)) > 0 {
					switch params.Name {
					case discoverName:
						return discover(ctx, gen, principal, params.Arguments)
					case invokeName:
						if err := unwrapInvocation(&params); err != nil {
							return nil, err
						}
					}
				}
				fromPlugin := false
				if upstreamName, _ := splitToolName(params.Name); upstreamName != "" {
					if e, allowed := gen.lookupUpstream(principal, upstreamName); allowed {
						fromPlugin = e.spec.Transport == transportNative
						args, errRefs := g.uploads.resolve(params.Arguments)
						if errRefs != nil {
							return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: errRefs.Error()}}}, nil
						}
						params.Arguments = args
					}
				}
				result, errCall := callTool(ctx, gen, principal, &params, call.Session)
				// Only plugins are trusted to make the gateway fetch a URL.
				if errCall == nil && fromPlugin {
					result = g.linkDownload(ctx, result)
				}
				return result, errCall
			}
			return next(ctx, method, req)
		}
	})
	return server
}

// listTools aggregates the tools of every allowed upstream. Cached lists are
// served at once; an upstream that cannot be reached contributes its last
// known tools, or none.
func listTools(ctx context.Context, gen *generation, principal Principal) *mcp.ListToolsResult {
	upstreams := gen.allowedUpstreams(principal)
	lists := make([][]exposedTool, len(upstreams))
	var wg sync.WaitGroup
	for i, e := range upstreams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lists[i] = e.tools(ctx, gen.settings.toolTTL)
		}()
	}
	wg.Wait()
	// The middleware bypasses the SDK's list handler, which would otherwise
	// fill cacheScope; clients reject an empty one. The list depends on the
	// caller's key, so it must not be shared.
	result := &mcp.ListToolsResult{Tools: []*mcp.Tool{}, Cacheable: mcp.Cacheable{CacheScope: "private"}}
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

func unknownTool(name string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", name)}
}

func callTool(ctx context.Context, gen *generation, principal Principal, params *mcp.CallToolParamsRaw, downstream *mcp.ServerSession) (*mcp.CallToolResult, error) {
	start := time.Now()
	upstreamName, _ := splitToolName(params.Name)
	outcome := outcomeOK
	defer func() {
		log.WithFields(log.Fields{
			"component":   "mcp-gateway",
			"key_id":      KeyID(principal.Key),
			"upstream":    upstreamName,
			"tool":        params.Name,
			"duration_ms": time.Since(start).Milliseconds(),
			"outcome":     outcome,
		}).Info("mcp tool call")
	}()

	e, ok := gen.lookupUpstream(principal, upstreamName)
	if !ok {
		// Unknown and forbidden upstreams look the same to the client.
		outcome = outcomeUnknownTool
		return nil, unknownTool(params.Name)
	}
	u := e.conn
	original, found, errResolve := u.resolveTool(ctx, params.Name, e.spec.toolVisible)
	if errResolve != nil && !found {
		outcome = classifyError(ctx, errResolve)
		return u.errorResult(errResolve), nil
	}
	if !found {
		outcome = outcomeUnknownTool
		return nil, unknownTool(params.Name)
	}

	forward := &mcp.CallToolParams{Meta: forwardableMeta(params.Meta), Name: original}
	if len(params.Arguments) > 0 {
		forward.Arguments = params.Arguments
	}
	// Relay the call's progress within this request's response stream, the
	// only place 2026-07-28 allows it.
	var onProgress func(*mcp.ProgressNotificationParams)
	if token := params.GetProgressToken(); token != nil && downstream != nil {
		onProgress = func(p *mcp.ProgressNotificationParams) {
			_ = downstream.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
				ProgressToken: token, Progress: p.Progress, Total: p.Total, Message: u.redact.text(p.Message),
			})
		}
	}
	result, errCall := u.callTool(ctx, forward, e.spec.Timeout, onProgress)
	if errCall != nil {
		outcome = classifyError(ctx, errCall)
		return u.errorResult(errCall), nil
	}
	if result.IsError {
		outcome = outcomeToolError
	}
	return result, nil
}

// forwardableMeta drops the keys that belong to the downstream connection:
// reserved protocol keys (the upstream session negotiates its own) and the
// progress token (the gateway relays progress under the client's own token).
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

// errorResult reports an unreachable or failing upstream as a tool error, so
// the client's model sees it instead of a protocol failure. The text is
// classified and redacted: it never carries configured secrets or URL
// credentials, and upstream error text is shortened.
func (u *upstream) errorResult(err error) *mcp.CallToolResult {
	var wireErr *jsonrpc.Error
	var text string
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		text = fmt.Sprintf("MCP upstream %q did not answer in time", u.id)
	case errors.Is(err, errSessionExpired):
		text = fmt.Sprintf("MCP upstream %q: %s", u.id, errSessionExpired)
	case errors.Is(err, errUpstreamClosed):
		text = fmt.Sprintf("MCP upstream %q was removed from the configuration", u.id)
	case errors.As(err, &wireErr):
		text = fmt.Sprintf("MCP upstream %q rejected the call (code %d): %s", u.id, wireErr.Code, u.redact.text(wireErr.Message))
	default:
		text = fmt.Sprintf("MCP upstream %q is unavailable: %s", u.id, u.redact.error(err))
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// KeyID identifies a client API key in logs without revealing it.
func KeyID(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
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
	gen, closed := g.gen, g.closed
	g.mu.RUnlock()
	out := Status{Enabled: gen.settings.enabled && !closed, ToolCacheTTL: gen.settings.toolTTL.String(), Upstreams: []upstreamStatus{}}
	for _, e := range gen.upstreams {
		out.Upstreams = append(out.Upstreams, e.conn.status(e.visibleCount()))
	}
	sort.Slice(out.Upstreams, func(i, j int) bool { return out.Upstreams[i].Name < out.Upstreams[j].Name })
	return out
}
