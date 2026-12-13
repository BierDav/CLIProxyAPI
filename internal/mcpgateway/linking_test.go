package mcpgateway

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type memoryStore struct {
	mu  sync.Mutex
	cfg config.MCPGatewayConfig
}

func (s *memoryStore) MCPGatewayConfig() config.MCPGatewayConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (&config.Config{MCPGateway: s.cfg}).CloneForRuntime().MCPGateway
}

func (s *memoryStore) UpdateMCPGateway(_ context.Context, mutate func(*config.MCPGatewayConfig) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := (&config.Config{MCPGateway: s.cfg}).CloneForRuntime().MCPGateway
	if err := mutate(&next); err != nil {
		return err
	}
	s.cfg = next
	return nil
}

func newTestLinker(t *testing.T, cfg config.MCPGatewayConfig) (*Linker, *memoryStore, http.Handler) {
	t.Helper()
	store := &memoryStore{cfg: cfg}
	gw := newGateway(config.MCPGatewayConfig{}, nil, time.Second)
	t.Cleanup(gw.Close)
	l := NewLinker(gw, store)
	return l, store, l.Handler()
}

func do(t *testing.T, h http.Handler, method, target string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = strings.NewReader(string(data))
	}
	req := httptest.NewRequest(method, target, reader)
	req.Host = "admin.example.com"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestGoogleLinkFlow(t *testing.T) {
	var gotForm url.Values
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			gotForm = r.PostForm
			_, _ = io.WriteString(w, `{"access_token":"access-1","refresh_token":"refresh-1","scope":"openid https://www.googleapis.com/auth/gmail.modify"}`)
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer access-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"email":"me@gmail.com"}`)
		}
	}))
	defer google.Close()
	l, store, h := newTestLinker(t, config.MCPGatewayConfig{Connectors: config.MCPGatewayConnectors{
		Google: config.MCPGoogleConnector{ClientID: "cid", ClientSecret: "csecret"},
	}})
	l.googleAuthURL, l.googleTokenURL, l.googleUserinfoURL = google.URL+"/auth", google.URL+"/token", google.URL+"/userinfo"

	rec, out := do(t, h, http.MethodPost, ManagementPrefix+"/connectors/google/link", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	authURL, _ := url.Parse(out["url"].(string))
	q := authURL.Query()
	if q.Get("redirect_uri") != "https://admin.example.com"+CallbackPath || q.Get("access_type") != "offline" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("auth url = %s", authURL)
	}
	state := q.Get("state")

	rec, _ = do(t, h, http.MethodGet, CallbackPath+"?state="+state+"&code=the-code", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/management.html#/mcp-gateway?linked=google" {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	if gotForm.Get("code") != "the-code" || gotForm.Get("code_verifier") == "" || gotForm.Get("client_secret") != "csecret" {
		t.Fatalf("token form = %v", gotForm)
	}
	account := store.MCPGatewayConfig().Connectors.Google.Account
	if account == nil || account.Email != "me@gmail.com" || account.RefreshToken != "refresh-1" {
		t.Fatalf("account = %+v", account)
	}
	// The state is single-use.
	rec, _ = do(t, h, http.MethodGet, CallbackPath+"?state="+state+"&code=the-code", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed state: %d", rec.Code)
	}
}

func TestGoogleLinkNeedsClient(t *testing.T) {
	_, _, h := newTestLinker(t, config.MCPGatewayConfig{})
	rec, out := do(t, h, http.MethodPost, ManagementPrefix+"/connectors/google/link", nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "client") {
		t.Fatalf("got %d %v", rec.Code, out)
	}
}

func TestMatrixLinkFlow(t *testing.T) {
	var loginBody map[string]any
	var loggedOut string
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			_, _ = io.WriteString(w, `{"scopes_supported":["openid","urn:matrix:org.matrix.msc2967.client:api:*","urn:matrix:org.matrix.msc2967.client:device:MATRIXMCP-AB12"]}`)
		case "/_matrix/client/v3/login":
			_ = json.NewDecoder(r.Body).Decode(&loginBody)
			_, _ = io.WriteString(w, `{"access_token":"syt_new","user_id":"@me:example.com","device_id":"MATRIXMCP-AB12"}`)
		case "/_matrix/client/v3/logout":
			loggedOut = r.Header.Get("Authorization")
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer hs.Close()
	_, store, h := newTestLinker(t, config.MCPGatewayConfig{Connectors: config.MCPGatewayConnectors{
		Matrix: config.MCPMatrixConnector{URL: hs.URL + "/mcp", Homeserver: hs.URL, Account: &config.MCPMatrixAccount{AccessToken: "syt_old"}},
	}})
	rec, out := do(t, h, http.MethodPost, ManagementPrefix+"/connectors/matrix/link", nil)
	if rec.Code != http.StatusOK || out["device_id"] != "MATRIXMCP-AB12" {
		t.Fatalf("link: %d %v", rec.Code, out)
	}
	target, _ := url.Parse(out["url"].(string))
	if target.Path != "/_matrix/client/v3/login/sso/redirect" {
		t.Fatalf("sso url = %s", target)
	}
	redirect, _ := url.Parse(target.Query().Get("redirectUrl"))
	state := redirect.Query().Get("state")
	if redirect.Path != CallbackPath || state == "" {
		t.Fatalf("redirectUrl = %s", redirect)
	}
	rec, _ = do(t, h, http.MethodGet, CallbackPath+"?state="+state+"&loginToken=lt-1", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	if loginBody["type"] != "m.login.token" || loginBody["token"] != "lt-1" || loginBody["device_id"] != "MATRIXMCP-AB12" {
		t.Fatalf("login body = %v", loginBody)
	}
	if loggedOut != "Bearer syt_old" {
		t.Fatalf("previous session not logged out: %q", loggedOut)
	}
	account := store.MCPGatewayConfig().Connectors.Matrix.Account
	if account == nil || account.AccessToken != "syt_new" || account.UserID != "@me:example.com" {
		t.Fatalf("account = %+v", account)
	}
}

func TestMoodleSSOLink(t *testing.T) {
	var site *httptest.Server
	site = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lib/ajax/service-nologin.php":
			_, _ = io.WriteString(w, `[{"error":false,"data":{"typeoflogin":2,"launchurl":"`+site.URL+`/admin/tool/mobile/launch.php","httpswwwroot":"`+site.URL+`","sitename":"FH"}}]`)
		case "/webservice/rest/server.php":
			_ = r.ParseForm()
			if r.Form.Get("wstoken") != "ws-token" {
				_, _ = io.WriteString(w, `{"exception":"moodle_exception","message":"Invalid token"}`)
				return
			}
			_, _ = io.WriteString(w, `{"fullname":"Me Student"}`)
		}
	}))
	defer site.Close()
	l, store, h := newTestLinker(t, config.MCPGatewayConfig{})
	l.client = site.Client()

	rec, out := do(t, h, http.MethodPost, ManagementPrefix+"/connectors/moodle/link", map[string]string{"site": site.URL})
	if rec.Code != http.StatusOK || out["mode"] != "sso" {
		t.Fatalf("start: %d %v", rec.Code, out)
	}
	launch, _ := url.Parse(out["url"].(string))
	passport := launch.Query().Get("passport")
	if launch.Query().Get("confirmed") != "1" || launch.Query().Get("urlscheme") != "moodlemobile" {
		t.Fatalf("launch URL = %s", launch)
	}
	sum := md5.Sum([]byte(site.URL + passport))
	callback := "moodlemobile://token=" + base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(sum[:])+":::ws-token:::private"))

	// A callback for another sign-in is refused.
	bad := "moodlemobile://token=" + base64.StdEncoding.EncodeToString([]byte("0000:::ws-token"))
	rec, _ = do(t, h, http.MethodPost, ManagementPrefix+"/connectors/moodle/token", map[string]string{"site": site.URL, "state": out["state"].(string), "callback_url": bad})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("forged callback: %d %s", rec.Code, rec.Body)
	}
	// The state survives a wrongly pasted address.
	rec, out = do(t, h, http.MethodPost, ManagementPrefix+"/connectors/moodle/token", map[string]string{"site": site.URL, "state": out["state"].(string), "callback_url": callback})
	if rec.Code != http.StatusOK || out["full_name"] != "Me Student" {
		t.Fatalf("token: %d %v", rec.Code, out)
	}
	account := store.MCPGatewayConfig().Connectors.Moodle.Account
	if account == nil || account.Token != "ws-token" || account.URL != site.URL {
		t.Fatalf("account = %+v", account)
	}
}

func TestMailboxPutKeepsPassword(t *testing.T) {
	_, store, h := newTestLinker(t, config.MCPGatewayConfig{})
	body := map[string]any{"provider": "imap", "email": "me@example.at", "host": "imap.example.at", "smtp_host": "smtp.example.at", "password": "secret-1"}
	if rec, _ := do(t, h, http.MethodPut, ManagementPrefix+"/connectors/mailbox/accounts/w4y", body); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	body["password"], body["read_only"] = "", true
	if rec, _ := do(t, h, http.MethodPut, ManagementPrefix+"/connectors/mailbox/accounts/w4y", body); rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	accounts := store.MCPGatewayConfig().Connectors.Mailbox.Accounts
	if len(accounts) != 1 || accounts[0].Password != "secret-1" || !accounts[0].ReadOnly {
		t.Fatalf("accounts = %+v", accounts)
	}
	rec, out := do(t, h, http.MethodGet, ManagementPrefix+"/connectors", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret-1") {
		t.Fatalf("view leaks the password or failed: %d", rec.Code)
	}
	if out["mailbox"].(map[string]any)["accounts"].([]any)[0].(map[string]any)["has_password"] != true {
		t.Fatalf("view = %v", out["mailbox"])
	}
	if rec, _ = do(t, h, http.MethodPut, ManagementPrefix+"/connectors/mailbox/accounts/x", map[string]any{"provider": "pop3"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid account: %d", rec.Code)
	}
	if rec, _ = do(t, h, http.MethodDelete, ManagementPrefix+"/connectors/mailbox/accounts/w4y", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if len(store.MCPGatewayConfig().Connectors.Mailbox.Accounts) != 0 {
		t.Fatal("account not deleted")
	}
}

func TestConnectorsViewHidesSecrets(t *testing.T) {
	_, _, h := newTestLinker(t, config.MCPGatewayConfig{Connectors: config.MCPGatewayConnectors{
		Google: config.MCPGoogleConnector{ClientID: "cid", ClientSecret: "client-secret-x", Account: &config.MCPGoogleAccount{Email: "me@gmail.com", RefreshToken: "refresh-x"}},
		Matrix: config.MCPMatrixConnector{URL: "https://mx.example.com/mcp", Account: &config.MCPMatrixAccount{UserID: "@me:x", AccessToken: "syt_secret"}},
		Moodle: config.MCPMoodleConnector{Account: &config.MCPMoodleAccount{URL: "https://m.example.edu", Token: "moodle-secret"}},
	}})
	rec, out := do(t, h, http.MethodGet, ManagementPrefix+"/connectors", nil)
	body := rec.Body.String()
	for _, secret := range []string{"client-secret-x", "refresh-x", "syt_secret", "moodle-secret"} {
		if strings.Contains(body, secret) {
			t.Fatalf("view contains %q", secret)
		}
	}
	if out["matrix"].(map[string]any)["setup_url"] != "https://mx.example.com/setup" {
		t.Fatalf("setup url = %v", out["matrix"])
	}
}

func TestMoodleTokenFromCallbackVariants(t *testing.T) {
	sum := md5.Sum([]byte("https://m.example.edu" + "pp"))
	payload := base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(sum[:]) + ":::tok"))
	for _, cb := range []string{"moodlemobile://token=" + payload, "token=" + url.QueryEscape(payload), "moodlemobile://token=" + strings.TrimRight(payload, "=")} {
		if got, err := moodleTokenFromCallback(cb, "https://m.example.edu/", "pp"); err != nil || got != "tok" {
			t.Fatalf("%s: %q %v", cb, got, err)
		}
	}
}

type keyedStore struct {
	memoryStore
	key []byte
}

func (s *keyedStore) MCPGatewayLinkKey() []byte { return s.key }

// A sign-in started on one replica finishes on another that shares the key,
// and only once per replica.
func TestPendingLinkStateAcrossReplicas(t *testing.T) {
	gw := newGateway(config.MCPGatewayConfig{}, nil, time.Second)
	t.Cleanup(gw.Close)
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	a := NewLinker(gw, &keyedStore{key: []byte("shared")})
	b := NewLinker(gw, &keyedStore{key: []byte("shared")})
	other := NewLinker(gw, &keyedStore{key: []byte("different")})
	unkeyed := NewLinker(gw, &memoryStore{})
	for _, l := range []*Linker{a, b, other, unkeyed} {
		l.now = clock
	}

	state := a.addPending(pendingLink{Kind: "google", Verifier: "v", RedirectURI: "https://x/cb"})
	if strings.Contains(state, "https") || strings.Contains(state, "google") {
		t.Fatalf("state is not sealed: %s", state)
	}
	if _, ok := other.takePending(state); ok {
		t.Fatal("a replica with another key opened the state")
	}
	if _, ok := unkeyed.takePending(state); ok {
		t.Fatal("a linker without the key opened the state")
	}
	p, ok := b.takePending(state)
	if !ok || p.Kind != "google" || p.Verifier != "v" || p.RedirectURI != "https://x/cb" {
		t.Fatalf("other replica: %+v %v", p, ok)
	}
	if _, ok = b.takePending(state); ok {
		t.Fatal("state accepted twice")
	}
	tampered := []byte(a.addPending(pendingLink{Kind: "moodle"}))
	tampered[len(tampered)-3] ^= 1
	if _, ok = b.takePending(string(tampered)); ok {
		t.Fatal("tampered state accepted")
	}
	expiring := a.addPending(pendingLink{Kind: "matrix"})
	now = now.Add(pendingLinkTTL + time.Second)
	if _, ok = b.takePending(expiring); ok {
		t.Fatal("expired state accepted")
	}
}
