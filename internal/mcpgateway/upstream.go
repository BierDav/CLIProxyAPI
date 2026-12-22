package mcpgateway

import (
	"bytes"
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
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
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
	// closeGrace is how long a retiring connection may take to close before
	// its stdio process is killed, and again before close gives up.
	closeGrace = 2 * time.Second

	stateIdle         = "idle"
	stateConnected    = "connected"
	stateDisconnected = "disconnected"
	stateError        = "error"
	stateClosed       = "closed"
)

var (
	errUpstreamClosed = errors.New("upstream removed from configuration")
	errRefreshTimeout = errors.New("tools/list did not answer in time")
	errSessionExpired = errors.New("the upstream session expired, so the call did not run; the next request reconnects")
)

// exposedTool is an upstream tool under its client-facing name.
type exposedTool struct {
	tool     *mcp.Tool // copy with the exposed name
	original string
}

// upstream is the connection to one MCP server and its raw tool cache. It is
// shared by every configuration generation that reaches the server the same
// way; filters and timeouts live in the per-generation entry. A reload that
// changes how the server is reached replaces the whole upstream.
type upstream struct {
	id             string
	spec           upstreamSpec // connection settings; never changes
	life           context.Context
	cancel         context.CancelFunc
	killCtx        context.Context // canceling it kills every stdio process
	killAll        context.CancelFunc
	redact         *redactor
	transport      *http.Transport // nil for stdio
	refreshSem     chan struct{}
	connectTimeout time.Duration
	now            func() time.Time

	flight singleflight.Group

	// progress routes upstream progress notifications to the downstream
	// request that caused them, by the token the gateway put on the call.
	progress    sync.Map // string -> func(*mcp.ProgressNotificationParams)
	progressSeq atomic.Uint64

	mu             sync.Mutex
	session        *mcp.ClientSession
	killSession    context.CancelFunc // kills the current session's stdio process
	connectDone    chan struct{}      // closed when the connect in progress ends
	tools          []exposedTool      // every tool; filters apply per generation
	byName         map[string]string  // exposed name -> upstream tool name
	toolsAt        time.Time
	toolsStale     bool
	discovered     bool // the first discovery has been attempted
	refreshing     bool
	state          string
	protocol       string // revision negotiated by the current session
	lastErr        string
	lastErrAt      time.Time
	lastConnected  time.Time
	lastAttemptErr time.Time
	closed         bool
}

func newUpstream(spec upstreamSpec, connectTimeout time.Duration, refreshSem chan struct{}) *upstream {
	life, cancel := context.WithCancel(context.Background())
	killCtx, killAll := context.WithCancel(context.Background())
	u := &upstream{
		id:             spec.Name,
		spec:           spec,
		life:           life,
		cancel:         cancel,
		killCtx:        killCtx,
		killAll:        killAll,
		redact:         newRedactor(spec.secrets),
		refreshSem:     refreshSem,
		connectTimeout: connectTimeout,
		now:            time.Now,
		state:          stateIdle,
	}
	if spec.Transport == transportStreamableHTTP || spec.Transport == transportSSE {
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
// so a reload can keep the connection.
func sameConnection(a, b upstreamSpec) bool {
	return a.Transport == b.Transport && a.URL == b.URL && a.Command == b.Command && a.InferenceEgress == b.InferenceEgress && a.fingerprint == b.fingerprint &&
		reflect.DeepEqual(a.Headers, b.Headers) && reflect.DeepEqual(a.Args, b.Args) && reflect.DeepEqual(a.Env, b.Env)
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
// With kill set, its stdio process is killed too, which releases I/O blocked
// on a server that stopped reading.
func (u *upstream) dropSession(s *mcp.ClientSession, reason error, kill bool) {
	u.mu.Lock()
	if u.session != s {
		u.mu.Unlock()
		return
	}
	killSession := u.killSession
	u.session, u.killSession = nil, nil
	if !u.closed {
		u.state = stateDisconnected
		if reason != nil {
			u.lastErr = u.redact.error(reason)
			u.lastErrAt = u.now()
		}
	}
	u.mu.Unlock()
	if kill && killSession != nil {
		killSession()
	}
	go func() {
		_ = s.Close()
		if killSession != nil {
			killSession()
		}
	}()
}

// close retires the upstream. It cancels handshakes and calls in flight, then
// closes the session and waits for a connect in progress. A stdio process,
// even one still initializing, that has not exited within closeGrace is
// killed and reaped. close returns within about 2*closeGrace.
func (u *upstream) close() {
	u.cancel()
	u.mu.Lock()
	u.closed = true
	u.state = stateClosed
	session, connectDone := u.session, u.connectDone
	u.session, u.killSession = nil, nil
	u.mu.Unlock()
	if u.transport != nil {
		defer u.transport.CloseIdleConnections()
	}
	defer u.killAll()

	done := make(chan struct{})
	go func() {
		defer close(done)
		if session != nil {
			_ = session.Close()
		}
		if connectDone != nil {
			<-connectDone
		}
	}()
	select {
	case <-done:
		return
	case <-time.After(closeGrace):
	}
	if u.spec.Transport == transportStdio {
		log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id}).Warn("mcp gateway: stdio upstream did not close in time; killing it")
	}
	u.killAll()
	select {
	case <-done:
	case <-time.After(closeGrace):
		log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id}).Warn("mcp gateway: upstream connection did not close in time")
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
// upstream cancels it and waits for it, so a stdio child started here is
// always reaped before close returns.
func (u *upstream) connect() (*mcp.ClientSession, error) {
	u.mu.Lock()
	if s := u.session; s != nil {
		u.mu.Unlock()
		return s, nil
	}
	if u.closed {
		u.mu.Unlock()
		return nil, errUpstreamClosed
	}
	done := make(chan struct{})
	u.connectDone = done
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.connectDone = nil
		u.mu.Unlock()
		close(done)
	}()

	procCtx, killProc := context.WithCancel(u.killCtx)
	transport, errTransport := u.newClientTransport(procCtx)
	if errTransport != nil {
		killProc()
		u.recordAttemptError(errTransport)
		return nil, errTransport
	}
	// The SDK client tries the 2026-07-28 server/discover first and falls back
	// to the initialize handshake of 2025-03-26 through 2025-11-25. A legacy
	// upstream gets one shared session per replica, never tied to a
	// downstream client. It has no sampling or elicitation handler, so such
	// server-to-client requests are answered with an error.
	client := mcp.NewClient(&mcp.Implementation{Name: "cliproxy-mcp-gateway", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
			u.mu.Lock()
			u.toolsStale = true
			u.mu.Unlock()
		},
		// The SDK hands notifications to handlers asynchronously, so one
		// can run after the result it preceded. HTTP upstreams therefore
		// relay progress from the response stream itself (sseProgressTap);
		// this handler covers stdio on a best-effort basis.
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			if req != nil && (u.spec.Transport == transportStdio || u.spec.Transport == transportNative) {
				u.relayProgress(req.Params)
			}
		},
		LoggingMessageHandler: func(_ context.Context, req *mcp.LoggingMessageRequest) {
			if req != nil && req.Params != nil {
				log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id, "level": req.Params.Level}).Debug(u.redact.text(fmt.Sprint(req.Params.Data)))
			}
		},
	})
	ctx, cancel := context.WithTimeout(u.life, u.connectTimeout)
	defer cancel()
	// On failure the SDK closes the transport, which waits for a stdio child.
	session, errConnect := client.Connect(ctx, transport, nil)
	if errConnect != nil {
		killProc()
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
		killProc()
		_ = session.Close()
		return nil, errUpstreamClosed
	}
	u.session = session
	u.killSession = killProc
	u.state = stateConnected
	u.protocol = ""
	if result := session.InitializeResult(); result != nil {
		u.protocol = result.ProtocolVersion
	}
	u.lastConnected = u.now()
	// A new session may serve a different tool set.
	u.toolsStale = true
	u.mu.Unlock()

	go func() {
		errWait := session.Wait()
		if errWait == nil {
			errWait = errors.New("session ended")
		}
		u.dropSession(session, errWait, false)
	}()
	log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id, "transport": u.spec.Transport}).Info("mcp gateway: upstream connected")
	return session, nil
}

// relayProgress forwards an upstream progress notification to the downstream
// request that owns its token, if that request is still in flight.
func (u *upstream) relayProgress(params *mcp.ProgressNotificationParams) {
	if params == nil {
		return
	}
	if relay, ok := u.progress.Load(fmt.Sprint(params.ProgressToken)); ok {
		relay.(func(*mcp.ProgressNotificationParams))(params)
	}
}

// relayProgressEvent handles one SSE event from an HTTP upstream.
func (u *upstream) relayProgressEvent(data []byte) {
	if !bytes.Contains(data, []byte(`"notifications/progress"`)) {
		return
	}
	var msg struct {
		Method string                          `json:"method"`
		Params *mcp.ProgressNotificationParams `json:"params"`
	}
	if errUnmarshal := json.Unmarshal(data, &msg); errUnmarshal == nil && msg.Method == "notifications/progress" {
		u.relayProgress(msg.Params)
	}
}

func (u *upstream) recordAttemptError(err error) {
	u.mu.Lock()
	u.lastAttemptErr = u.now()
	u.mu.Unlock()
	u.recordError(err)
	log.WithFields(log.Fields{"component": "mcp-gateway", "upstream": u.id}).Warnf("mcp gateway: upstream unavailable: %s", u.redact.error(err))
}

// listTools returns every cached tool. A cached list is served at once and
// refreshed in the background when it is stale; only the very first
// discovery waits, and never longer than the connect timeout plus the grace.
func (u *upstream) listTools(ctx context.Context, ttl time.Duration) []exposedTool {
	u.mu.Lock()
	stale := u.toolsAt.IsZero() || u.toolsStale || u.now().Sub(u.toolsAt) >= ttl
	first := !u.discovered
	backoff := u.session == nil && u.now().Sub(u.lastAttemptErr) < reconnectBackoff
	u.mu.Unlock()

	switch {
	case stale && first:
		ch := u.flight.DoChan("list", func() (any, error) { return nil, u.refreshTools() })
		timer := time.NewTimer(u.connectTimeout + closeGrace)
		defer timer.Stop()
		select {
		case <-ch:
		case <-ctx.Done():
		case <-timer.C:
		}
	case stale && !backoff:
		u.refreshInBackground()
	}
	return u.cachedTools()
}

func (u *upstream) cachedTools() []exposedTool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.tools
}

// refreshInBackground starts one refresh, limited by the gateway-wide
// semaphore. refreshTools returns by its deadline even if the upstream's I/O
// is stuck, so a slot is never held longer than that.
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
		ch := u.flight.DoChan("list", func() (any, error) { return nil, u.refreshTools() })
		timer := time.NewTimer(u.connectTimeout + closeGrace)
		defer timer.Stop()
		select {
		case <-ch:
		case <-timer.C:
		case <-u.life.Done():
		}
	}()
}

// refreshTools fetches the full tool list within the connect timeout. If the
// upstream does not answer in time, the session is dropped and a stdio child
// killed: a write blocked on a server that stopped reading ignores contexts
// and would otherwise hold the SDK's write lock for good.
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

	type listResult struct {
		tools  []exposedTool
		byName map[string]string
		err    error
	}
	resultCh := make(chan listResult, 1)
	go func(current *mcp.ClientSession) {
		tools, byName, errList := u.fetchTools(ctx, current)
		// tools/list is idempotent: if a legacy upstream forgot the session,
		// re-initialize and list once more.
		if errors.Is(errList, mcp.ErrSessionMissing) {
			u.dropSession(current, errList, false)
			if fresh, errSession := u.getSession(ctx); errSession == nil {
				tools, byName, errList = u.fetchTools(ctx, fresh)
			}
		}
		resultCh <- listResult{tools, byName, errList}
	}(session)
	var res listResult
	select {
	case res = <-resultCh:
	case <-ctx.Done():
		res.err = errRefreshTimeout
		if u.life.Err() == nil {
			u.dropSession(session, res.err, true)
		}
	}
	if res.err != nil {
		u.mu.Lock()
		u.toolsStale = true
		u.mu.Unlock()
		if errors.Is(res.err, mcp.ErrConnectionClosed) || errors.Is(res.err, mcp.ErrSessionMissing) {
			u.dropSession(session, res.err, false)
		}
		if u.life.Err() == nil {
			u.recordError(res.err)
		}
		return res.err
	}
	u.mu.Lock()
	u.tools = res.tools
	u.byName = res.byName
	u.toolsAt = u.now()
	u.mu.Unlock()
	return nil
}

func (u *upstream) fetchTools(ctx context.Context, session *mcp.ClientSession) ([]exposedTool, map[string]string, error) {
	var tools []exposedTool
	byName := make(map[string]string)
	for tool, errTool := range session.Tools(ctx, nil) {
		if errTool != nil {
			return nil, nil, fmt.Errorf("tools/list: %w", errTool)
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
	return tools, byName, nil
}

// resolveTool maps an exposed name to the upstream tool name if visible
// allows it, refreshing the list once if the name is unknown (for example
// after a reconnect).
func (u *upstream) resolveTool(ctx context.Context, exposed string, visible func(string) bool) (string, bool, error) {
	lookup := func() (string, bool, bool) {
		u.mu.Lock()
		defer u.mu.Unlock()
		original, ok := u.byName[exposed]
		return original, ok && visible(original), ok
	}
	if original, ok, _ := lookup(); ok {
		return original, true, nil
	}
	if _, _, known := lookup(); known {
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
	original, ok, _ := lookup()
	if !ok && errRefresh != nil {
		return "", false, errRefresh
	}
	return original, ok, nil
}

// callTool forwards a call. It is never retried: a session the upstream no
// longer knows is dropped so that the next request re-initializes, and the
// caller gets a tool error. onProgress, if set, receives the call's progress.
func (u *upstream) callTool(ctx context.Context, params *mcp.CallToolParams, timeout time.Duration, onProgress func(*mcp.ProgressNotificationParams)) (*mcp.CallToolResult, error) {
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
	if onProgress != nil {
		token := fmt.Sprintf("cliproxy-%d", u.progressSeq.Add(1))
		params.SetProgressToken(token)
		u.progress.Store(token, onProgress)
		defer u.progress.Delete(token)
	}
	session, errSession := u.getSession(ctx)
	if errSession != nil {
		return nil, errSession
	}
	result, errCall := session.CallTool(ctx, params)
	if errCall == nil {
		if result.IsError {
			result = u.sanitizeErrorResult(result)
		}
		return result, nil
	}
	if u.life.Err() != nil {
		return nil, errUpstreamClosed
	}
	if errors.Is(errCall, mcp.ErrSessionMissing) {
		u.dropSession(session, errCall, false)
		return nil, errSessionExpired
	}
	if errors.Is(errCall, mcp.ErrConnectionClosed) {
		u.dropSession(session, errCall, false)
	}
	return nil, errCall
}

// sanitizeErrorResult redacts an upstream error result. Error text often
// carries request details such as the credentials the upstream was sent.
// Text is redacted; structured content is redacted through its JSON form and
// dropped if that fails; other content types are replaced by a note.
func (u *upstream) sanitizeErrorResult(result *mcp.CallToolResult) *mcp.CallToolResult {
	out := &mcp.CallToolResult{Meta: result.Meta, IsError: true}
	for _, content := range result.Content {
		switch c := content.(type) {
		case *mcp.TextContent:
			out.Content = append(out.Content, &mcp.TextContent{Text: u.redact.content(c.Text), Annotations: c.Annotations})
		default:
			out.Content = append(out.Content, &mcp.TextContent{Text: "[non-text error content removed]"})
		}
	}
	if result.StructuredContent != nil {
		if raw, errMarshal := json.Marshal(result.StructuredContent); errMarshal == nil {
			var cleaned any
			if errUnmarshal := json.Unmarshal([]byte(u.redact.content(string(raw))), &cleaned); errUnmarshal == nil {
				out.StructuredContent = cleaned
			}
		}
	}
	return out
}

// status is the upstream's view for the management status endpoint.
type upstreamStatus struct {
	Name            string     `json:"name"`
	Transport       string     `json:"transport"`
	State           string     `json:"state"`
	Protocol        string     `json:"protocol,omitempty"`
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

func (u *upstream) status(toolCount int) upstreamStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return upstreamStatus{
		Name:            u.id,
		Transport:       u.spec.Transport,
		State:           u.state,
		Protocol:        u.protocol,
		ToolCount:       toolCount,
		ToolsFetchedAt:  timePtr(u.toolsAt),
		LastConnectedAt: timePtr(u.lastConnected),
		LastError:       u.lastErr,
		LastErrorAt:     timePtr(u.lastErrAt),
	}
}

// newClientTransport builds the transport for one connection. A stdio child
// is started with procCtx: canceling it kills the child, race-free with its
// start, and the SDK's close reaps it.
func (u *upstream) newClientTransport(procCtx context.Context) (mcp.Transport, error) {
	spec := u.spec
	switch spec.Transport {
	case transportStreamableHTTP:
		client, errClient := u.newHTTPClient()
		if errClient != nil {
			return nil, errClient
		}
		return &mcp.StreamableClientTransport{Endpoint: spec.URL, HTTPClient: client}, nil
	case transportSSE:
		client, errClient := u.newHTTPClient()
		if errClient != nil {
			return nil, errClient
		}
		return &mcp.SSEClientTransport{Endpoint: spec.URL, HTTPClient: client}, nil
	case transportNative:
		serverTransport, clientTransport := nativeTransports()
		if _, errServe := spec.native().Connect(procCtx, serverTransport, nil); errServe != nil {
			return nil, fmt.Errorf("start native server: %w", errServe)
		}
		return clientTransport, nil
	case transportStdio:
		if spec.prepare != nil {
			if errPrepare := spec.prepare(); errPrepare != nil {
				return nil, fmt.Errorf("prepare server files: %w", errPrepare)
			}
		}
		cmd := exec.CommandContext(procCtx, spec.Command, spec.Args...)
		cmd.Env = append(os.Environ(), spec.Env...)
		cmd.Stderr = &stderrLogger{upstream: spec.Name, redact: u.redact}
		return &mcp.CommandTransport{Command: cmd, TerminateDuration: closeGrace}, nil
	default:
		return nil, fmt.Errorf("unknown transport %q", spec.Transport)
	}
}

// maxNativeMessageBytes caps one message to or from an in-process server. It
// leaves room for maxExpandedBytes of base64 plus the rest of the call.
const maxNativeMessageBytes = 2 * maxExpandedBytes

// nativeTransports connects a client and a server in memory, like
// mcp.NewInMemoryTransports, whose 16 MiB message limit is below what the
// upload refs of one call may expand to.
func nativeTransports() (server, client mcp.Transport) {
	serverConn, clientConn := net.Pipe()
	return &mcp.IOTransport{Reader: serverConn, Writer: serverConn, MaxLineLength: maxNativeMessageBytes},
		&mcp.IOTransport{Reader: clientConn, Writer: clientConn, MaxLineLength: maxNativeMessageBytes}
}

// newHTTPClient returns a client that only talks to the configured origin.
// Only the dial is bounded; streams and calls are not.
func (u *upstream) newHTTPClient() (*http.Client, error) {
	parsed, errParse := url.Parse(u.spec.URL)
	if errParse != nil {
		return nil, fmt.Errorf("invalid upstream url: %w", errParse)
	}
	return &http.Client{Transport: &upstreamRoundTripper{
		base:      u.transport,
		origin:    originOf(parsed),
		headers:   u.spec.Headers,
		inference: u.spec.InferenceEgress,
		life:      u.life,
		onEvent:   u.relayProgressEvent,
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
	onEvent   func(data []byte) // sees each SSE event before the SDK does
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
	body := resp.Body
	if t.onEvent != nil && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		body = &sseTap{ReadCloser: body, onEvent: t.onEvent}
	}
	resp.Body = &cancelOnClose{ReadCloser: body, release: func() { stop(); cancel() }}
	return resp, nil
}

// sseTap passes an SSE stream through unchanged and calls onEvent with the
// data of every complete event before returning the bytes that complete it.
// Events are therefore seen in stream order, ahead of any later event the
// reader parses from the same read.
type sseTap struct {
	io.ReadCloser
	onEvent func([]byte)
	line    []byte
	data    []byte
}

func (s *sseTap) Read(p []byte) (int, error) {
	n, err := s.ReadCloser.Read(p)
	for _, b := range p[:n] {
		if b != '\n' {
			s.line = append(s.line, b)
			continue
		}
		line := bytes.TrimSuffix(s.line, []byte("\r"))
		s.line = s.line[:0]
		switch {
		case len(line) == 0:
			if len(s.data) > 0 {
				s.onEvent(s.data)
				s.data = nil
			}
		case bytes.HasPrefix(line, []byte("data:")):
			if len(s.data) > 0 {
				s.data = append(s.data, '\n')
			}
			s.data = append(s.data, bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" "))...)
		}
	}
	return n, err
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
