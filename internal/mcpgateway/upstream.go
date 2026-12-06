package mcpgateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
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

const (
	// handshakeTimeout bounds connecting, initializing and listing tools. It
	// never applies to a tool call; use the upstream timeout for that.
	handshakeTimeout = 15 * time.Second
	// reconnectBackoff keeps tools/list from retrying a failed upstream on
	// every request. Tool calls always try to connect.
	reconnectBackoff = 5 * time.Second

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
// list and reconnects on the next use after the session ends.
type upstream struct {
	id      string       // spec.Name; never changes, so it is read without the lock
	spec    upstreamSpec // guarded by mu after construction
	toolTTL time.Duration
	now     func() time.Time

	flight singleflight.Group

	mu             sync.Mutex
	session        *mcp.ClientSession
	tools          []exposedTool
	byName         map[string]string // exposed name -> upstream tool name
	toolsAt        time.Time
	toolsStale     bool
	state          string
	lastErr        string
	lastErrAt      time.Time
	lastConnected  time.Time
	lastAttemptErr time.Time
	closed         bool
}

func newUpstream(spec upstreamSpec, toolTTL time.Duration) *upstream {
	return &upstream{id: spec.Name, spec: spec, toolTTL: toolTTL, now: time.Now, state: stateIdle}
}

// sameConnection reports whether two specs reach the same server the same way,
// so a reload can keep the session and only update filters or timeouts.
func sameConnection(a, b upstreamSpec) bool {
	return a.Transport == b.Transport && a.URL == b.URL && a.Command == b.Command &&
		reflect.DeepEqual(a.Headers, b.Headers) && reflect.DeepEqual(a.Args, b.Args) && reflect.DeepEqual(a.Env, b.Env)
}

// update applies a reload that kept the connection.
func (u *upstream) update(spec upstreamSpec, toolTTL time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	filtersChanged := !reflect.DeepEqual(u.spec.Include, spec.Include) || !reflect.DeepEqual(u.spec.Exclude, spec.Exclude)
	u.spec = spec
	u.toolTTL = toolTTL
	if filtersChanged {
		u.toolsStale = true
	}
}

func (u *upstream) name() string { return u.id }

func (u *upstream) recordError(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastErr = err.Error()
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
	if !u.closed {
		u.state = stateDisconnected
		if reason != nil {
			u.lastErr = reason.Error()
			u.lastErrAt = u.now()
		}
	}
	u.mu.Unlock()
	_ = s.Close()
}

func (u *upstream) close() {
	u.mu.Lock()
	u.closed = true
	u.state = stateClosed
	s := u.session
	u.session = nil
	u.mu.Unlock()
	if s != nil {
		if errClose := s.Close(); errClose != nil {
			log.WithField("upstream", u.id).Debugf("mcp gateway: closing upstream session: %v", errClose)
		}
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
// does not abort a connection other requests are waiting for.
func (u *upstream) connect() (*mcp.ClientSession, error) {
	u.mu.Lock()
	if s := u.session; s != nil {
		u.mu.Unlock()
		return s, nil
	}
	spec := u.spec
	u.mu.Unlock()

	transport, errTransport := newClientTransport(spec)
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
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	session, errConnect := client.Connect(ctx, transport, nil)
	if errConnect != nil {
		errConnect = fmt.Errorf("connect: %w", errConnect)
		u.recordAttemptError(errConnect)
		return nil, errConnect
	}

	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		_ = session.Close()
		return nil, errUpstreamClosed
	}
	u.session = session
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
	log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id}).Warnf("mcp gateway: upstream unavailable: %v", err)
}

// listTools returns the cached tool list, refreshing it when it is stale or
// older than the TTL. A failed refresh keeps serving the previous list.
func (u *upstream) listTools(ctx context.Context) ([]exposedTool, error) {
	u.mu.Lock()
	fresh := !u.toolsAt.IsZero() && !u.toolsStale && u.now().Sub(u.toolsAt) < u.toolTTL
	backoff := u.session == nil && u.now().Sub(u.lastAttemptErr) < reconnectBackoff
	cached := u.tools
	u.mu.Unlock()
	if fresh {
		return cached, nil
	}
	if backoff {
		return cached, u.lastError()
	}

	ch := u.flight.DoChan("list", func() (any, error) {
		return u.refreshTools()
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return cached, res.Err
		}
		return res.Val.([]exposedTool), nil
	case <-ctx.Done():
		return cached, ctx.Err()
	}
}

func (u *upstream) lastError() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.lastErr == "" {
		return errors.New("unavailable")
	}
	return errors.New(u.lastErr)
}

func (u *upstream) refreshTools() ([]exposedTool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	session, errSession := u.getSession(ctx)
	if errSession != nil {
		return nil, errSession
	}
	u.mu.Lock()
	// Clear the flag before listing so a notification during the list is kept.
	u.toolsStale = false
	spec := u.spec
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
			u.recordError(errTool)
			return nil, errTool
		}
		if tool == nil || !spec.toolVisible(tool.Name) {
			continue
		}
		exposed := exposedToolName(spec.Name, tool.Name)
		if _, dup := byName[exposed]; dup {
			log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": spec.Name, "tool": tool.Name}).Warn("mcp gateway: skipping tool whose prefixed name collides with another")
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
	return tools, nil
}

// resolveTool maps an exposed name to the upstream tool name, refreshing the
// list once if the name is unknown (for example after a reconnect).
func (u *upstream) resolveTool(ctx context.Context, exposed string) (string, bool, error) {
	u.mu.Lock()
	original, ok := u.byName[exposed]
	u.mu.Unlock()
	if ok {
		return original, true, nil
	}
	u.mu.Lock()
	u.toolsStale = true
	u.mu.Unlock()
	if _, errList := u.listTools(ctx); errList != nil {
		return "", false, errList
	}
	u.mu.Lock()
	original, ok = u.byName[exposed]
	u.mu.Unlock()
	return original, ok, nil
}

// callTool forwards a call. A session the upstream no longer knows is replaced
// and the call retried once; the upstream never saw the first attempt.
func (u *upstream) callTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	u.mu.Lock()
	timeout := u.spec.Timeout
	u.mu.Unlock()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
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
	u.mu.Lock()
	defer u.mu.Unlock()
	return upstreamStatus{
		Name:            u.spec.Name,
		Transport:       u.spec.Transport,
		State:           u.state,
		ToolCount:       len(u.tools),
		ToolsFetchedAt:  timePtr(u.toolsAt),
		LastConnectedAt: timePtr(u.lastConnected),
		LastError:       u.lastErr,
		LastErrorAt:     timePtr(u.lastErrAt),
	}
}

func newClientTransport(spec upstreamSpec) (mcp.Transport, error) {
	switch spec.Transport {
	case transportStreamableHTTP:
		return &mcp.StreamableClientTransport{Endpoint: spec.URL, HTTPClient: newUpstreamHTTPClient(spec.Headers)}, nil
	case transportSSE:
		return &mcp.SSEClientTransport{Endpoint: spec.URL, HTTPClient: newUpstreamHTTPClient(spec.Headers)}, nil
	case transportStdio:
		cmd := exec.Command(spec.Command, spec.Args...)
		cmd.Env = append(os.Environ(), spec.Env...)
		cmd.Stderr = &stderrLogger{upstream: spec.Name}
		return &mcp.CommandTransport{Command: cmd}, nil
	default:
		return nil, fmt.Errorf("unknown transport %q", spec.Transport)
	}
}

// newUpstreamHTTPClient dials upstream MCP servers as request-serving traffic,
// the same role as provider inference: during an HA drain the platform fence
// lets in-flight tool calls reach their upstream (see helps/inference_dial.go).
// Only the dial is bounded; streams and calls are not.
func newUpstreamHTTPClient(headers map[string]string) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = helps.WithInferenceDial(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
	return &http.Client{Transport: &upstreamRoundTripper{base: base, headers: headers}}
}

type upstreamRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *upstreamRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = helps.WithInferenceEgress(req)
	if len(t.headers) > 0 {
		if req.Header == nil {
			req.Header = make(http.Header)
		} else {
			req.Header = req.Header.Clone()
		}
		for key, value := range t.headers {
			req.Header.Set(key, value)
		}
	}
	return t.base.RoundTrip(req)
}

// stderrLogger forwards a stdio upstream's stderr to the debug log.
type stderrLogger struct {
	upstream string
}

func (w *stderrLogger) Write(p []byte) (int, error) {
	if text := strings.TrimSpace(string(p)); text != "" {
		log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": w.upstream}).Debug(text)
	}
	return len(p), nil
}
