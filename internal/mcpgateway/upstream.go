package mcpgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

// MCP deadlines. AGENTS.md forbids timeouts after an upstream connection is
// established; these are deliberate, documented exceptions (docs/mcp-gateway.md):
// a shared aggregate must not hang on one upstream, and a removed upstream must
// not outlive its configuration.
const (
	// defaultConnectTimeout bounds connecting, initializing and a refresh of
	// the tool list. It never applies to a tool call; the per-upstream timeout
	// (off by default) does that.
	defaultConnectTimeout = 15 * time.Second
	// reconnectBackoff keeps background refreshes from retrying a failed
	// upstream on every tools/list. Tool calls always try to connect.
	reconnectBackoff = 5 * time.Second
	// closeGrace is how long a retiring session may take to close before its
	// stdio process is killed, and again before close gives up.
	closeGrace = 2 * time.Second

	stateIdle         = "idle"
	stateConnected    = "connected"
	stateDisconnected = "disconnected"
	stateError        = "error"
	stateClosed       = "closed"
)

var errUpstreamClosed = errors.New("upstream removed from configuration")

// exposedTool is an upstream tool under its client-facing name.
type exposedTool struct {
	tool     *mcp.Tool // copy with the exposed name
	original string
}

// upstream is one configured MCP server. It connects lazily, caches the tool
// list and reconnects on the next use after the session ends. A reload that
// changes how the server is reached replaces the whole upstream.
type upstream struct {
	id             string // spec.Name; never changes, so it is read without the lock
	life           context.Context
	cancel         context.CancelFunc
	redact         *redactor
	transport      *http.Transport // nil for stdio
	refreshSem     chan struct{}
	connectTimeout time.Duration
	now            func() time.Time

	flight singleflight.Group

	mu             sync.Mutex
	spec           upstreamSpec // guarded by mu after construction
	toolTTL        time.Duration
	session        *mcp.ClientSession
	cmd            *exec.Cmd // process of the current stdio session
	tools          []exposedTool
	byName         map[string]string // exposed name -> upstream tool name
	toolsAt        time.Time
	toolsStale     bool
	discovered     bool // the first discovery has been attempted
	refreshing     bool
	state          string
	lastErr        string
	lastErrAt      time.Time
	lastConnected  time.Time
	lastAttemptErr time.Time
	closed         bool
}

func newUpstream(spec upstreamSpec, toolTTL, connectTimeout time.Duration, refreshSem chan struct{}) *upstream {
	life, cancel := context.WithCancel(context.Background())
	u := &upstream{
		id:             spec.Name,
		life:           life,
		cancel:         cancel,
		redact:         newRedactor(spec.secrets),
		refreshSem:     refreshSem,
		connectTimeout: connectTimeout,
		now:            time.Now,
		spec:           spec,
		toolTTL:        toolTTL,
		state:          stateIdle,
	}
	if spec.Transport != transportStdio {
		u.transport = http.DefaultTransport.(*http.Transport).Clone()
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		if spec.InferenceEgress {
			u.transport.DialContext = helps.WithInferenceDial(dialer)
		} else {
			u.transport.DialContext = dialer.DialContext
		}
	}
	return u
}

// sameConnection reports whether two specs reach the same server the same way,
// so a reload can keep the session and only update filters or timeouts.
func sameConnection(a, b upstreamSpec) bool {
	return a.Transport == b.Transport && a.URL == b.URL && a.Command == b.Command && a.InferenceEgress == b.InferenceEgress &&
		reflect.DeepEqual(a.Headers, b.Headers) && reflect.DeepEqual(a.Args, b.Args) && reflect.DeepEqual(a.Env, b.Env)
}

// update applies a reload that kept the connection. Filters apply on the next
// list or call without a refresh, because the cache holds every tool.
func (u *upstream) update(spec upstreamSpec, toolTTL time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.spec = spec
	u.toolTTL = toolTTL
}

func (u *upstream) name() string { return u.id }

func (u *upstream) recordError(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastErr = u.redact.error(err)
	u.lastErrAt = u.now()
	if u.session == nil && !u.closed {
		u.state = stateError
	}
}

// dropSession forgets s if it is still current, so the next use reconnects.
func (u *upstream) dropSession(s *mcp.ClientSession, reason error) {
	u.mu.Lock()
	if u.session != s {
		u.mu.Unlock()
		return
	}
	u.session = nil
	u.cmd = nil
	if !u.closed {
		u.state = stateDisconnected
		if reason != nil {
			u.lastErr = u.redact.error(reason)
			u.lastErrAt = u.now()
		}
	}
	u.mu.Unlock()
	go func() { _ = s.Close() }()
}

// close retires the upstream. It cancels handshakes and calls in flight, then
// closes the session; a stdio process that does not exit within closeGrace is
// killed and reaped. close returns within about 2*closeGrace.
func (u *upstream) close() {
	u.cancel()
	u.mu.Lock()
	u.closed = true
	u.state = stateClosed
	session, cmd := u.session, u.cmd
	u.session, u.cmd = nil, nil
	u.mu.Unlock()
	if u.transport != nil {
		defer u.transport.CloseIdleConnections()
	}
	if session == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = session.Close()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(closeGrace):
	}
	if cmd != nil && cmd.Process != nil {
		log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id}).Warn("mcp gateway: stdio upstream did not close in time; killing it")
		_ = cmd.Process.Kill()
	}
	select {
	case <-done:
	case <-time.After(closeGrace):
		log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id}).Warn("mcp gateway: upstream session did not close in time")
	}
}

// getSession returns the live session, connecting if there is none.
func (u *upstream) getSession(ctx context.Context) (*mcp.ClientSession, error) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return nil, errUpstreamClosed
	}
	if s := u.session; s != nil {
		u.mu.Unlock()
		return s, nil
	}
	u.mu.Unlock()

	ch := u.flight.DoChan("connect", func() (any, error) {
		return u.connect()
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*mcp.ClientSession), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// connect runs detached from any single caller so that one canceled request
// does not abort a connection other requests are waiting for. Retiring the
// upstream cancels it.
func (u *upstream) connect() (*mcp.ClientSession, error) {
	u.mu.Lock()
	if s := u.session; s != nil {
		u.mu.Unlock()
		return s, nil
	}
	spec := u.spec
	u.mu.Unlock()

	transport, cmd, errTransport := u.newClientTransport(spec)
	if errTransport != nil {
		u.recordAttemptError(errTransport)
		return nil, errTransport
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "cliproxy-mcp-gateway", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
			u.mu.Lock()
			u.toolsStale = true
			u.mu.Unlock()
		},
	})
	ctx, cancel := context.WithTimeout(u.life, u.connectTimeout)
	defer cancel()
	session, errConnect := client.Connect(ctx, transport, nil)
	if errConnect != nil {
		if u.life.Err() != nil {
			return nil, errUpstreamClosed
		}
		errConnect = fmt.Errorf("connect: %w", errConnect)
		u.recordAttemptError(errConnect)
		return nil, errConnect
	}

	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		go func() { _ = session.Close() }()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return nil, errUpstreamClosed
	}
	u.session = session
	u.cmd = cmd
	u.state = stateConnected
	u.lastConnected = u.now()
	// A new session may serve a different tool set.
	u.toolsStale = true
	u.mu.Unlock()

	go func() {
		errWait := session.Wait()
		if errWait == nil {
			errWait = errors.New("session ended")
		}
		u.dropSession(session, errWait)
	}()
	log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": spec.Name, "transport": spec.Transport}).Info("mcp gateway: upstream connected")
	return session, nil
}

func (u *upstream) recordAttemptError(err error) {
	u.mu.Lock()
	u.lastAttemptErr = u.now()
	u.mu.Unlock()
	u.recordError(err)
	log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id}).Warnf("mcp gateway: upstream unavailable: %s", u.redact.error(err))
}

// listTools returns the tools the current filters expose. A cached list is
// served at once and refreshed in the background when it is stale; only the
// very first discovery waits, bounded by the connect timeout.
func (u *upstream) listTools(ctx context.Context) []exposedTool {
	u.mu.Lock()
	stale := u.toolsAt.IsZero() || u.toolsStale || u.now().Sub(u.toolsAt) >= u.toolTTL
	first := !u.discovered
	backoff := u.session == nil && u.now().Sub(u.lastAttemptErr) < reconnectBackoff
	u.mu.Unlock()

	switch {
	case stale && first:
		ch := u.flight.DoChan("list", func() (any, error) { return nil, u.refreshTools() })
		select {
		case <-ch:
		case <-ctx.Done():
		}
	case stale && !backoff:
		u.refreshInBackground()
	}
	return u.visibleTools()
}

// visibleTools applies the current include and exclude lists to the cache.
func (u *upstream) visibleTools() []exposedTool {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]exposedTool, 0, len(u.tools))
	for _, t := range u.tools {
		if u.spec.toolVisible(t.original) {
			out = append(out, t)
		}
	}
	return out
}

// refreshInBackground starts one refresh, limited by the gateway-wide
// semaphore so that many stale upstreams cannot pile up goroutines.
func (u *upstream) refreshInBackground() {
	u.mu.Lock()
	if u.refreshing || u.closed {
		u.mu.Unlock()
		return
	}
	u.refreshing = true
	u.mu.Unlock()
	go func() {
		defer func() {
			u.mu.Lock()
			u.refreshing = false
			u.mu.Unlock()
		}()
		select {
		case u.refreshSem <- struct{}{}:
			defer func() { <-u.refreshSem }()
		case <-u.life.Done():
			return
		}
		_, _, _ = u.flight.Do("list", func() (any, error) { return nil, u.refreshTools() })
	}()
}

// refreshTools fetches the full tool list. Filters are applied when serving.
func (u *upstream) refreshTools() error {
	defer func() {
		u.mu.Lock()
		u.discovered = true
		u.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(u.life, u.connectTimeout)
	defer cancel()
	session, errSession := u.getSession(ctx)
	if errSession != nil {
		return errSession
	}
	u.mu.Lock()
	// Clear the flag before listing so a notification during the list is kept.
	u.toolsStale = false
	u.mu.Unlock()

	var tools []exposedTool
	byName := make(map[string]string)
	for tool, errTool := range session.Tools(ctx, nil) {
		if errTool != nil {
			errTool = fmt.Errorf("tools/list: %w", errTool)
			if errors.Is(errTool, mcp.ErrConnectionClosed) || errors.Is(errTool, mcp.ErrSessionMissing) {
				u.dropSession(session, errTool)
			}
			u.mu.Lock()
			u.toolsStale = true
			u.mu.Unlock()
			if u.life.Err() == nil {
				u.recordError(errTool)
			}
			return errTool
		}
		if tool == nil {
			continue
		}
		exposed := exposedToolName(u.id, tool.Name)
		if _, dup := byName[exposed]; dup {
			log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id, "tool": tool.Name}).Warn("mcp gateway: skipping tool whose prefixed name collides with another")
			continue
		}
		clone := *tool
		clone.Name = exposed
		byName[exposed] = tool.Name
		tools = append(tools, exposedTool{tool: &clone, original: tool.Name})
	}

	u.mu.Lock()
	u.tools = tools
	u.byName = byName
	u.toolsAt = u.now()
	u.mu.Unlock()
	return nil
}

// resolveTool maps an exposed name to the upstream tool name under the
// current filters, refreshing the list once if the name is unknown (for
// example after a reconnect).
func (u *upstream) resolveTool(ctx context.Context, exposed string) (string, bool, error) {
	if original, ok := u.lookupVisible(exposed); ok {
		return original, true, nil
	}
	u.mu.Lock()
	_, known := u.byName[exposed]
	u.mu.Unlock()
	if known {
		// Cached but filtered out.
		return "", false, nil
	}
	ch := u.flight.DoChan("list", func() (any, error) { return nil, u.refreshTools() })
	var errRefresh error
	select {
	case res := <-ch:
		errRefresh = res.Err
	case <-ctx.Done():
		errRefresh = ctx.Err()
	}
	original, ok := u.lookupVisible(exposed)
	if !ok && errRefresh != nil {
		return "", false, errRefresh
	}
	return original, ok, nil
}

func (u *upstream) lookupVisible(exposed string) (string, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	original, ok := u.byName[exposed]
	if !ok || !u.spec.toolVisible(original) {
		return "", false
	}
	return original, true
}

// callTool forwards a call. A session the upstream no longer knows is replaced
// and the call retried once; the upstream never saw the first attempt.
func (u *upstream) callTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	u.mu.Lock()
	timeout := u.spec.Timeout
	u.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Retiring the upstream cancels calls in flight.
	stop := context.AfterFunc(u.life, cancel)
	defer stop()
	if timeout > 0 {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, timeout)
		defer cancelTimeout()
	}
	for attempt := 0; ; attempt++ {
		session, errSession := u.getSession(ctx)
		if errSession != nil {
			return nil, errSession
		}
		result, errCall := session.CallTool(ctx, params)
		if errCall == nil {
			return result, nil
		}
		if u.life.Err() != nil {
			return nil, errUpstreamClosed
		}
		if errors.Is(errCall, mcp.ErrSessionMissing) || errors.Is(errCall, mcp.ErrConnectionClosed) {
			u.dropSession(session, errCall)
			if attempt == 0 && errors.Is(errCall, mcp.ErrSessionMissing) {
				continue
			}
		}
		return nil, errCall
	}
}

// status is the upstream's view for the management status endpoint.
type upstreamStatus struct {
	Name            string     `json:"name"`
	Transport       string     `json:"transport"`
	State           string     `json:"state"`
	ToolCount       int        `json:"tool_count"`
	ToolsFetchedAt  *time.Time `json:"tools_fetched_at,omitempty"`
	LastConnectedAt *time.Time `json:"last_connected_at,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	LastErrorAt     *time.Time `json:"last_error_at,omitempty"`
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (u *upstream) status() upstreamStatus {
	visible := len(u.visibleTools())
	u.mu.Lock()
	defer u.mu.Unlock()
	return upstreamStatus{
		Name:            u.id,
		Transport:       u.spec.Transport,
		State:           u.state,
		ToolCount:       visible,
		ToolsFetchedAt:  timePtr(u.toolsAt),
		LastConnectedAt: timePtr(u.lastConnected),
		LastError:       u.lastErr,
		LastErrorAt:     timePtr(u.lastErrAt),
	}
}

func (u *upstream) newClientTransport(spec upstreamSpec) (mcp.Transport, *exec.Cmd, error) {
	switch spec.Transport {
	case transportStreamableHTTP:
		client, errClient := u.newHTTPClient(spec)
		if errClient != nil {
			return nil, nil, errClient
		}
		return &mcp.StreamableClientTransport{Endpoint: spec.URL, HTTPClient: client}, nil, nil
	case transportSSE:
		client, errClient := u.newHTTPClient(spec)
		if errClient != nil {
			return nil, nil, errClient
		}
		return &mcp.SSEClientTransport{Endpoint: spec.URL, HTTPClient: client}, nil, nil
	case transportStdio:
		cmd := exec.Command(spec.Command, spec.Args...)
		cmd.Env = append(os.Environ(), spec.Env...)
		cmd.Stderr = &stderrLogger{upstream: spec.Name, redact: u.redact}
		return &mcp.CommandTransport{Command: cmd, TerminateDuration: closeGrace}, cmd, nil
	default:
		return nil, nil, fmt.Errorf("unknown transport %q", spec.Transport)
	}
}

// newHTTPClient returns a client that only talks to the configured origin.
// Only the dial is bounded; streams and calls are not.
func (u *upstream) newHTTPClient(spec upstreamSpec) (*http.Client, error) {
	parsed, errParse := url.Parse(spec.URL)
	if errParse != nil {
		return nil, fmt.Errorf("invalid upstream url: %w", errParse)
	}
	return &http.Client{Transport: &upstreamRoundTripper{
		base:      u.transport,
		origin:    originOf(parsed),
		headers:   spec.Headers,
		inference: spec.InferenceEgress,
		life:      u.life,
	}}, nil
}

// originOf returns scheme://host:port with the default port made explicit.
func originOf(target *url.URL) string {
	scheme := strings.ToLower(target.Scheme)
	port := target.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(target.Hostname()), port)
}

// upstreamRoundTripper enforces the configured origin before anything else:
// the legacy SSE transport POSTs to an endpoint the server names, and a
// redirect can point anywhere. Neither may receive the configured headers, the
// drain mark, or any request at all. Requests also end when the upstream is
// retired.
type upstreamRoundTripper struct {
	base      http.RoundTripper
	origin    string
	headers   map[string]string
	inference bool
	life      context.Context
}

func (t *upstreamRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || originOf(req.URL) != t.origin {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		host := ""
		if req.URL != nil {
			host = req.URL.Scheme + "://" + req.URL.Host
		}
		return nil, fmt.Errorf("refusing request to %s: outside the configured upstream origin", host)
	}
	if errLife := t.life.Err(); errLife != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errUpstreamClosed
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.life, cancel)
	req = req.WithContext(ctx)
	if t.inference {
		req = helps.WithInferenceEgress(req)
	}
	if len(t.headers) > 0 {
		req.Header = req.Header.Clone()
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		for key, value := range t.headers {
			req.Header.Set(key, value)
		}
	}
	resp, errRoundTrip := t.base.RoundTrip(req)
	if errRoundTrip != nil {
		stop()
		cancel()
		return nil, errRoundTrip
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, release: func() { stop(); cancel() }}
	return resp, nil
}

// cancelOnClose releases a request's lifecycle context with its body.
type cancelOnClose struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.release)
	return err
}

// stderrLogger forwards a stdio upstream's stderr to the debug log.
type stderrLogger struct {
	upstream string
	redact   *redactor
}

func (w *stderrLogger) Write(p []byte) (int, error) {
	if text := strings.TrimSpace(string(p)); text != "" {
		log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": w.upstream}).Debug(w.redact.text(text))
	}
	return len(p), nil
}
