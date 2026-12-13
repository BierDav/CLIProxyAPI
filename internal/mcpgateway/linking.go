package mcpgateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

// The gateway page in the management panel (PanelPath) links accounts through these
// management endpoints. Linking writes the account into the mcp-gateway
// section of the configuration, which every replica then applies through the
// normal reload.

const (
	// ManagementPrefix is where the linking API is served (management key
	// required).
	ManagementPrefix = "/v8/management/mcp-gateway"
	// CallbackPath receives OAuth and SSO redirects. It needs no management
	// key; a pending link's sealed state authenticates it.
	CallbackPath = "/mcp-gateway/callback"
	// PanelPath is the gateway page in the management panel.
	PanelPath = "/management.html#/mcp-gateway"
	// PagePath was the standalone gateway page; it now redirects to PanelPath.
	PagePath = "/mcp-gateway.html"

	pendingLinkTTL = 15 * time.Minute
	// linkHTTPTimeout bounds each request to an identity provider while
	// linking. Linking is credential acquisition, where AGENTS.md allows
	// timeouts.
	linkHTTPTimeout = 20 * time.Second
	maxLinkResponse = 1 << 20

	matrixDeviceScopeUnstable = "urn:matrix:org.matrix.msc2967.client:device:"
	matrixDeviceScopeStable   = "urn:matrix:client:device:"
)

// ConfigStore reads and writes the mcp-gateway configuration section.
type ConfigStore interface {
	MCPGatewayConfig() config.MCPGatewayConfig
	UpdateMCPGateway(ctx context.Context, mutate func(*config.MCPGatewayConfig) error) error
}

// Linker serves the account-linking API.
type Linker struct {
	gw     *Gateway
	store  ConfigStore
	client *http.Client
	now    func() time.Time

	// Endpoints, replaceable in tests.
	googleAuthURL     string
	googleTokenURL    string
	googleUserinfoURL string

	// stateKey seals pending links into their state parameter, so a sign-in
	// started on one replica can finish on another.
	stateKey cipher.AEAD
	mu       sync.Mutex
	used     map[string]time.Time
}

// pendingLink is a sign-in in progress. It travels sealed in the state
// parameter instead of living in one replica's memory.
type pendingLink struct {
	Kind        string `json:"k"`
	Verifier    string `json:"v,omitempty"`
	RedirectURI string `json:"r,omitempty"`
	DeviceID    string `json:"d,omitempty"`
	Homeserver  string `json:"h,omitempty"`
	Expires     int64  `json:"e"`
}

// LinkKeySource is implemented by a ConfigStore that can provide a secret
// shared by all replicas (derived from the management secret). Without it the
// Linker uses a random key, and sign-ins must finish on the replica that
// started them.
type LinkKeySource interface {
	MCPGatewayLinkKey() []byte
}

// NewLinker returns the linking API for gw, storing accounts in store.
func NewLinker(gw *Gateway, store ConfigStore) *Linker {
	var secret []byte
	if source, ok := store.(LinkKeySource); ok {
		secret = source.MCPGatewayLinkKey()
	}
	if len(secret) == 0 {
		secret = []byte(randomToken(32))
	}
	return &Linker{
		gw:                gw,
		store:             store,
		client:            &http.Client{Timeout: linkHTTPTimeout},
		now:               time.Now,
		googleAuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
		googleTokenURL:    googleTokenURI,
		googleUserinfoURL: "https://openidconnect.googleapis.com/v1/userinfo",
		stateKey:          newStateKey(secret),
		used:              map[string]time.Time{},
	}
}

// newStateKey derives the AES-256-GCM key that seals pending links.
func newStateKey(secret []byte) cipher.AEAD {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("cliproxy mcp-gateway link state v1"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		panic(fmt.Sprintf("mcp gateway: link state key: %v", err))
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(fmt.Sprintf("mcp gateway: link state key: %v", err))
	}
	return aead
}

// Routes are the management routes: method and path under ManagementPrefix.
var Routes = [][2]string{
	{http.MethodGet, "/status"},
	{http.MethodGet, "/connectors"},
	{http.MethodPatch, "/connectors/{kind}"},
	{http.MethodDelete, "/connectors/{kind}"},
	{http.MethodPost, "/connectors/{kind}/test"},
	{http.MethodPost, "/connectors/google/link"},
	{http.MethodPost, "/connectors/matrix/link"},
	{http.MethodPost, "/connectors/moodle/link"},
	{http.MethodPost, "/connectors/moodle/token"},
	{http.MethodPut, "/connectors/mailbox/accounts/{alias}"},
	{http.MethodDelete, "/connectors/mailbox/accounts/{alias}"},
}

// Handler serves Routes (full paths) and CallbackPath.
func (l *Linker) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(method, path string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(method+" "+ManagementPrefix+path, func(w http.ResponseWriter, r *http.Request) {
			if errHandle := fn(w, r); errHandle != nil {
				writeLinkError(w, errHandle)
			}
		})
	}
	handle(http.MethodGet, "/status", func(w http.ResponseWriter, _ *http.Request) error {
		writeJSON(w, http.StatusOK, l.gw.Status())
		return nil
	})
	handle(http.MethodGet, "/connectors", l.getConnectors)
	handle(http.MethodPatch, "/connectors/{kind}", l.patchConnector)
	handle(http.MethodDelete, "/connectors/{kind}", l.unlink)
	handle(http.MethodPost, "/connectors/{kind}/test", l.test)
	handle(http.MethodPost, "/connectors/google/link", l.startGoogle)
	handle(http.MethodPost, "/connectors/matrix/link", l.startMatrix)
	handle(http.MethodPost, "/connectors/moodle/link", l.startMoodle)
	handle(http.MethodPost, "/connectors/moodle/token", l.saveMoodleToken)
	handle(http.MethodPut, "/connectors/mailbox/accounts/{alias}", l.putMailbox)
	handle(http.MethodDelete, "/connectors/mailbox/accounts/{alias}", l.deleteMailbox)
	mux.HandleFunc(http.MethodGet+" "+CallbackPath, l.callback)
	return mux
}

// linkError is an error with an HTTP status for the API.
type linkError struct {
	status int
	msg    string
}

func (e *linkError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &linkError{status: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
}

func writeLinkError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	var le *linkError
	if errors.As(err, &le) {
		status = le.status
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		status, data = http.StatusInternalServerError, []byte(`{"error":"encode failed"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func readBody(r *http.Request, v any) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxLinkResponse))
	if err != nil {
		return badRequest("read body: %v", err)
	}
	if len(data) == 0 {
		return nil
	}
	if err = json.Unmarshal(data, v); err != nil {
		return badRequest("invalid JSON body")
	}
	return nil
}

func randomToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("mcp gateway: no randomness: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func nowString(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// publicBase is the external origin for redirect URIs: the configured
// public-url, else the origin of the request (honoring X-Forwarded-*).
func publicBase(cfg config.MCPGatewayConfig, r *http.Request) string {
	return requestBase(cfg.Connectors.PublicURL, r)
}

// requestBase is publicURL when set, else the origin of the request.
func requestBase(publicURL string, r *http.Request) string {
	if base := strings.TrimRight(strings.TrimSpace(publicURL), "/"); base != "" {
		return base
	}
	scheme := "http"
	if r.TLS != nil {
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

// addPending seals p into an opaque state that expires after pendingLinkTTL.
func (l *Linker) addPending(p pendingLink) string {
	p.Expires = l.now().Add(pendingLinkTTL).Unix()
	plain, err := json.Marshal(p)
	if err != nil {
		panic(fmt.Sprintf("mcp gateway: encode link state: %v", err))
	}
	nonce := make([]byte, l.stateKey.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		panic(fmt.Sprintf("mcp gateway: no randomness: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(l.stateKey.Seal(nonce, nonce, plain, nil))
}

// openPending opens a state from addPending on any replica, without using it
// up.
func (l *Linker) openPending(state string) (pendingLink, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(state)
	size := l.stateKey.NonceSize()
	if err != nil || len(raw) < size {
		return pendingLink{}, false
	}
	plain, err := l.stateKey.Open(nil, raw[:size], raw[size:], nil)
	if err != nil {
		return pendingLink{}, false
	}
	var p pendingLink
	if err = json.Unmarshal(plain, &p); err != nil {
		return pendingLink{}, false
	}
	if l.now().After(time.Unix(p.Expires, 0)) {
		return pendingLink{}, false
	}
	return p, true
}

// takePending opens a state like openPending and uses it up. A replica accepts
// each state once; the identity providers' codes are single-use as well.
func (l *Linker) takePending(state string) (pendingLink, bool) {
	p, ok := l.openPending(state)
	if !ok {
		return pendingLink{}, false
	}
	now, expires := l.now(), time.Unix(p.Expires, 0)
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, until := range l.used {
		if now.After(until) {
			delete(l.used, key)
		}
	}
	if _, seen := l.used[state]; seen {
		return pendingLink{}, false
	}
	l.used[state] = expires
	return p, true
}

// --- view ---

type upstreamView struct {
	Status *upstreamStatus `json:"status,omitempty"`
	Tools  []string        `json:"tools,omitempty"`
}

func (l *Linker) upstreamView(ctx context.Context, name string, withTools bool) upstreamView {
	view := upstreamView{}
	if status, ok := l.gw.UpstreamStatus(name); ok {
		view.Status = &status
		if withTools {
			view.Tools = l.gw.UpstreamTools(ctx, name)
		}
	}
	return view
}

func connectorName(server config.MCPConnectorServer, fallback string) string {
	if name := strings.TrimSpace(server.Name); name != "" {
		return name
	}
	return fallback
}

func (l *Linker) getConnectors(w http.ResponseWriter, r *http.Request) error {
	cfg := l.store.MCPGatewayConfig()
	c := cfg.Connectors
	withTools := r.URL.Query().Get("tools") == "1"
	ctx := r.Context()
	base := publicBase(cfg, r)

	type googleAccount struct {
		Email    string   `json:"email"`
		Scopes   []string `json:"scopes,omitempty"`
		LinkedAt string   `json:"linked_at,omitempty"`
	}
	google := map[string]any{
		"name":         connectorName(c.Google.MCPConnectorServer, ConnectorGoogle),
		"disabled":     c.Google.Disabled,
		"client_ready": expandEnvRefs(c.Google.ClientID) != "" && expandEnvRefs(c.Google.ClientSecret) != "",
		"client_id":    expandEnvRefs(c.Google.ClientID),
		"redirect_uri": base + CallbackPath,
		"upstream":     l.upstreamView(ctx, connectorName(c.Google.MCPConnectorServer, ConnectorGoogle), withTools),
		"account":      nil,
	}
	if a := c.Google.Account; a != nil {
		google["account"] = googleAccount{Email: a.Email, Scopes: a.Scopes, LinkedAt: a.LinkedAt}
	}

	type mailboxView struct {
		Alias             string   `json:"alias"`
		Provider          string   `json:"provider"`
		Email             string   `json:"email"`
		Host              string   `json:"host"`
		Port              int      `json:"port,omitempty"`
		SMTPHost          string   `json:"smtp_host,omitempty"`
		SMTPPort          int      `json:"smtp_port,omitempty"`
		SessionURL        string   `json:"session_url,omitempty"`
		Username          string   `json:"username,omitempty"`
		HasPassword       bool     `json:"has_password"`
		ReadOnly          bool     `json:"read_only"`
		DraftsOnly        bool     `json:"drafts_only"`
		AllowedRecipients []string `json:"allowed_recipients,omitempty"`
		DailySendLimit    *int     `json:"daily_send_limit,omitempty"`
	}
	mailboxes := []mailboxView{}
	for _, a := range c.Mailbox.Accounts {
		mailboxes = append(mailboxes, mailboxView{
			Alias: a.Alias, Provider: a.Provider, Email: a.Email, Host: a.Host, Port: a.Port,
			SMTPHost: a.SMTPHost, SMTPPort: a.SMTPPort, SessionURL: a.SessionURL, Username: a.Username,
			HasPassword: a.Password != "", ReadOnly: a.ReadOnly, DraftsOnly: a.DraftsOnly,
			AllowedRecipients: a.AllowedRecipients, DailySendLimit: a.DailySendLimit,
		})
	}

	matrix := map[string]any{
		"name":       connectorName(c.Matrix.MCPConnectorServer, ConnectorMatrix),
		"disabled":   c.Matrix.Disabled,
		"url":        c.Matrix.URL,
		"homeserver": c.Matrix.Homeserver,
		"setup_url":  matrixSetupURL(c.Matrix.URL),
		"upstream":   l.upstreamView(ctx, connectorName(c.Matrix.MCPConnectorServer, ConnectorMatrix), withTools),
		"account":    nil,
	}
	if a := c.Matrix.Account; a != nil {
		matrix["account"] = map[string]string{"user_id": a.UserID, "device_id": a.DeviceID, "linked_at": a.LinkedAt}
	}

	moodle := map[string]any{
		"name":     connectorName(c.Moodle.MCPConnectorServer, ConnectorMoodle),
		"disabled": c.Moodle.Disabled,
		"upstream": l.upstreamView(ctx, connectorName(c.Moodle.MCPConnectorServer, ConnectorMoodle), withTools),
		"account":  nil,
	}
	if a := c.Moodle.Account; a != nil {
		moodle["account"] = map[string]string{"url": a.URL, "full_name": a.FullName, "linked_at": a.LinkedAt}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":    cfg.Enabled,
		"public_url": base,
		"google":     google,
		"mailbox": map[string]any{
			"name":     connectorName(c.Mailbox.MCPConnectorServer, ConnectorMailbox),
			"disabled": c.Mailbox.Disabled,
			"accounts": mailboxes,
			"upstream": l.upstreamView(ctx, connectorName(c.Mailbox.MCPConnectorServer, ConnectorMailbox), withTools),
		},
		"matrix": matrix,
		"moodle": moodle,
		"hub":    map[string]any{"name": ConnectorHub, "upstream": l.upstreamView(ctx, ConnectorHub, withTools)},
	})
	return nil
}

func matrixSetupURL(mcpURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(mcpURL))
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host + "/setup"
}

// --- settings ---

type connectorPatch struct {
	Disabled     *bool   `json:"disabled"`
	URL          *string `json:"url"`
	Homeserver   *string `json:"homeserver"`
	ClientID     *string `json:"client_id"`
	ClientSecret *string `json:"client_secret"`
	PublicURL    *string `json:"public_url"`
	Enabled      *bool   `json:"enabled"`
}

func (l *Linker) patchConnector(w http.ResponseWriter, r *http.Request) error {
	kind := r.PathValue("kind")
	var patch connectorPatch
	if err := readBody(r, &patch); err != nil {
		return err
	}
	err := l.store.UpdateMCPGateway(r.Context(), func(cfg *config.MCPGatewayConfig) error {
		if patch.Enabled != nil {
			cfg.Enabled = *patch.Enabled
		}
		if patch.PublicURL != nil {
			cfg.Connectors.PublicURL = strings.TrimSpace(*patch.PublicURL)
		}
		server, errServer := connectorServer(cfg, kind)
		if errServer != nil {
			return errServer
		}
		if patch.Disabled != nil {
			server.Disabled = *patch.Disabled
		}
		switch kind {
		case "google":
			if patch.ClientID != nil {
				cfg.Connectors.Google.ClientID = strings.TrimSpace(*patch.ClientID)
			}
			if patch.ClientSecret != nil && *patch.ClientSecret != "" {
				cfg.Connectors.Google.ClientSecret = strings.TrimSpace(*patch.ClientSecret)
			}
		case "matrix":
			if patch.URL != nil {
				cfg.Connectors.Matrix.URL = strings.TrimSpace(*patch.URL)
			}
			if patch.Homeserver != nil {
				cfg.Connectors.Matrix.Homeserver = strings.TrimRight(strings.TrimSpace(*patch.Homeserver), "/")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}

func connectorServer(cfg *config.MCPGatewayConfig, kind string) (*config.MCPConnectorServer, error) {
	switch kind {
	case "google":
		return &cfg.Connectors.Google.MCPConnectorServer, nil
	case "mailbox":
		return &cfg.Connectors.Mailbox.MCPConnectorServer, nil
	case "matrix":
		return &cfg.Connectors.Matrix.MCPConnectorServer, nil
	case "moodle":
		return &cfg.Connectors.Moodle.MCPConnectorServer, nil
	case "hub":
		return &config.MCPConnectorServer{}, nil
	}
	return nil, &linkError{status: http.StatusNotFound, msg: fmt.Sprintf("unknown connector %q", kind)}
}

func (l *Linker) unlink(w http.ResponseWriter, r *http.Request) error {
	kind := r.PathValue("kind")
	var oldMatrix *config.MCPMatrixAccount
	homeserver := ""
	err := l.store.UpdateMCPGateway(r.Context(), func(cfg *config.MCPGatewayConfig) error {
		switch kind {
		case "google":
			cfg.Connectors.Google.Account = nil
		case "mailbox":
			cfg.Connectors.Mailbox.Accounts = nil
		case "matrix":
			oldMatrix, homeserver = cfg.Connectors.Matrix.Account, cfg.Connectors.Matrix.Homeserver
			cfg.Connectors.Matrix.Account = nil
		case "moodle":
			cfg.Connectors.Moodle.Account = nil
		default:
			return &linkError{status: http.StatusNotFound, msg: fmt.Sprintf("unknown connector %q", kind)}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if oldMatrix != nil && homeserver != "" {
		l.matrixLogout(r.Context(), homeserver, oldMatrix.AccessToken)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}

// test calls a harmless tool to check a connector end to end. For Matrix it
// also builds matrix-mcp's client for the device, which /setup needs first.
func (l *Linker) test(w http.ResponseWriter, r *http.Request) error {
	kind := r.PathValue("kind")
	cfg := l.store.MCPGatewayConfig()
	var name, tool string
	var args map[string]any
	switch kind {
	case "google":
		name, tool = connectorName(cfg.Connectors.Google.MCPConnectorServer, ConnectorGoogle), "list_calendars"
		if a := cfg.Connectors.Google.Account; a != nil {
			args = map[string]any{"user_google_email": a.Email}
		}
	case "mailbox":
		name, tool = connectorName(cfg.Connectors.Mailbox.MCPConnectorServer, ConnectorMailbox), "list_accounts"
	case "matrix":
		name, tool = connectorName(cfg.Connectors.Matrix.MCPConnectorServer, ConnectorMatrix), "verify_status"
	case "moodle":
		name, tool = connectorName(cfg.Connectors.Moodle.MCPConnectorServer, ConnectorMoodle), "moodle_site_info"
	case "hub":
		name, tool = ConnectorHub, "mail_changes"
	default:
		return &linkError{status: http.StatusNotFound, msg: fmt.Sprintf("unknown connector %q", kind)}
	}
	result, err := l.gw.CallUpstreamTool(r.Context(), name, tool, args)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"tool": name + toolSeparator + tool, "is_error": result.IsError, "text": resultText(result), "structured": result.StructuredContent})
	return nil
}

func resultText(result *mcp.CallToolResult) string {
	var parts []string
	for _, c := range result.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if len(text) > 4000 {
		text = text[:4000] + "…"
	}
	return text
}

// --- Google ---

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (l *Linker) startGoogle(w http.ResponseWriter, r *http.Request) error {
	cfg := l.store.MCPGatewayConfig()
	clientID := expandEnvRefs(strings.TrimSpace(cfg.Connectors.Google.ClientID))
	if clientID == "" || expandEnvRefs(strings.TrimSpace(cfg.Connectors.Google.ClientSecret)) == "" {
		return badRequest("set the Google OAuth client ID and secret first")
	}
	redirect := publicBase(cfg, r) + CallbackPath
	verifier := randomToken(48)
	state := l.addPending(pendingLink{Kind: "google", Verifier: verifier, RedirectURI: redirect})
	q := url.Values{
		"client_id":              {clientID},
		"redirect_uri":           {redirect},
		"response_type":          {"code"},
		"scope":                  {strings.Join(GoogleScopes, " ")},
		"access_type":            {"offline"},
		"prompt":                 {"consent"},
		"include_granted_scopes": {"true"},
		"state":                  {state},
		"code_challenge":         {pkceChallenge(verifier)},
		"code_challenge_method":  {"S256"},
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": l.googleAuthURL + "?" + q.Encode(), "redirect_uri": redirect})
	return nil
}

func (l *Linker) finishGoogle(ctx context.Context, p pendingLink, q url.Values) error {
	if errParam := q.Get("error"); errParam != "" {
		return fmt.Errorf("google refused the link: %s", errParam)
	}
	code := q.Get("code")
	if code == "" {
		return errors.New("google sent no authorization code")
	}
	cfg := l.store.MCPGatewayConfig()
	clientID := expandEnvRefs(strings.TrimSpace(cfg.Connectors.Google.ClientID))
	clientSecret := expandEnvRefs(strings.TrimSpace(cfg.Connectors.Google.ClientSecret))
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	form := url.Values{
		"code":          {code},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"redirect_uri":  {p.RedirectURI},
		"grant_type":    {"authorization_code"},
		"code_verifier": {p.Verifier},
	}
	if err := l.doJSON(ctx, http.MethodPost, l.googleTokenURL, "", form, nil, &token); err != nil {
		return fmt.Errorf("exchange the Google code: %w", err)
	}
	if token.RefreshToken == "" {
		return errors.New("google returned no refresh token; remove the app's access at myaccount.google.com/permissions and link again")
	}
	var info struct {
		Email string `json:"email"`
	}
	if err := l.doJSON(ctx, http.MethodGet, l.googleUserinfoURL, "Bearer "+token.AccessToken, nil, nil, &info); err != nil {
		return fmt.Errorf("read the Google account: %w", err)
	}
	if info.Email == "" {
		return errors.New("google did not return the account's email address")
	}
	scopes := strings.Fields(token.Scope)
	if missing := missingScopes(scopes); len(missing) > 0 {
		log.WithField("component", "mcp-gateway").Warnf("mcp gateway: google account linked without scopes %v", missing)
	}
	return l.store.UpdateMCPGateway(ctx, func(cfg *config.MCPGatewayConfig) error {
		cfg.Connectors.Google.Account = &config.MCPGoogleAccount{
			Email: info.Email, RefreshToken: token.RefreshToken, Scopes: scopes, LinkedAt: nowString(l.now()),
		}
		return nil
	})
}

func missingScopes(granted []string) []string {
	var missing []string
	for _, scope := range GoogleScopes {
		if !slices.Contains(granted, scope) && scope != "openid" {
			missing = append(missing, scope)
		}
	}
	return missing
}

// --- Matrix ---

func (l *Linker) startMatrix(w http.ResponseWriter, r *http.Request) error {
	cfg := l.store.MCPGatewayConfig()
	m := cfg.Connectors.Matrix
	homeserver := strings.TrimRight(strings.TrimSpace(m.Homeserver), "/")
	if homeserver == "" || strings.TrimSpace(m.URL) == "" {
		return badRequest("set the matrix-mcp URL and the homeserver first")
	}
	deviceID, err := l.matrixDeviceID(r.Context(), m.URL)
	if err != nil {
		return err
	}
	redirect := publicBase(cfg, r) + CallbackPath
	state := l.addPending(pendingLink{Kind: "matrix", DeviceID: deviceID, Homeserver: homeserver})
	target := homeserver + "/_matrix/client/v3/login/sso/redirect?redirectUrl=" + url.QueryEscape(redirect+"?state="+state)
	writeJSON(w, http.StatusOK, map[string]string{"url": target, "device_id": deviceID})
	return nil
}

// matrixDeviceID reads the device id matrix-mcp advertises in its protected
// resource metadata, so the login is bound to the device whose keys it holds.
func (l *Linker) matrixDeviceID(ctx context.Context, mcpURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(mcpURL))
	if err != nil || parsed.Host == "" {
		return "", badRequest("invalid matrix-mcp URL")
	}
	origin := parsed.Scheme + "://" + parsed.Host
	var lastErr error
	for _, path := range []string{"/.well-known/oauth-protected-resource" + strings.TrimRight(parsed.Path, "/"), "/.well-known/oauth-protected-resource"} {
		var meta struct {
			Scopes []string `json:"scopes_supported"`
		}
		if lastErr = l.doJSON(ctx, http.MethodGet, origin+path, "", nil, nil, &meta); lastErr != nil {
			continue
		}
		for _, scope := range meta.Scopes {
			for _, prefix := range []string{matrixDeviceScopeUnstable, matrixDeviceScopeStable} {
				if id, ok := strings.CutPrefix(scope, prefix); ok && id != "" {
					return id, nil
				}
			}
		}
		lastErr = errors.New("matrix-mcp advertises no device scope")
	}
	return "", fmt.Errorf("read matrix-mcp's device id: %w", lastErr)
}

func (l *Linker) finishMatrix(ctx context.Context, p pendingLink, q url.Values) error {
	loginToken := q.Get("loginToken")
	if loginToken == "" {
		return errors.New("the homeserver sent no login token")
	}
	previous := l.store.MCPGatewayConfig().Connectors.Matrix.Account
	if previous != nil {
		// A new login on the same device replaces the old session.
		l.matrixLogout(ctx, p.Homeserver, previous.AccessToken)
	}
	body := map[string]any{
		"type":                        "m.login.token",
		"token":                       loginToken,
		"device_id":                   p.DeviceID,
		"initial_device_display_name": "matrix-mcp (CLIProxyAPI MCP gateway)",
	}
	var login struct {
		AccessToken string `json:"access_token"`
		UserID      string `json:"user_id"`
		DeviceID    string `json:"device_id"`
	}
	if err := l.doJSON(ctx, http.MethodPost, p.Homeserver+"/_matrix/client/v3/login", "", nil, body, &login); err != nil {
		return fmt.Errorf("log in to the homeserver: %w", err)
	}
	if login.AccessToken == "" {
		return errors.New("the homeserver returned no access token")
	}
	if login.DeviceID != p.DeviceID {
		log.WithField("component", "mcp-gateway").Warnf("mcp gateway: homeserver assigned device %s instead of matrix-mcp's %s", login.DeviceID, p.DeviceID)
	}
	return l.store.UpdateMCPGateway(ctx, func(cfg *config.MCPGatewayConfig) error {
		cfg.Connectors.Matrix.Account = &config.MCPMatrixAccount{
			UserID: login.UserID, DeviceID: login.DeviceID, AccessToken: login.AccessToken, LinkedAt: nowString(l.now()),
		}
		return nil
	})
}

func (l *Linker) matrixLogout(ctx context.Context, homeserver, token string) {
	if homeserver == "" || token == "" {
		return
	}
	if err := l.doJSON(ctx, http.MethodPost, homeserver+"/_matrix/client/v3/logout", "Bearer "+token, nil, map[string]any{}, nil); err != nil {
		log.WithField("component", "mcp-gateway").Debugf("mcp gateway: matrix logout of the previous session failed: %v", err)
	}
}

// --- Moodle ---

type moodleSiteConfig struct {
	TypeOfLogin int    `json:"typeoflogin"`
	LaunchURL   string `json:"launchurl"`
	WWWRoot     string `json:"httpswwwroot"`
	SiteName    string `json:"sitename"`
}

func normalizeSite(site string) (string, error) {
	site = strings.TrimRight(strings.TrimSpace(site), "/")
	if !strings.Contains(site, "://") {
		site = "https://" + site
	}
	parsed, err := url.Parse(site)
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" {
		return "", badRequest("the Moodle address must be an https URL")
	}
	return site, nil
}

func (l *Linker) moodlePublicConfig(ctx context.Context, site string) (moodleSiteConfig, error) {
	var resp []struct {
		Error bool             `json:"error"`
		Data  moodleSiteConfig `json:"data"`
	}
	body := []map[string]any{{"index": 0, "methodname": "tool_mobile_get_public_config", "args": map[string]any{}}}
	if err := l.doJSON(ctx, http.MethodPost, site+"/lib/ajax/service-nologin.php?info=tool_mobile_get_public_config", "", nil, body, &resp); err != nil {
		return moodleSiteConfig{}, fmt.Errorf("read the Moodle site configuration: %w", err)
	}
	if len(resp) == 0 || resp[0].Error {
		return moodleSiteConfig{}, errors.New("the Moodle site does not allow the mobile app")
	}
	return resp[0].Data, nil
}

// startMoodle returns how to sign in: a browser launch URL for SSO sites
// (typeoflogin 2 or 3) or the password form.
func (l *Linker) startMoodle(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Site string `json:"site"`
	}
	if err := readBody(r, &body); err != nil {
		return err
	}
	site, err := normalizeSite(body.Site)
	if err != nil {
		return err
	}
	conf, err := l.moodlePublicConfig(r.Context(), site)
	if err != nil {
		return err
	}
	if conf.TypeOfLogin == 1 || conf.LaunchURL == "" {
		writeJSON(w, http.StatusOK, map[string]any{"mode": "password", "site": site, "site_name": conf.SiteName})
		return nil
	}
	passport := randomToken(16)
	state := l.addPending(pendingLink{Kind: "moodle", Verifier: passport, Homeserver: site})
	// confirmed=1 makes Moodle show a page with a "launch the app" link to
	// moodlemobile://token=… instead of redirecting there, which desktop
	// browsers drop silently. The user copies that link's address.
	q := url.Values{"service": {"moodle_mobile_app"}, "passport": {passport}, "urlscheme": {"moodlemobile"}, "confirmed": {"1"}}
	writeJSON(w, http.StatusOK, map[string]any{"mode": "sso", "site": site, "site_name": conf.SiteName, "url": conf.LaunchURL + "?" + q.Encode(), "state": state})
	return nil
}

// saveMoodleToken accepts the moodlemobile://token=… URL from an SSO sign-in
// (with the state from startMoodle), a token, or a username and password.
func (l *Linker) saveMoodleToken(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Site        string `json:"site"`
		State       string `json:"state"`
		CallbackURL string `json:"callback_url"`
		Token       string `json:"token"`
		Username    string `json:"username"`
		Password    string `json:"password"`
	}
	if err := readBody(r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	site, err := normalizeSite(body.Site)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(body.Token)
	switch {
	case strings.TrimSpace(body.CallbackURL) != "":
		// The state is not used up here: the request already needs the
		// management key, and a wrongly pasted address can be corrected.
		p, ok := l.openPending(body.State)
		if !ok || p.Kind != "moodle" || p.Homeserver != site {
			return badRequest("the Moodle sign-in expired; start it again")
		}
		conf, errConf := l.moodlePublicConfig(ctx, site)
		if errConf != nil {
			return errConf
		}
		token, err = moodleTokenFromCallback(body.CallbackURL, conf.WWWRoot, p.Verifier)
		if err != nil {
			return err
		}
	case token == "" && body.Username != "":
		var resp struct {
			Token string `json:"token"`
			Error string `json:"error"`
		}
		form := url.Values{"username": {body.Username}, "password": {body.Password}, "service": {"moodle_mobile_app"}}
		if err = l.doJSON(ctx, http.MethodPost, site+"/login/token.php", "", form, nil, &resp); err != nil {
			return fmt.Errorf("request a Moodle token: %w", err)
		}
		if resp.Token == "" {
			return badRequest("moodle refused the sign-in: %s", resp.Error)
		}
		token = resp.Token
	case token == "":
		return badRequest("send the sign-in URL, a token, or a username and password")
	}
	var info struct {
		FullName  string `json:"fullname"`
		Exception string `json:"exception"`
		Message   string `json:"message"`
	}
	q := url.Values{"wstoken": {token}, "wsfunction": {"core_webservice_get_site_info"}, "moodlewsrestformat": {"json"}}
	if err = l.doJSON(ctx, http.MethodPost, site+"/webservice/rest/server.php", "", q, nil, &info); err != nil {
		return fmt.Errorf("check the Moodle token: %w", err)
	}
	if info.Exception != "" {
		return badRequest("moodle rejected the token: %s", info.Message)
	}
	err = l.store.UpdateMCPGateway(ctx, func(cfg *config.MCPGatewayConfig) error {
		cfg.Connectors.Moodle.Account = &config.MCPMoodleAccount{URL: site, Token: token, FullName: info.FullName, LinkedAt: nowString(l.now())}
		return nil
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "full_name": info.FullName})
	return nil
}

// moodleTokenFromCallback decodes moodlemobile://token=<base64> as the app
// does: "<md5(wwwroot+passport)>:::<token>[:::<private token>]".
func moodleTokenFromCallback(callback, wwwroot, passport string) (string, error) {
	callback = strings.TrimSpace(callback)
	_, encoded, found := strings.Cut(callback, "token=")
	if !found {
		return "", badRequest("the sign-in URL has no token")
	}
	encoded = strings.TrimRight(strings.SplitN(encoded, "&", 2)[0], "/")
	if unescaped, errUnescape := url.QueryUnescape(encoded); errUnescape == nil {
		encoded = unescaped
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(encoded, "=")); err != nil {
			return "", badRequest("the sign-in URL's token is not valid base64")
		}
	}
	parts := strings.Split(string(raw), ":::")
	if len(parts) < 2 || parts[1] == "" {
		return "", badRequest("the sign-in URL's token is malformed")
	}
	sum := md5.Sum([]byte(strings.TrimRight(wwwroot, "/") + passport))
	if want := hex.EncodeToString(sum[:]); parts[0] != want {
		// Some sites sign with the wwwroot including a trailing slash.
		alt := md5.Sum([]byte(wwwroot + passport))
		if parts[0] != hex.EncodeToString(alt[:]) {
			return "", badRequest("the sign-in URL does not belong to this sign-in; start it again")
		}
	}
	return parts[1], nil
}

// --- mailbox ---

type mailboxBody struct {
	Provider          string   `json:"provider"`
	Email             string   `json:"email"`
	Host              string   `json:"host"`
	Port              int      `json:"port"`
	SMTPHost          string   `json:"smtp_host"`
	SMTPPort          int      `json:"smtp_port"`
	SessionURL        string   `json:"session_url"`
	Username          string   `json:"username"`
	Password          string   `json:"password"`
	ReadOnly          bool     `json:"read_only"`
	DraftsOnly        bool     `json:"drafts_only"`
	AllowedRecipients []string `json:"allowed_recipients"`
	DailySendLimit    *int     `json:"daily_send_limit"`
}

func (l *Linker) putMailbox(w http.ResponseWriter, r *http.Request) error {
	alias := r.PathValue("alias")
	var body mailboxBody
	if err := readBody(r, &body); err != nil {
		return err
	}
	account := config.MCPMailboxAccount{
		Alias: alias, Provider: strings.ToLower(strings.TrimSpace(body.Provider)), Email: strings.TrimSpace(body.Email),
		Host: strings.TrimSpace(body.Host), Port: body.Port, SMTPHost: strings.TrimSpace(body.SMTPHost), SMTPPort: body.SMTPPort,
		SessionURL: strings.TrimSpace(body.SessionURL), Username: strings.TrimSpace(body.Username), Password: body.Password,
		ReadOnly: body.ReadOnly, DraftsOnly: body.DraftsOnly, AllowedRecipients: body.AllowedRecipients, DailySendLimit: body.DailySendLimit,
	}
	err := l.store.UpdateMCPGateway(r.Context(), func(cfg *config.MCPGatewayConfig) error {
		accounts := cfg.Connectors.Mailbox.Accounts
		index := slices.IndexFunc(accounts, func(a config.MCPMailboxAccount) bool { return a.Alias == alias })
		if account.Password == "" && index >= 0 {
			// An empty password keeps the stored one.
			account.Password = accounts[index].Password
		}
		if errValidate := validateMailboxAccount(account); errValidate != nil {
			return badRequest("%v", errValidate)
		}
		if index >= 0 {
			accounts[index] = account
		} else {
			accounts = append(accounts, account)
		}
		cfg.Connectors.Mailbox.Accounts = accounts
		return nil
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}

func (l *Linker) deleteMailbox(w http.ResponseWriter, r *http.Request) error {
	alias := r.PathValue("alias")
	found := false
	err := l.store.UpdateMCPGateway(r.Context(), func(cfg *config.MCPGatewayConfig) error {
		before := len(cfg.Connectors.Mailbox.Accounts)
		cfg.Connectors.Mailbox.Accounts = slices.DeleteFunc(cfg.Connectors.Mailbox.Accounts, func(a config.MCPMailboxAccount) bool { return a.Alias == alias })
		found = len(cfg.Connectors.Mailbox.Accounts) < before
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return &linkError{status: http.StatusNotFound, msg: fmt.Sprintf("no mailbox account %q", alias)}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}

// --- callback ---

func (l *Linker) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, ok := l.takePending(q.Get("state"))
	if !ok {
		writeCallbackPage(w, http.StatusBadRequest, "This sign-in link expired or was already used. Start it again from the gateway page.")
		return
	}
	var err error
	switch p.Kind {
	case "google":
		err = l.finishGoogle(r.Context(), p, q)
	case "matrix":
		err = l.finishMatrix(r.Context(), p, q)
	default:
		err = errors.New("unexpected sign-in")
	}
	if err != nil {
		log.WithFields(log.Fields{"component": "mcp-gateway", "connector": p.Kind}).Warnf("mcp gateway: linking failed: %v", err)
		writeCallbackPage(w, http.StatusBadGateway, "Linking failed: "+err.Error())
		return
	}
	log.WithFields(log.Fields{"component": "mcp-gateway", "connector": p.Kind}).Info("mcp gateway: account linked")
	http.Redirect(w, r, PanelPath+"?linked="+url.QueryEscape(p.Kind), http.StatusFound)
}

func writeCallbackPage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	escaped := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(message)
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>MCP gateway</title><body style="font-family:system-ui;max-width:40rem;margin:3rem auto;padding:0 1rem"><h1>MCP gateway</h1><p>%s</p><p><a href="%s">Back to the gateway page</a></p>`, escaped, PanelPath)
}

// --- HTTP ---

// doJSON sends a request (form or JSON body) and decodes a JSON response.
func (l *Linker) doJSON(ctx context.Context, method, target, authorization string, form url.Values, body any, out any) error {
	var reader io.Reader
	contentType := ""
	switch {
	case form != nil:
		reader, contentType = strings.NewReader(form.Encode()), "application/x-www-form-urlencoded"
	case body != nil:
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader, contentType = strings.NewReader(string(data)), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithField("component", "mcp-gateway").Debugf("mcp gateway: close response body: %v", errClose)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxLinkResponse))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s answered %d: %s", req.URL.Host, resp.StatusCode, summarizeBody(data))
	}
	if out == nil {
		return nil
	}
	if err = json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s sent an unexpected response", req.URL.Host)
	}
	return nil
}

// summarizeBody returns the error fields of a JSON error body, never tokens.
func summarizeBody(data []byte) string {
	var body struct {
		Error            any    `json:"error"`
		ErrorDescription string `json:"error_description"`
		ErrCode          string `json:"errcode"`
	}
	if json.Unmarshal(data, &body) == nil {
		parts := []string{}
		if body.ErrCode != "" {
			parts = append(parts, body.ErrCode)
		}
		if body.Error != nil {
			parts = append(parts, fmt.Sprint(body.Error))
		}
		if body.ErrorDescription != "" {
			parts = append(parts, body.ErrorDescription)
		}
		if len(parts) > 0 {
			return strings.Join(parts, ": ")
		}
	}
	return "unexpected response"
}
