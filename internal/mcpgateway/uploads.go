package mcpgateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	log "github.com/sirupsen/logrus"
)

// File uploads let an agent hand a local file to any tool without writing its
// bytes into a tool call: a model cannot emit hundreds of kilobytes of base64,
// and the MCP endpoint takes at most 4 MiB per request. The agent asks
// gateway__upload_file for a one-time URL, sends the file there (curl
// --upload-file), and passes the returned ref wherever a tool expects base64
// file content. callTool puts the file's base64 in place of every argument
// string that equals a ref before it calls the upstream.
//
// Files live in memory on the active replica: a failover loses them, and the
// agent uploads again.

const (
	// UploadPathPrefix is where upload URLs point: UploadPathPrefix + token.
	UploadPathPrefix = "/mcp/uploads/"
	// uploadToolName is the gateway's own tool that hands out upload URLs.
	uploadToolName = uploadUpstream + toolSeparator + "upload_file"
	// uploadUpstream is the prefix of the gateway's own tools; no upstream may
	// use it.
	uploadUpstream = "gateway"
	// uploadRefPrefix starts every ref.
	uploadRefPrefix = "cliproxy-upload:"

	maxUploadBytes = 32 << 20
	// maxExpandedBytes caps the base64 one call's refs expand to.
	maxExpandedBytes = 64 << 20
	// maxStoredUploadBytes caps the memory all live uploads may use.
	maxStoredUploadBytes = 128 << 20
	// maxPendingUploads caps the upload URLs not used yet.
	maxPendingUploads = 256
	uploadTTL         = time.Hour
)

type storedUpload struct {
	data    []byte
	expires time.Time
}

// uploads holds upload URLs not used yet (token to expiry) and uploaded files
// (by ref).
type uploads struct {
	now func() time.Time

	mu      sync.Mutex
	pending map[string]time.Time
	files   map[string]*storedUpload
	// used counts the capacity of stored files' buffers and of those uploads
	// in progress read into, so the memory cap holds before a buffer grows.
	used int
}

func newUploads() *uploads {
	return &uploads{now: time.Now, pending: map[string]time.Time{}, files: map[string]*storedUpload{}}
}

// sweepLocked drops expired upload URLs and files.
func (u *uploads) sweepLocked(now time.Time) {
	for token, expires := range u.pending {
		if !now.Before(expires) {
			delete(u.pending, token)
		}
	}
	for ref, f := range u.files {
		if !now.Before(f.expires) {
			u.used -= cap(f.data)
			delete(u.files, ref)
		}
	}
}

// create returns a token for one upload.
func (u *uploads) create() (string, time.Time, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	u.sweepLocked(now)
	if len(u.pending) >= maxPendingUploads {
		return "", time.Time{}, errors.New("too many unused upload URLs; use or let them expire first")
	}
	token := randomToken(32)
	expires := now.Add(uploadTTL)
	u.pending[token] = expires
	return token, expires, nil
}

var (
	errUnknownUpload = errors.New("unknown, used or expired upload URL")
	// errUploadFull reports that the uploads would use more memory than
	// allowed.
	errUploadFull = errors.New("the gateway holds too many uploaded files; wait for older uploads to expire")
)

// claim uses up token. Every request that reaches the upload handler with a
// live token uses it up, whatever the outcome, so an upload path that an access
// log records is never usable again.
func (u *uploads) claim(token string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sweepLocked(u.now())
	if _, ok := u.pending[token]; !ok {
		return errUnknownUpload
	}
	delete(u.pending, token)
	return nil
}

// fits reports whether n more bytes would stay under the memory cap. It
// reserves nothing; it only refuses an announced size early.
func (u *uploads) fits(n int) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.used+n <= maxStoredUploadBytes
}

// reserve counts n bytes against the memory cap before they are kept.
func (u *uploads) reserve(n int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.used+n > maxStoredUploadBytes {
		return errUploadFull
	}
	u.used += n
	return nil
}

// release gives back the bytes a failed upload had reserved.
func (u *uploads) release(n int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.used -= n
}

// errUploadTooLarge reports a body longer than maxUploadBytes.
var errUploadTooLarge = fmt.Errorf("the file is larger than %d bytes", maxUploadBytes)

// read reads an upload body straight into the buffer it keeps, and reserves
// each growth of that buffer before making it. An upload thus holds about the
// bytes it has sent, never the size it announced: one that stalls part-way
// blocks no memory it does not use, and the gateway needs no read timeout on
// the open connection. limit is the announced size, or maxUploadBytes; the
// buffer never grows past limit+1. On error nothing stays reserved.
func (u *uploads) read(body io.Reader, limit int) (data []byte, err error) {
	defer func() {
		if err != nil {
			u.release(cap(data))
			data = nil
		}
	}()
	for {
		if len(data) == cap(data) {
			// Room for one byte past the limit tells a body that is too large.
			grow := min(max(cap(data)/2, 512), limit+1-cap(data))
			if err = u.reserve(grow); err != nil {
				return data, err
			}
			next := make([]byte, len(data), cap(data)+grow)
			copy(next, data)
			data = next
		}
		n, errRead := body.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		switch {
		case len(data) > limit:
			return data, errUploadTooLarge
		case errRead == io.EOF:
			return data, nil
		case errRead != nil:
			return data, errRead
		}
	}
}

// store keeps data, whose capacity read has reserved, and returns its ref.
func (u *uploads) store(data []byte) (string, time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	ref := uploadRefPrefix + randomToken(18)
	expires := u.now().Add(uploadTTL)
	u.files[ref] = &storedUpload{data: data, expires: expires}
	return ref, expires
}

// get returns the bytes of an uploaded file.
func (u *uploads) get(ref string) ([]byte, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sweepLocked(u.now())
	f, ok := u.files[ref]
	if !ok {
		return nil, false
	}
	return f.data, true
}

// resolve replaces every string in the call arguments that equals a ref with
// the file's base64. Arguments without refs are returned unchanged.
func (u *uploads) resolve(raw json.RawMessage) (json.RawMessage, error) {
	if !bytes.Contains(raw, []byte(uploadRefPrefix)) {
		return raw, nil
	}
	type hit struct{ path, ref string }
	var hits []hit
	var walk func(r ojson.Result, path string)
	walk = func(r ojson.Result, path string) {
		join := func(comp string) string {
			if path == "" {
				return comp
			}
			return path + "." + comp
		}
		switch {
		case r.IsObject():
			r.ForEach(func(key, value ojson.Result) bool {
				walk(value, join(ojson.Escape(key.String())))
				return true
			})
		case r.IsArray():
			for i, value := range r.Array() {
				walk(value, join(strconv.Itoa(i)))
			}
		case r.Type == ojson.String && strings.HasPrefix(r.String(), uploadRefPrefix):
			hits = append(hits, hit{path: path, ref: r.String()})
		}
	}
	walk(ojson.ParseBytes(raw), "")
	if len(hits) == 0 {
		return raw, nil
	}
	files := make([][]byte, len(hits))
	expanded := 0
	for i, h := range hits {
		data, ok := u.get(h.ref)
		if !ok {
			return nil, fmt.Errorf("%s is unknown or expired; upload the file again with %s", h.ref, uploadToolName)
		}
		files[i] = data
		expanded += base64.StdEncoding.EncodedLen(len(data))
		if expanded > maxExpandedBytes {
			return nil, fmt.Errorf("the files in this call are larger than %d bytes of base64 together", maxExpandedBytes)
		}
	}
	doc := ojson.NewDoc(raw)
	for i, h := range hits {
		if err := doc.Set(h.path, base64.StdEncoding.EncodeToString(files[i])); err != nil {
			return nil, fmt.Errorf("insert the upload at %s: %w", h.path, err)
		}
	}
	return doc.Bytes(), nil
}

// ServeUpload receives a file for an upload URL. The token in the path is the
// only credential: it is random, works once and expires.
func (g *Gateway) ServeUpload(w http.ResponseWriter, r *http.Request) {
	if err := g.uploads.claim(strings.TrimPrefix(r.URL.Path, UploadPathPrefix)); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	// From here on the upload URL is used up; a failed upload needs a new one.
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		w.Header().Set("Allow", "PUT, POST")
		http.Error(w, "use PUT or POST with the file as the body; get a new upload URL", http.StatusMethodNotAllowed)
		return
	}
	if r.ContentLength > maxUploadBytes {
		http.Error(w, fmt.Sprintf("the file is larger than %d bytes; get a new upload URL for a smaller file", maxUploadBytes), http.StatusRequestEntityTooLarge)
		return
	}
	// An announced size bounds the buffer, and one that cannot fit is refused
	// before the body is read.
	limit := maxUploadBytes
	if r.ContentLength >= 0 {
		limit = int(r.ContentLength)
	}
	if r.ContentLength >= 0 && !g.uploads.fits(limit+1) {
		http.Error(w, errUploadFull.Error()+"; then get a new upload URL", http.StatusInsufficientStorage)
		return
	}
	data, err := g.uploads.read(r.Body, limit)
	switch {
	case errors.Is(err, errUploadTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	case errors.Is(err, errUploadFull):
		http.Error(w, err.Error()+"; then get a new upload URL", http.StatusInsufficientStorage)
		return
	case err != nil:
		http.Error(w, "could not read the file", http.StatusBadRequest)
		return
	case len(data) == 0:
		g.uploads.release(cap(data))
		http.Error(w, "the file is empty", http.StatusBadRequest)
		return
	}
	ref, expires := g.uploads.store(data)
	sum := sha256.Sum256(data)
	body, err := json.Marshal(map[string]any{
		"ref":        ref,
		"size":       len(data),
		"sha256":     hex.EncodeToString(sum[:]),
		"expires_at": nowString(expires),
	})
	if err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if _, err = w.Write(append(body, '\n')); err != nil {
		log.WithField("component", "mcp-gateway").Debugf("write upload response: %v", err)
	}
}

// uploadTool is the gateway's own tool that hands out upload URLs.
var uploadTool = &mcp.Tool{
	Name: uploadToolName,
	Description: "Get a one-time URL to send a local file to the gateway, so its bytes never go through a tool call. " +
		"Upload with: curl --fail -sS --globoff --upload-file <path> '<upload_url>'. The answer is JSON with a ref (" + uploadRefPrefix + "…). " +
		"Pass the ref as the value of any tool argument that expects base64 file content (body_base64, content_base64, attachment content, …); " +
		"the gateway puts in the file's base64 before calling the tool. A ref works in any number of calls for an hour. " +
		"Use this for every file larger than a few kilobytes instead of writing base64 into a tool call.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	OutputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"upload_url": map[string]any{"type": "string"},
			"expires_at": map[string]any{"type": "string"},
			"max_bytes":  map[string]any{"type": "integer"},
			"command":    map[string]any{"type": "string"},
		},
		"required": []any{"upload_url", "expires_at", "max_bytes", "command"},
	},
	Annotations: &mcp.ToolAnnotations{OpenWorldHint: boolPtr(false)},
}

func boolPtr(v bool) *bool { return &v }

type baseURLKey struct{}

// uploadBase is the gateway's external base URL for this request, if it is a
// plain http(s) URL. Its characters are limited so that it is safe inside the
// single-quoted shell command the tool returns.
func uploadBase(ctx context.Context) (string, bool) {
	raw, _ := ctx.Value(baseURLKey{}).(string)
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}
	path := strings.TrimRight(parsed.Path, "/")
	for _, c := range parsed.Host + path {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(".-_:[]/", c)) {
			return "", false
		}
	}
	return parsed.Scheme + "://" + parsed.Host + path, true
}

// callUploadTool answers gateway__upload_file.
func (g *Gateway) callUploadTool(ctx context.Context) *mcp.CallToolResult {
	base, ok := uploadBase(ctx)
	if !ok {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "the gateway cannot tell its own address; set mcp-gateway.public-url"}}}
	}
	token, expires, err := g.uploads.create()
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
	}
	uploadURL := base + UploadPathPrefix + token
	command := "curl --fail -sS --globoff --upload-file <path> '" + uploadURL + "'"
	out := map[string]any{
		"upload_url": uploadURL,
		"expires_at": nowString(expires),
		"max_bytes":  maxUploadBytes,
		"command":    command,
	}
	text := "Run: " + command + " — it prints JSON with the ref to pass instead of base64 file content."
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, StructuredContent: out}
}

func randomToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("mcp gateway: no randomness: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func nowString(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// requestBase is publicURL when set, else the origin of the request
// (honoring X-Forwarded-Proto and X-Forwarded-Host).
func requestBase(publicURL string, r *http.Request) string {
	if base := strings.TrimRight(strings.TrimSpace(publicURL), "/"); base != "" {
		return base
	}
	scheme := "http"
	// The server's connection wrapper sets an empty TLS state on plain HTTP.
	if r.TLS != nil && r.TLS.HandshakeComplete {
		scheme = "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	}
	host := r.Host
	if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
		host = strings.TrimSpace(strings.Split(fwd, ",")[0])
	}
	return scheme + "://" + host
}
