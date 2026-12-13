package mcpgateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	uploadToolName = "gateway" + toolSeparator + "upload_file"
	// uploadRefPrefix starts every ref.
	uploadRefPrefix = "cliproxy-upload:"

	maxUploadBytes = 32 << 20
	// maxStoredUploadBytes caps the memory all live uploads may use.
	maxStoredUploadBytes = 128 << 20
	// maxPendingUploads caps the upload URLs not used yet.
	maxPendingUploads = 256
	uploadTTL         = time.Hour
)

type pendingUpload struct {
	name    string
	expires time.Time
}

type storedUpload struct {
	name    string
	data    []byte
	expires time.Time
}

// uploads holds upload URLs not used yet (by token) and uploaded files (by
// ref).
type uploads struct {
	now func() time.Time

	mu      sync.Mutex
	pending map[string]pendingUpload
	files   map[string]*storedUpload
	stored  int
}

func newUploads() *uploads {
	return &uploads{now: time.Now, pending: map[string]pendingUpload{}, files: map[string]*storedUpload{}}
}

// sweepLocked drops expired upload URLs and files.
func (u *uploads) sweepLocked(now time.Time) {
	for token, p := range u.pending {
		if !now.Before(p.expires) {
			delete(u.pending, token)
		}
	}
	for ref, f := range u.files {
		if !now.Before(f.expires) {
			u.stored -= len(f.data)
			delete(u.files, ref)
		}
	}
}

// create returns a token for one upload.
func (u *uploads) create(name string) (string, time.Time, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	u.sweepLocked(now)
	if len(u.pending) >= maxPendingUploads {
		return "", time.Time{}, errors.New("too many unused upload URLs; use or let them expire first")
	}
	token := randomToken(32)
	expires := now.Add(uploadTTL)
	u.pending[token] = pendingUpload{name: name, expires: expires}
	return token, expires, nil
}

// errUploadFull reports that the uploads would use more memory than allowed.
var errUploadFull = errors.New("the gateway holds too many uploaded files; wait for older uploads to expire")

// put stores data for token, which is used up, and returns the file's ref.
func (u *uploads) put(token string, data []byte) (string, time.Time, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	u.sweepLocked(now)
	p, ok := u.pending[token]
	if !ok {
		return "", time.Time{}, errUnknownUpload
	}
	if u.stored+len(data) > maxStoredUploadBytes {
		return "", time.Time{}, errUploadFull
	}
	delete(u.pending, token)
	ref := uploadRefPrefix + randomToken(18)
	expires := now.Add(uploadTTL)
	u.files[ref] = &storedUpload{name: p.name, data: data, expires: expires}
	u.stored += len(data)
	return ref, expires, nil
}

var errUnknownUpload = errors.New("unknown, used or expired upload URL")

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
	doc := ojson.NewDoc(raw)
	for _, h := range hits {
		data, ok := u.get(h.ref)
		if !ok {
			return nil, fmt.Errorf("%s is unknown or expired; upload the file again with %s", h.ref, uploadToolName)
		}
		if err := doc.Set(h.path, base64.StdEncoding.EncodeToString(data)); err != nil {
			return nil, fmt.Errorf("insert the upload at %s: %w", h.path, err)
		}
	}
	return doc.Bytes(), nil
}

// ServeUpload receives a file for an upload URL. The token in the path is the
// only credential: it is random, works once and expires.
func (g *Gateway) ServeUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		w.Header().Set("Allow", "PUT, POST")
		http.Error(w, "use PUT or POST with the file as the body", http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, UploadPathPrefix)
	g.uploads.mu.Lock()
	_, known := g.uploads.pending[token]
	g.uploads.mu.Unlock()
	if token == "" || !known {
		http.Error(w, errUnknownUpload.Error(), http.StatusNotFound)
		return
	}
	if r.ContentLength > maxUploadBytes {
		http.Error(w, fmt.Sprintf("the file is larger than %d bytes", maxUploadBytes), http.StatusRequestEntityTooLarge)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxUploadBytes+1))
	if err != nil {
		http.Error(w, "could not read the file", http.StatusBadRequest)
		return
	}
	if len(data) > maxUploadBytes {
		http.Error(w, fmt.Sprintf("the file is larger than %d bytes", maxUploadBytes), http.StatusRequestEntityTooLarge)
		return
	}
	if len(data) == 0 {
		http.Error(w, "the file is empty", http.StatusBadRequest)
		return
	}
	ref, expires, err := g.uploads.put(token, data)
	switch {
	case errors.Is(err, errUnknownUpload):
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
		return
	}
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
		"Upload with: curl --fail -sS --upload-file <path> '<upload_url>'. The answer is JSON with a ref (" + uploadRefPrefix + "…). " +
		"Pass the ref as the value of any tool argument that expects base64 file content (body_base64, content_base64, attachment content, …); " +
		"the gateway puts in the file's base64 before calling the tool. A ref works in any number of calls for an hour. " +
		"Use this for every file larger than a few kilobytes instead of writing base64 into a tool call.",
	InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "file name, for your own reference"},
		},
	},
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

// callUploadTool answers gateway__upload_file.
func (g *Gateway) callUploadTool(ctx context.Context, params *mcp.CallToolParamsRaw) *mcp.CallToolResult {
	var in struct {
		Name string `json:"name"`
	}
	if len(params.Arguments) > 0 && string(params.Arguments) != "null" {
		if err := json.Unmarshal(params.Arguments, &in); err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "arguments must be an object with an optional name"}}}
		}
	}
	base, _ := ctx.Value(baseURLKey{}).(string)
	token, expires, err := g.uploads.create(strings.TrimSpace(in.Name))
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
	}
	uploadURL := base + UploadPathPrefix + token
	command := "curl --fail -sS --upload-file <path> '" + uploadURL + "'"
	out := map[string]any{
		"upload_url": uploadURL,
		"expires_at": nowString(expires),
		"max_bytes":  maxUploadBytes,
		"command":    command,
	}
	text := "Run: " + command + " — it prints JSON with the ref to pass instead of base64 file content."
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, StructuredContent: out}
}
