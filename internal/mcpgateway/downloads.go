package mcpgateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	log "github.com/sirupsen/logrus"
)

// File downloads are the counterpart of the uploads: a plugin tool names the
// place of a file instead of returning its bytes, and the agent fetches it
// from the gateway with curl. The gateway streams the file from its source and
// never stores it, so there is no size limit, and the source URL and its
// credentials never reach the agent.
//
// The plugin puts a downloadSource under downloadMetaKey in the result's _meta
// and writes downloadPlaceholder wherever the URL belongs in the result.
//
// Links live in memory on the active replica: a failover loses them, and the
// agent calls the tool again.

const (
	// DownloadPathPrefix is where download URLs point: DownloadPathPrefix + token.
	DownloadPathPrefix = "/mcp/downloads/"

	downloadMetaKey     = "cliproxy/download"
	downloadPlaceholder = "cliproxy-download-url"

	maxDownloadLinks = 1024
	downloadTTL      = time.Hour
)

// downloadSource is where a plugin says a file is.
type downloadSource struct {
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
	Filename  string            `json:"filename,omitempty"`
	MediaType string            `json:"media_type,omitempty"`

	expires time.Time
}

// downloads holds the live download links by token.
type downloads struct {
	now    func() time.Time
	client *http.Client

	mu    sync.Mutex
	links map[string]downloadSource
}

func newDownloads() *downloads {
	// Only dialing is bounded (by the default transport); streams are not.
	client := &http.Client{CheckRedirect: checkDownloadRedirect}
	return &downloads{now: time.Now, client: client, links: map[string]downloadSource{}}
}

// checkDownloadRedirect sends the plugin's headers only to the origin the
// plugin named. Go keeps cookies for subdomains and on a downgrade to http,
// and tells the next host the source URL as Referer.
func checkDownloadRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	req.Header.Del("Referer")
	if originOf(req.URL) == originOf(via[0].URL) {
		return nil
	}
	for name := range req.Header {
		switch name {
		case "User-Agent", "Accept-Encoding", "Range", "If-Range":
		default:
			delete(req.Header, name)
		}
	}
	return nil
}

func (d *downloads) create(source downloadSource) (string, error) {
	parsed, err := url.Parse(source.URL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return "", errors.New("the plugin returned an invalid download address")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	for token, link := range d.links {
		if !now.Before(link.expires) {
			delete(d.links, token)
		}
	}
	if len(d.links) >= maxDownloadLinks {
		return "", errors.New("too many live download links; wait for older ones to expire")
	}
	token := randomToken(32)
	source.expires = now.Add(downloadTTL)
	d.links[token] = source
	return token, nil
}

func (d *downloads) get(token string) (downloadSource, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	link, ok := d.links[token]
	if !ok || !d.now().Before(link.expires) {
		return downloadSource{}, false
	}
	return link, true
}

// linkDownload turns the download source in a plugin's result into a download
// URL. It always removes the source, which may carry credentials.
func (g *Gateway) linkDownload(ctx context.Context, result *mcp.CallToolResult) *mcp.CallToolResult {
	if result == nil {
		return nil
	}
	raw, ok := result.Meta[downloadMetaKey]
	if !ok {
		return result
	}
	delete(result.Meta, downloadMetaKey)
	if result.IsError {
		return result
	}
	base, ok := uploadBase(ctx)
	if !ok {
		return toolError("the gateway cannot tell its own address; set mcp-gateway.public-url")
	}
	var source downloadSource
	data, err := json.Marshal(raw)
	if err == nil {
		err = json.Unmarshal(data, &source)
	}
	if err != nil {
		return toolError("the plugin returned an invalid download")
	}
	if data, err = json.Marshal(result); err != nil {
		return toolError("the plugin returned an invalid result")
	}
	token, err := g.downloads.create(source)
	if err != nil {
		return toolError(err.Error())
	}
	// uploadBase and the token contain no character that JSON escapes.
	data = bytes.ReplaceAll(data, []byte(downloadPlaceholder), []byte(base+DownloadPathPrefix+token))
	var linked mcp.CallToolResult
	if err = json.Unmarshal(data, &linked); err != nil {
		return toolError("the plugin returned an invalid result")
	}
	return &linked
}

// ServeDownload streams the file of a download URL from its source. The token
// in the path is the only credential: it is random and expires. It works more
// than once, so an interrupted download can be resumed with a Range request.
func (g *Gateway) ServeDownload(w http.ResponseWriter, r *http.Request) {
	source, ok := g.downloads.get(strings.TrimPrefix(r.URL.Path, DownloadPathPrefix))
	if !ok {
		http.Error(w, "unknown or expired download URL; call the tool again", http.StatusNotFound)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, source.URL, nil)
	if err != nil {
		http.Error(w, "invalid download address", http.StatusBadGateway)
		return
	}
	for name, value := range source.Headers {
		req.Header.Set(name, value)
	}
	// Without this the transport unpacks gzip and loses the length.
	req.Header.Set("Accept-Encoding", "identity")
	for _, name := range []string{"Range", "If-Range"} {
		if value := r.Header.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := g.downloads.client.Do(req)
	if err != nil {
		// The error text would name the source URL.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		log.WithField("component", "mcp-gateway").Warnf("mcp gateway: download source failed: %v", err)
		http.Error(w, "the source of the file did not answer; try again", http.StatusBadGateway)
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithField("component", "mcp-gateway").Debugf("close download source: %v", errClose)
		}
	}()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	case http.StatusRequestedRangeNotSatisfiable:
		if value := resp.Header.Get("Content-Range"); value != "" {
			w.Header().Set("Content-Range", value)
		}
		http.Error(w, "the requested range is outside the file", http.StatusRequestedRangeNotSatisfiable)
		return
	default:
		http.Error(w, fmt.Sprintf("the source of the file answered HTTP %d; call the tool again for a new URL", resp.StatusCode), http.StatusBadGateway)
		return
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if source.MediaType != "" && source.MediaType != mediaType && (mediaType == "text/html" || mediaType == "application/json") {
		http.Error(w, "the source answered with a web page instead of the file; call the tool again for a new URL", http.StatusBadGateway)
		return
	}
	header := w.Header()
	for _, name := range []string{"Content-Type", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if value := resp.Header.Get(name); value != "" {
			header.Set(name, value)
		}
	}
	if source.MediaType != "" && mediaType != "multipart/byteranges" {
		header.Set("Content-Type", source.MediaType)
	}
	if resp.ContentLength >= 0 {
		header.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	disposition := "attachment"
	if source.Filename != "" {
		if value := mime.FormatMediaType("attachment", map[string]string{"filename": source.Filename}); value != "" {
			disposition = value
		}
	}
	header.Set("Content-Disposition", disposition)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	// A client that has every byte may hang up before the last read, which then
	// fails; that is a complete download.
	n, err := io.Copy(w, resp.Body)
	if err == nil || n == resp.ContentLength {
		return
	}
	log.WithField("component", "mcp-gateway").Debugf("mcp gateway: download interrupted: %v", err)
	if r.Context().Err() == nil {
		// Break the connection, so a file cut short never looks complete.
		panic(http.ErrAbortHandler)
	}
}
