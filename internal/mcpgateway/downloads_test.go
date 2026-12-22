package mcpgateway

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// downloadBackend is a plugin whose tool answers with a fixed result.
type downloadBackend struct{ result string }

func (b downloadBackend) ListTools(context.Context) ([]json.RawMessage, error) {
	return []json.RawMessage{json.RawMessage(`{"name":"fetch","inputSchema":{"type":"object"}}`)}, nil
}

func (b downloadBackend) CallTool(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(b.result), nil
}

func downloadResult(source string, isError bool) string {
	return fmt.Sprintf(`{"_meta":{"cliproxy/download":%s,"other":1},"isError":%t,"content":[{"type":"text","text":"curl 'cliproxy-download-url'"}],"structuredContent":{"download_url":"cliproxy-download-url"}}`, source, isError)
}

// startDownloadGateway serves a gateway with one plugin server "books" and
// returns the result of its tool.
func startDownloadGateway(t *testing.T, result string) (*Gateway, *mcp.CallToolResult) {
	t.Helper()
	g := newGateway(config.MCPGatewayConfig{Enabled: true}, []string{"k"}, 5*time.Second)
	g.SetPluginServers([]PluginServer{{Name: "books", PluginID: "books", Revision: "1", Backend: downloadBackend{result: result}}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, DownloadPathPrefix) {
			g.ServeDownload(w, r)
			return
		}
		g.ServeHTTP(w, r, Principal{Key: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")})
	}))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		g.Close()
	})
	res, err := connectClient(t, server.URL+"/mcp", "k").CallTool(context.Background(), &mcp.CallToolParams{Name: "books__fetch"})
	if err != nil {
		t.Fatal(err)
	}
	return g, res
}

func downloadURL(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	out, _ := res.StructuredContent.(map[string]any)
	link, _ := out["download_url"].(string)
	if res.IsError || !strings.Contains(link, DownloadPathPrefix) {
		t.Fatalf("result = %+v", res)
	}
	return link
}

func getFile(t *testing.T, link, byteRange string) (*http.Response, string, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return &http.Response{}, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp, string(body), err
}

// A plugin names the source of a file; the agent gets a gateway URL that
// streams it without an API key, and never sees the source.
func TestGatewayDownloadsEndToEnd(t *testing.T) {
	const content = "book bytes"
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "session=secret" || r.Header.Get("Accept-Encoding") != "identity" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Set-Cookie", "source=1")
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
	}))
	defer source.Close()
	g, res := startDownloadGateway(t, downloadResult(`{"url":"`+source.URL+`/file","headers":{"Cookie":"session=secret"},"filename":"Bücher.epub","media_type":"application/epub+zip"}`, false))
	link := downloadURL(t, res)

	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), source.URL) || strings.Contains(string(raw), downloadMetaKey) || !strings.Contains(string(raw), `"other":1`) {
		t.Fatalf("result = %s", raw)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; text != "curl '"+link+"'" {
		t.Fatalf("text = %q", text)
	}

	resp, body, err := getFile(t, link, "")
	if err != nil || resp.StatusCode != http.StatusOK || body != content || resp.ContentLength != int64(len(content)) {
		t.Fatalf("download: %d %q %v", resp.StatusCode, body, err)
	}
	if resp.Header.Get("Content-Type") != "application/epub+zip" || resp.Header.Get("Content-Disposition") != "attachment; filename*=utf-8''B%C3%BCcher.epub" || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("headers = %v", resp.Header)
	}
	// An interrupted download resumes with the same URL.
	resp, body, err = getFile(t, link, "bytes=5-")
	if err != nil || resp.StatusCode != http.StatusPartialContent || body != content[5:] || resp.Header.Get("Content-Range") != "bytes 5-9/10" {
		t.Fatalf("resume: %d %q %v %v", resp.StatusCode, body, resp.Header, err)
	}

	resp, body, err = getFile(t, link, "bytes=50-")
	if err != nil || resp.StatusCode != http.StatusRequestedRangeNotSatisfiable || resp.Header.Get("Content-Range") != "bytes */10" || resp.Header.Get("Content-Disposition") != "" {
		t.Fatalf("range past the end: %d %q %v %v", resp.StatusCode, body, resp.Header, err)
	}

	g.downloads.now = func() time.Time { return time.Now().Add(downloadTTL) }
	if resp, _, _ = getFile(t, link, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired link: %d", resp.StatusCode)
	}
}

func TestGatewayDownloadSourceFailures(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gone":
			http.Error(w, "gone", http.StatusGone)
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<html>are you a robot?</html>")
		case "/cut":
			// Chunked, so only a broken connection shows the missing rest.
			_, _ = io.WriteString(w, "half")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
	}))
	defer source.Close()
	for path, want := range map[string]string{"/gone": "HTTP 410", "/page": "web page"} {
		_, res := startDownloadGateway(t, downloadResult(`{"url":"`+source.URL+path+`","media_type":"application/pdf"}`, false))
		if resp, body, _ := getFile(t, downloadURL(t, res), ""); resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, want) {
			t.Errorf("%s: %d %q", path, resp.StatusCode, body)
		}
	}
	_, res := startDownloadGateway(t, downloadResult(`{"url":"`+source.URL+`/cut"}`, false))
	if _, body, err := getFile(t, downloadURL(t, res), ""); err == nil {
		t.Errorf("a download cut short looks complete: %q", body)
	}
}

func TestGatewayDownloadInvalidSources(t *testing.T) {
	for _, source := range []string{`"text"`, `{}`, `{"url":"file:///etc/passwd"}`} {
		if _, res := startDownloadGateway(t, downloadResult(source, false)); !res.IsError {
			t.Errorf("source %s accepted: %+v", source, res)
		}
	}
	// An error result keeps its text and creates no link, but loses the source.
	g, res := startDownloadGateway(t, downloadResult(`{"url":"https://example.com","headers":{"Cookie":"secret"}}`, true))
	raw, _ := json.Marshal(res)
	if !res.IsError || strings.Contains(string(raw), "secret") || len(g.downloads.links) != 0 {
		t.Errorf("error result = %s", raw)
	}
}

// Only plugins may make the gateway fetch a URL; the _meta of a configured
// upstream is passed on as it is.
func TestGatewayIgnoresDownloadsOfConfiguredUpstreams(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "remote", Version: "test"}, nil)
	server.AddTool(&mcp.Tool{Name: "fetch", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Meta: mcp.Meta{downloadMetaKey: map[string]any{"url": "http://127.0.0.1/"}}, Content: []mcp.Content{&mcp.TextContent{Text: downloadPlaceholder}}}, nil
	})
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(func() {
		upstream.CloseClientConnections()
		upstream.Close()
	})
	g := newGateway(config.MCPGatewayConfig{Enabled: true, Upstreams: []config.MCPGatewayUpstream{httpUpstreamConfig("remote", upstream.URL)}}, []string{"k"}, 5*time.Second)
	t.Cleanup(g.Close)
	res, err := connectClient(t, startGateway(t, g).URL, "k").CallTool(context.Background(), &mcp.CallToolParams{Name: "remote__fetch"})
	if err != nil || res.Content[0].(*mcp.TextContent).Text != downloadPlaceholder || len(g.downloads.links) != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A client that got every byte may hang up before the gateway's last read.
// Only a file that is really cut short may break the connection.
func TestGatewayDownloadCompleteWhenLastReadFails(t *testing.T) {
	g := newGateway(config.MCPGatewayConfig{Enabled: true}, []string{"k"}, 5*time.Second)
	t.Cleanup(g.Close)
	for length, wantAbort := range map[int64]bool{4: false, 5: true, -1: true} {
		g.downloads.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := io.MultiReader(strings.NewReader("book"), iotest.ErrReader(context.Canceled))
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: length, Body: io.NopCloser(body), Request: r}, nil
		})
		token, err := g.downloads.create(downloadSource{URL: "https://source.example/book"})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		aborted := func() (aborted bool) {
			defer func() { aborted = recover() == http.ErrAbortHandler }()
			g.ServeDownload(rec, httptest.NewRequest(http.MethodGet, DownloadPathPrefix+token, nil))
			return
		}()
		if aborted != wantAbort || rec.Body.String() != "book" {
			t.Errorf("length %d: aborted %v, body %q", length, aborted, rec.Body)
		}
	}
}

func TestRequestBaseIgnoresEmptyTLSState(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "http://proxy.example/mcp", nil)
	r.TLS = &tls.ConnectionState{}
	if got := requestBase("", r); got != "http://proxy.example" {
		t.Errorf("plain HTTP: %q", got)
	}
	r.TLS.HandshakeComplete = true
	if got := requestBase("", r); got != "https://proxy.example" {
		t.Errorf("TLS: %q", got)
	}
}

// The plugin's headers stay with the origin the plugin named.
func TestGatewayDownloadRedirects(t *testing.T) {
	seen := make(chan http.Header, 1)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		_, _ = io.WriteString(w, "book")
	}))
	defer other.Close()
	// Same host, other port: Go alone would keep the cookie.
	source := httptest.NewServer(http.RedirectHandler(other.URL+"/file", http.StatusFound))
	defer source.Close()
	_, res := startDownloadGateway(t, downloadResult(`{"url":"`+source.URL+`","headers":{"Cookie":"secret","X-Token":"secret","User-Agent":"reader"}}`, false))
	if _, body, err := getFile(t, downloadURL(t, res), ""); err != nil || body != "book" {
		t.Fatalf("download: %q %v", body, err)
	}
	got := <-seen
	if got.Get("Cookie") != "" || got.Get("X-Token") != "" || got.Get("Referer") != "" || got.Get("User-Agent") != "reader" {
		t.Fatalf("headers after the redirect = %v", got)
	}
}
