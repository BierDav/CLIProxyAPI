package mcpgateway

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/mcpgateway/hub"
)

// Built-in connectors (docs/mcp-gateway.md, "Connectors"). Each linked account
// becomes an upstream: the gateway runs the connector's server and hands it the
// credentials, so clients never see them.

const (
	transportNative = "native"

	// Default upstream names. A connector's name setting overrides them.
	ConnectorGoogle  = "google"
	ConnectorMailbox = "mail"
	ConnectorMatrix  = "matrix"
	ConnectorMoodle  = "moodle"
	ConnectorHub     = "hub"

	googleTokenURI = "https://oauth2.googleapis.com/token"
)

// GoogleScopes are requested when a Google account is linked: Gmail, Calendar
// and Contacts as workspace-mcp uses them, plus the identity scopes.
var GoogleScopes = []string{
	"openid",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/gmail.readonly",
	"https://www.googleapis.com/auth/gmail.send",
	"https://www.googleapis.com/auth/gmail.compose",
	"https://www.googleapis.com/auth/gmail.modify",
	"https://www.googleapis.com/auth/gmail.labels",
	"https://www.googleapis.com/auth/gmail.settings.basic",
	"https://www.googleapis.com/auth/calendar",
	"https://www.googleapis.com/auth/calendar.readonly",
	"https://www.googleapis.com/auth/calendar.events",
	"https://www.googleapis.com/auth/contacts",
	"https://www.googleapis.com/auth/contacts.readonly",
	"https://www.googleapis.com/auth/contacts.other.readonly",
}

// Tools each connector hides by default: account management and interactive
// logins belong to the gateway page, not to clients.
var (
	googleHiddenTools  = []string{"start_google_auth"}
	mailboxHiddenTools = []string{"authenticate", "reauth", "remove_account"}
	// Moodle-MCP's file tools return download URLs that carry the token, and
	// its setup tools describe local configuration.
	moodleHiddenTools = []string{"moodle_setup_guide", "moodle_config_status", "moodle_course_files", "moodle_download_week"}
)

var mailboxAliasPattern = func(alias string) bool {
	if alias == "" || len(alias) > 64 {
		return false
	}
	for _, r := range alias {
		if !(r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

// mailboxPassphrase encrypts mailbox-mcp's credential files. The files are
// rewritten from the configuration on every start of the server, so a
// passphrase per process is enough and never needs to be stored.
var mailboxPassphrase = sync.OnceValue(func() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("mcp gateway: no randomness for the mailbox passphrase: %v", err))
	}
	return hex.EncodeToString(buf)
})

// connectorStateDir is where connector files live.
func connectorStateDir(c config.MCPGatewayConnectors) string {
	if dir := strings.TrimSpace(c.StateDir); dir != "" {
		return dir
	}
	return filepath.Join(os.TempDir(), "cliproxy-mcp-gateway")
}

// connectorUpstream turns a connector's server settings into an upstream entry
// with the connector's defaults.
func connectorUpstream(server config.MCPConnectorServer, name, command string, args []string, hidden []string) config.MCPGatewayUpstream {
	raw := config.MCPGatewayUpstream{
		Name:         strings.TrimSpace(server.Name),
		Transport:    transportStdio,
		Command:      strings.TrimSpace(server.Command),
		Args:         slices.Clone(server.Args),
		IncludeTools: slices.Clone(server.IncludeTools),
		ExcludeTools: append(slices.Clone(hidden), server.ExcludeTools...),
		Timeout:      server.Timeout,
		Env:          map[string]string{},
	}
	if raw.Name == "" {
		raw.Name = name
	}
	if raw.Command == "" {
		raw.Command = command
	}
	if len(raw.Args) == 0 {
		raw.Args = slices.Clone(args)
	}
	for key, value := range server.Env {
		raw.Env[key] = value
	}
	return raw
}

// fingerprint hashes the inputs of generated files, so a change to them
// reconnects the upstream.
func fingerprint(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// connectorSpecs returns the upstreams of every connector that has a linked
// account and is not disabled.
func connectorSpecs(c config.MCPGatewayConnectors) ([]upstreamSpec, []error) {
	var specs []upstreamSpec
	var errs []error
	add := func(spec upstreamSpec, err error) {
		if err != nil {
			errs = append(errs, err)
			return
		}
		specs = append(specs, spec)
	}
	stateDir := connectorStateDir(c)
	accounts := hub.Accounts{}

	if g := c.Google; g.Account != nil && strings.TrimSpace(g.Account.RefreshToken) != "" {
		clientID, clientSecret := expandEnvRefs(strings.TrimSpace(g.ClientID)), expandEnvRefs(strings.TrimSpace(g.ClientSecret))
		accounts.Google = &hub.GoogleAccount{Email: g.Account.Email, RefreshToken: g.Account.RefreshToken, ClientID: clientID, ClientSecret: clientSecret}
		if !g.Disabled {
			add(googleSpec(g, clientID, clientSecret, stateDir))
		}
	}
	if m := c.Mailbox; len(m.Accounts) > 0 {
		valid := make([]config.MCPMailboxAccount, 0, len(m.Accounts))
		for _, account := range m.Accounts {
			if errAccount := validateMailboxAccount(account); errAccount != nil {
				errs = append(errs, errAccount)
				continue
			}
			valid = append(valid, account)
		}
		accounts.Mailboxes = valid
		if !m.Disabled && len(valid) > 0 {
			add(mailboxSpec(m, valid, stateDir))
		}
	}
	if m := c.Matrix; m.Account != nil && !m.Disabled {
		add(matrixSpec(m))
	}
	if m := c.Moodle; m.Account != nil && strings.TrimSpace(m.Account.Token) != "" {
		account := *m.Account
		accounts.Moodle = &account
		if !m.Disabled {
			add(moodleSpec(m))
		}
	}
	if accounts.Google != nil || len(accounts.Mailboxes) > 0 || accounts.Moodle != nil {
		specs = append(specs, hubSpec(accounts))
	}
	return specs, errs
}

func googleSpec(g config.MCPGoogleConnector, clientID, clientSecret, stateDir string) (upstreamSpec, error) {
	account := g.Account
	if clientID == "" || clientSecret == "" {
		return upstreamSpec{}, errors.New("google connector needs client-id and client-secret")
	}
	if strings.TrimSpace(account.Email) == "" {
		return upstreamSpec{}, errors.New("google connector account has no email")
	}
	raw := connectorUpstream(g.MCPConnectorServer, ConnectorGoogle, "workspace-mcp",
		[]string{"--single-user", "--tools", "gmail", "calendar", "contacts"}, googleHiddenTools)
	dir := filepath.Join(stateDir, raw.Name)
	raw.Env["WORKSPACE_MCP_CREDENTIALS_DIR"] = dir
	raw.Env["USER_GOOGLE_EMAIL"] = account.Email
	raw.Env["GOOGLE_OAUTH_CLIENT_ID"] = clientID
	raw.Env["GOOGLE_OAUTH_CLIENT_SECRET"] = clientSecret
	spec, err := normalizeUpstream(raw)
	if err != nil {
		return spec, err
	}
	scopes := account.Scopes
	if len(scopes) == 0 {
		scopes = GoogleScopes
	}
	creds := map[string]any{
		"token":         nil,
		"refresh_token": account.RefreshToken,
		"token_uri":     googleTokenURI,
		"client_id":     clientID,
		"client_secret": clientSecret,
		"scopes":        scopes,
		"expiry":        nil,
	}
	spec.secrets = appendSecret(spec.secrets, account.RefreshToken)
	spec.fingerprint = fingerprint(creds)
	// workspace-mcp in single-user mode still lists user_google_email as a
	// required argument. The gateway fills it in, so clients never ask for it.
	spec.fixedArgs = map[string]string{"user_google_email": account.Email}
	file := filepath.Join(dir, workspaceCredentialName(account.Email))
	spec.prepare = func() error {
		data, errMarshal := json.Marshal(creds)
		if errMarshal != nil {
			return errMarshal
		}
		return writePrivateFile(file, data)
	}
	return spec, nil
}

// workspaceCredentialName is workspace-mcp's credential file name for email:
// Python's urllib.parse.quote(email, safe="@._-") plus ".json".
func workspaceCredentialName(email string) string {
	var b strings.Builder
	for _, c := range []byte(email) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("_.-~@", c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String() + ".json"
}

func validateMailboxAccount(a config.MCPMailboxAccount) error {
	if !mailboxAliasPattern(a.Alias) {
		return fmt.Errorf("mailbox account alias %q must be letters, digits, '_' or '-'", a.Alias)
	}
	switch a.Provider {
	case "imap":
		if strings.TrimSpace(a.SMTPHost) == "" {
			return fmt.Errorf("mailbox account %q needs an smtp-host", a.Alias)
		}
	case "jmap":
	default:
		return fmt.Errorf("mailbox account %q has unknown provider %q (imap or jmap)", a.Alias, a.Provider)
	}
	if strings.TrimSpace(a.Host) == "" || strings.TrimSpace(a.Email) == "" || a.Password == "" {
		return fmt.Errorf("mailbox account %q needs email, host and password", a.Alias)
	}
	return nil
}

// mailboxAccountEntry is one account in mailbox-mcp's accounts.json.
type mailboxAccountEntry struct {
	Provider          string   `json:"provider"`
	Email             string   `json:"email"`
	Host              string   `json:"host"`
	Port              int      `json:"port,omitempty"`
	SMTPHost          string   `json:"smtpHost,omitempty"`
	SMTPPort          int      `json:"smtpPort,omitempty"`
	SessionURL        string   `json:"sessionUrl,omitempty"`
	ReadOnly          bool     `json:"readOnly,omitempty"`
	DraftsOnly        bool     `json:"draftsOnly,omitempty"`
	AllowedRecipients []string `json:"allowedRecipients,omitempty"`
	DailySendLimit    *int     `json:"dailySendLimit,omitempty"`
}

func mailboxSpec(m config.MCPMailboxConnector, accounts []config.MCPMailboxAccount, stateDir string) (upstreamSpec, error) {
	raw := connectorUpstream(m.MCPConnectorServer, ConnectorMailbox, "mailbox-mcp", nil, mailboxHiddenTools)
	dir := filepath.Join(stateDir, raw.Name)
	passphrase := mailboxPassphrase()
	raw.Env["MAILBOX_MCP_CONFIG_DIR"] = dir
	raw.Env["MAILBOX_MCP_PASSPHRASE"] = passphrase
	spec, err := normalizeUpstream(raw)
	if err != nil {
		return spec, err
	}
	entries := make(map[string]mailboxAccountEntry, len(accounts))
	for _, a := range accounts {
		entry := mailboxAccountEntry{
			Provider:          a.Provider,
			Email:             strings.TrimSpace(a.Email),
			Host:              strings.TrimSpace(a.Host),
			ReadOnly:          a.ReadOnly,
			DraftsOnly:        a.DraftsOnly,
			AllowedRecipients: a.AllowedRecipients,
			DailySendLimit:    a.DailySendLimit,
		}
		if a.Provider == "imap" {
			entry.Port, entry.SMTPHost, entry.SMTPPort = a.Port, strings.TrimSpace(a.SMTPHost), a.SMTPPort
			if entry.Port == 0 {
				entry.Port = 993
			}
			if entry.SMTPPort == 0 {
				entry.SMTPPort = 587
			}
		} else {
			entry.SessionURL = strings.TrimSpace(a.SessionURL)
		}
		entries[a.Alias] = entry
		spec.secrets = appendSecret(spec.secrets, a.Password)
	}
	spec.fingerprint = fingerprint(accounts)
	spec.prepare = func() error {
		accountsDir := filepath.Join(dir, "accounts")
		if errDir := os.MkdirAll(accountsDir, 0o700); errDir != nil {
			return errDir
		}
		// Remove accounts that are no longer configured, keep mailbox-mcp's
		// own state (send log, transactions) in place.
		existing, _ := os.ReadDir(accountsDir)
		for _, e := range existing {
			if _, ok := entries[e.Name()]; !ok {
				_ = os.RemoveAll(filepath.Join(accountsDir, e.Name()))
			}
		}
		for _, a := range accounts {
			username := strings.TrimSpace(a.Username)
			if username == "" {
				username = strings.TrimSpace(a.Email)
			}
			data, errEncrypt := encryptMailboxCredentials(username, a.Password, passphrase)
			if errEncrypt != nil {
				return errEncrypt
			}
			if errWrite := writePrivateFile(filepath.Join(accountsDir, a.Alias, "credentials.json"), data); errWrite != nil {
				return errWrite
			}
		}
		data, errMarshal := json.MarshalIndent(map[string]any{"accounts": entries}, "", "  ")
		if errMarshal != nil {
			return errMarshal
		}
		return writePrivateFile(filepath.Join(dir, "accounts.json"), data)
	}
	return spec, nil
}

// encryptMailboxCredentials writes mailbox-mcp's credentials.json format
// (src/auth/credentials.ts): PBKDF2-SHA256 with 100000 iterations and a
// 32-byte salt, AES-256-GCM with a 16-byte IV, every field base64.
func encryptMailboxCredentials(username, password, passphrase string) ([]byte, error) {
	salt := make([]byte, 32)
	iv := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, 100_000, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return nil, err
	}
	plaintext, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, iv, plaintext, nil)
	data, tag := sealed[:len(sealed)-gcm.Overhead()], sealed[len(sealed)-gcm.Overhead():]
	return json.MarshalIndent(map[string]string{
		"salt":    base64.StdEncoding.EncodeToString(salt),
		"iv":      base64.StdEncoding.EncodeToString(iv),
		"authTag": base64.StdEncoding.EncodeToString(tag),
		"data":    base64.StdEncoding.EncodeToString(data),
	}, "", "  ")
}

func matrixSpec(m config.MCPMatrixConnector) (upstreamSpec, error) {
	name := strings.TrimSpace(m.Name)
	if name == "" {
		name = ConnectorMatrix
	}
	if strings.TrimSpace(m.URL) == "" {
		return upstreamSpec{}, errors.New("matrix connector needs the url of matrix-mcp")
	}
	return normalizeUpstream(config.MCPGatewayUpstream{
		Name:         name,
		Transport:    transportStreamableHTTP,
		URL:          m.URL,
		Headers:      map[string]string{"Authorization": "Bearer " + m.Account.AccessToken},
		IncludeTools: m.IncludeTools,
		ExcludeTools: m.ExcludeTools,
		Timeout:      m.Timeout,
	})
}

func moodleSpec(m config.MCPMoodleConnector) (upstreamSpec, error) {
	raw := connectorUpstream(m.MCPConnectorServer, ConnectorMoodle, "moodle-mcp", nil, moodleHiddenTools)
	raw.Env["MOODLE_URL"] = m.Account.URL
	raw.Env["MOODLE_TOKEN"] = m.Account.Token
	return normalizeUpstream(raw)
}

// hubSpec serves the gateway's own tools in-process.
func hubSpec(accounts hub.Accounts) upstreamSpec {
	spec := upstreamSpec{Name: ConnectorHub, Transport: transportNative, fingerprint: fingerprint(accounts)}
	if accounts.Google != nil {
		spec.secrets = appendSecret(spec.secrets, accounts.Google.RefreshToken)
		spec.secrets = appendSecret(spec.secrets, accounts.Google.ClientSecret)
	}
	for _, m := range accounts.Mailboxes {
		spec.secrets = appendSecret(spec.secrets, m.Password)
	}
	if accounts.Moodle != nil {
		spec.secrets = appendSecret(spec.secrets, accounts.Moodle.Token)
	}
	spec.native = func() *mcp.Server { return hub.NewServer(accounts, hub.Options{}) }
	return spec
}

// writePrivateFile writes data readable only by this user, replacing the file
// atomically.
func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(data)
	}
	if errClose := tmp.Close(); err == nil {
		err = errClose
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
