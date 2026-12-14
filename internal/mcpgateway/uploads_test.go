package mcpgateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// startDumpUpstream serves a tool that answers with its raw arguments.
func startDumpUpstream(t *testing.T) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "files", Version: "test"}, nil)
	server.AddTool(&mcp.Tool{Name: "dump", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(req.Params.Arguments)}}}, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(func() {
		httpServer.CloseClientConnections()
		httpServer.Close()
	})
	return httpServer.URL
}

func putFile(t *testing.T, url string, data []byte) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp, body
}

// An agent gets an upload URL from the gateway's tool, sends the file without
// an API key, and passes the ref; the upstream receives the file's base64
// wherever the ref was.
func TestGatewayUploadsEndToEnd(t *testing.T) {
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("files", startDumpUpstream(t))}}, []string{"k"}, 5*time.Second)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, UploadPathPrefix) {
			g.ServeUpload(w, r)
			return
		}
		g.ServeHTTP(w, r, Principal{Key: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")})
	}))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		g.Close()
	})
	session := connectClient(t, server.URL+"/mcp", "k")
	ctx := context.Background()
	var res *mcp.CallToolResult

	list, err := session.ListTools(ctx, nil)
	if err != nil || list.Tools[len(list.Tools)-1].Name != uploadToolName {
		t.Fatalf("tools/list: %v", err)
	}
	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: uploadToolName, Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("upload tool: %v %+v", err, res)
	}
	out, _ := res.StructuredContent.(map[string]any)
	uploadURL, _ := out["upload_url"].(string)
	if !strings.HasPrefix(uploadURL, server.URL+UploadPathPrefix) {
		t.Fatalf("upload_url = %q", uploadURL)
	}

	file := bytes.Repeat([]byte("%PDF-1.7 \x00\xff"), 60000) // ~600 KB, binary
	resp, body := putFile(t, uploadURL, file)
	ref, _ := body["ref"].(string)
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(ref, uploadRefPrefix) || body["size"] != float64(len(file)) {
		t.Fatalf("upload: %d %v", resp.StatusCode, body)
	}
	if resp, _ = putFile(t, uploadURL, []byte("again")); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second upload to the same URL: %d", resp.StatusCode)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "files__dump", Arguments: map[string]any{
		"body_base64": ref,
		"attachments": []any{map[string]any{"filename": "a.pdf", "content": ref}},
		"caption":     "see " + ref,
	}})
	if err != nil || res.IsError {
		t.Fatalf("dump: %v %+v", err, res)
	}
	var got struct {
		Body        string `json:"body_base64"`
		Attachments []struct {
			Content string `json:"content"`
		} `json:"attachments"`
		Caption string `json:"caption"`
	}
	if err = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &got); err != nil {
		t.Fatal(err)
	}
	want := base64.StdEncoding.EncodeToString(file)
	if got.Body != want || len(got.Attachments) != 1 || got.Attachments[0].Content != want {
		t.Fatalf("the ref was not replaced (body %d bytes)", len(got.Body))
	}
	// Only whole values are refs; text that mentions one stays as it is.
	if got.Caption != "see "+ref {
		t.Fatalf("caption = %q", got.Caption)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "files__dump", Arguments: map[string]any{"body_base64": uploadRefPrefix + "nope"}})
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "unknown or expired") {
		t.Fatalf("unknown ref: %v %+v", err, res)
	}
}

func TestUploadsExpireAndLimits(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	u := newUploads()
	u.now = func() time.Time { return now }

	if err := u.claim("missing"); err != errUnknownUpload {
		t.Fatalf("unknown token: %v", err)
	}
	token, _, err := u.create()
	if err != nil {
		t.Fatal(err)
	}
	if err = u.claim(token); err != nil {
		t.Fatal(err)
	}
	if err = u.claim(token); err != errUnknownUpload {
		t.Fatalf("second claim of one token: %v", err)
	}
	stored := []byte("data")
	if err = u.reserve(cap(stored)); err != nil {
		t.Fatal(err)
	}
	ref, _ := u.store(stored)
	if data, ok := u.get(ref); !ok || string(data) != "data" {
		t.Fatalf("get = %q %v", data, ok)
	}

	// The memory cap holds before a buffer grows: reservations count.
	if err = u.reserve(maxStoredUploadBytes); err != errUploadFull {
		t.Fatalf("over the memory cap: %v", err)
	}
	if err = u.reserve(10); err != nil {
		t.Fatalf("reserve after a refused one: %v", err)
	}
	u.release(10)

	stale, _, _ := u.create()
	now = now.Add(uploadTTL)
	if _, ok := u.get(ref); ok {
		t.Fatal("file still there after its TTL")
	}
	if err = u.claim(stale); err != errUnknownUpload {
		t.Fatalf("expired upload URL: %v", err)
	}
	if u.used != 0 {
		t.Fatalf("used = %d after expiry", u.used)
	}

	// Arguments without refs are passed through byte for byte.
	raw := json.RawMessage(`{"a": [1, 2], "b": "text"}`)
	if got, errResolve := u.resolve(raw); errResolve != nil || string(got) != string(raw) {
		t.Fatalf("resolve without refs = %s %v", got, errResolve)
	}
}

// A small call that repeats a ref cannot expand into an unbounded payload.
func TestUploadsExpansionCap(t *testing.T) {
	u := newUploads()
	size := maxUploadBytes / 2
	if err := u.reserve(size); err != nil {
		t.Fatal(err)
	}
	ref, _ := u.store(make([]byte, size))
	one := `"` + ref + `"`
	if _, err := u.resolve(json.RawMessage(`{"a":` + one + `}`)); err != nil {
		t.Fatalf("one ref: %v", err)
	}
	if _, err := u.resolve(json.RawMessage(`{"a":[` + strings.Repeat(one+",", 4) + one + `]}`)); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("repeated ref: %v", err)
	}
}

func TestUploadBase(t *testing.T) {
	for raw, want := range map[string]string{
		"https://ai.example.at":        "https://ai.example.at",
		"https://ai.example.at/proxy/": "https://ai.example.at/proxy",
		"http://127.0.0.1:8317":        "http://127.0.0.1:8317",
		"https://evil'host":            "",
		"https://a.example/x';rm -rf ": "",
		"javascript:alert(1)":          "",
		"https://user@ai.example.at":   "",
		"":                             "",
	} {
		got, ok := uploadBase(context.WithValue(context.Background(), baseURLKey{}, raw))
		if got != want || ok != (want != "") {
			t.Errorf("uploadBase(%q) = %q %v, want %q", raw, got, ok, want)
		}
	}
}

func TestUploadUpstreamNameIsReserved(t *testing.T) {
	out, errs := normalizeSettings(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("Gateway", "http://127.0.0.1:1")}}, nil)
	if len(out.upstreams) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), "reserved") {
		t.Fatalf("upstreams %d, errs %v", len(out.upstreams), errs)
	}
}

// stallingBody sends first, then blocks until stop is closed, like a client
// whose connection hangs part-way through an upload.
type stallingBody struct {
	first   []byte
	stalled chan struct{}
	stop    chan struct{}
}

func (b *stallingBody) Read(p []byte) (int, error) {
	if len(b.first) > 0 {
		n := copy(p, b.first)
		b.first = b.first[n:]
		return n, nil
	}
	close(b.stalled)
	<-b.stop
	return 0, io.ErrUnexpectedEOF
}

// An upload that stalls part-way holds only the bytes it has sent, not the
// size it announced, so it does not lock other uploads out of the memory cap.
func TestStalledUploadHoldsOnlyReceivedBytes(t *testing.T) {
	g := newGateway(config.MCPGatewayConfig{Enabled: true}, []string{"k"}, 5*time.Second)
	t.Cleanup(g.Close)
	token, _, err := g.uploads.create()
	if err != nil {
		t.Fatal(err)
	}
	body := &stallingBody{first: make([]byte, 1000), stalled: make(chan struct{}), stop: make(chan struct{})}
	req := httptest.NewRequest(http.MethodPut, UploadPathPrefix+token, body)
	req.ContentLength = maxUploadBytes
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		g.ServeUpload(rec, req)
		close(done)
	}()
	unblock := sync.OnceFunc(func() { close(body.stop) })
	t.Cleanup(func() {
		unblock()
		<-done
	})
	select {
	case <-body.stalled:
	case <-done:
		t.Fatalf("the handler returned before the body stalled: %d %s", rec.Code, rec.Body)
	}

	g.uploads.mu.Lock()
	used := g.uploads.used
	g.uploads.mu.Unlock()
	if used < 1000 || used > 2000 {
		t.Fatalf("a stalled upload holds %d bytes for the 1000 it sent", used)
	}
	if err = g.uploads.reserve(maxStoredUploadBytes - used); err != nil {
		t.Fatalf("the rest of the memory cap is not free: %v", err)
	}
	g.uploads.release(maxStoredUploadBytes - used)

	unblock()
	<-done
	if rec.Code != http.StatusBadRequest || g.uploads.used != 0 {
		t.Fatalf("broken upload: status %d, used %d", rec.Code, g.uploads.used)
	}
}

// unreadBody fails the test if the handler reads it.
type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("the body was read")
	return 0, io.EOF
}

// An upload whose announced size does not fit is refused before its body is
// read, and one that sends more than it may is refused without keeping bytes.
func TestUploadSizeRefusals(t *testing.T) {
	g := newGateway(config.MCPGatewayConfig{Enabled: true}, []string{"k"}, 5*time.Second)
	t.Cleanup(g.Close)
	serve := func(body io.Reader, length int64) int {
		token, _, err := g.uploads.create()
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPut, UploadPathPrefix+token, body)
		req.ContentLength = length
		rec := httptest.NewRecorder()
		g.ServeUpload(rec, req)
		return rec.Code
	}
	if err := g.uploads.reserve(maxStoredUploadBytes - 512); err != nil {
		t.Fatal(err)
	}
	if code := serve(unreadBody{t}, 513); code != http.StatusInsufficientStorage {
		t.Fatalf("announced size over the cap: %d", code)
	}
	if code := serve(strings.NewReader(strings.Repeat("x", 513)), -1); code != http.StatusInsufficientStorage {
		t.Fatalf("unannounced size over the cap: %d", code)
	}
	// A body that fits exactly is taken, with its announced size or without.
	if code := serve(strings.NewReader(strings.Repeat("x", 511)), 511); code != http.StatusCreated {
		t.Fatalf("exact fit: %d", code)
	}
	g.uploads.files = map[string]*storedUpload{}
	g.uploads.used = maxStoredUploadBytes - 512
	if code := serve(strings.NewReader(strings.Repeat("x", 10)), -1); code != http.StatusCreated {
		t.Fatalf("small unannounced body: %d", code)
	}
	g.uploads.files = map[string]*storedUpload{}
	g.uploads.used = 0
	if code := serve(strings.NewReader(""), 0); code != http.StatusBadRequest {
		t.Fatalf("empty body: %d", code)
	}
	if code := serve(strings.NewReader(""), -1); code != http.StatusBadRequest {
		t.Fatalf("empty unannounced body: %d", code)
	}
	if code := serve(bytes.NewReader(make([]byte, maxUploadBytes+1)), -1); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("unannounced body over the size limit: %d", code)
	}
	if g.uploads.used != 0 {
		t.Fatalf("used = %d after refused uploads", g.uploads.used)
	}
}
