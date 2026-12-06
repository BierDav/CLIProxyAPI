package mcpgateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func findSpec(t *testing.T, specs []upstreamSpec, name string) upstreamSpec {
	t.Helper()
	for _, spec := range specs {
		if spec.Name == name {
			return spec
		}
	}
	t.Fatalf("no upstream %q in %d specs", name, len(specs))
	return upstreamSpec{}
}

func envValue(spec upstreamSpec, key string) string {
	for _, kv := range spec.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

func TestConnectorSpecsNothingLinked(t *testing.T) {
	specs, errs := connectorSpecs(config.MCPGatewayConnectors{
		Google: config.MCPGoogleConnector{ClientID: "id", ClientSecret: "secret"},
		Matrix: config.MCPMatrixConnector{URL: "https://matrix-mcp.example.com/mcp"},
	})
	if len(specs) != 0 || len(errs) != 0 {
		t.Fatalf("specs = %d, errs = %v; want none", len(specs), errs)
	}
}

func TestGoogleConnectorWritesWorkspaceCredentials(t *testing.T) {
	dir := t.TempDir()
	specs, errs := connectorSpecs(config.MCPGatewayConnectors{
		StateDir: dir,
		Google: config.MCPGoogleConnector{
			ClientID: "client-id-1", ClientSecret: "client-secret-1",
			Account: &config.MCPGoogleAccount{Email: "me+x@gmail.com", RefreshToken: "refresh-token-1", Scopes: []string{"a", "b"}},
		},
	})
	if len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
	spec := findSpec(t, specs, ConnectorGoogle)
	if spec.Command != "workspace-mcp" || !slices.Equal(spec.Args, []string{"--single-user", "--tools", "gmail", "calendar", "contacts"}) {
		t.Fatalf("command = %q %v", spec.Command, spec.Args)
	}
	if !slices.Contains(spec.Exclude, "start_google_auth") {
		t.Fatalf("exclude = %v, want start_google_auth hidden", spec.Exclude)
	}
	if spec.fixedArgs["user_google_email"] != "me+x@gmail.com" {
		t.Fatalf("fixed args = %v", spec.fixedArgs)
	}
	credsDir := envValue(spec, "WORKSPACE_MCP_CREDENTIALS_DIR")
	if credsDir != filepath.Join(dir, ConnectorGoogle) || envValue(spec, "USER_GOOGLE_EMAIL") != "me+x@gmail.com" {
		t.Fatalf("env = %v", spec.Env)
	}
	if !slices.Contains(spec.secrets, "refresh-token-1") || !slices.Contains(spec.secrets, "client-secret-1") {
		t.Fatalf("secrets do not cover the refresh token and client secret")
	}
	if errPrepare := spec.prepare(); errPrepare != nil {
		t.Fatal(errPrepare)
	}
	data, errRead := os.ReadFile(filepath.Join(credsDir, "me%2Bx@gmail.com.json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	var creds map[string]any
	if errJSON := json.Unmarshal(data, &creds); errJSON != nil {
		t.Fatal(errJSON)
	}
	if creds["refresh_token"] != "refresh-token-1" || creds["client_id"] != "client-id-1" || creds["token_uri"] != googleTokenURI {
		t.Fatalf("creds = %v", creds)
	}
	info, _ := os.Stat(filepath.Join(credsDir, "me%2Bx@gmail.com.json"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	// A different refresh token is a different connection.
	specs2, _ := connectorSpecs(config.MCPGatewayConnectors{
		StateDir: dir,
		Google: config.MCPGoogleConnector{
			ClientID: "client-id-1", ClientSecret: "client-secret-1",
			Account: &config.MCPGoogleAccount{Email: "me+x@gmail.com", RefreshToken: "refresh-token-2", Scopes: []string{"a", "b"}},
		},
	})
	if sameConnection(spec, findSpec(t, specs2, ConnectorGoogle)) {
		t.Fatal("a new refresh token must reconnect")
	}
}

func TestGoogleConnectorNeedsClient(t *testing.T) {
	_, errs := connectorSpecs(config.MCPGatewayConnectors{
		Google: config.MCPGoogleConnector{Account: &config.MCPGoogleAccount{Email: "me@gmail.com", RefreshToken: "refresh-token-1"}},
	})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "client-id") {
		t.Fatalf("errs = %v", errs)
	}
}

func decryptMailboxCredentials(t *testing.T, data []byte, passphrase string) map[string]string {
	t.Helper()
	var stored map[string]string
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	decode := func(k string) []byte {
		b, err := base64.StdEncoding.DecodeString(stored[k])
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		return b
	}
	salt, iv, tag, body := decode("salt"), decode("iv"), decode("authTag"), decode("data")
	if len(salt) != 32 || len(iv) != 16 || len(tag) != 16 {
		t.Fatalf("salt %d, iv %d, tag %d bytes", len(salt), len(iv), len(tag))
	}
	key, _ := pbkdf2.Key(sha256.New, passphrase, salt, 100_000, 32)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCMWithNonceSize(block, 16)
	plain, err := gcm.Open(nil, iv, append(body, tag...), nil)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	var creds map[string]string
	if err = json.Unmarshal(plain, &creds); err != nil {
		t.Fatal(err)
	}
	return creds
}

func TestMailboxConnectorWritesAccounts(t *testing.T) {
	dir := t.TempDir()
	limit := 5
	connectors := config.MCPGatewayConnectors{
		StateDir: dir,
		Mailbox: config.MCPMailboxConnector{Accounts: []config.MCPMailboxAccount{
			{Alias: "stalwart", Provider: "jmap", Email: "me@example.com", Host: "mail.example.com", Password: "jmap-password"},
			{Alias: "w4y", Provider: "imap", Email: "me@example.at", Host: "imap.example.at", SMTPHost: "smtp.example.at", Username: "login", Password: "imap-password", ReadOnly: true, DailySendLimit: &limit},
			{Alias: "bad alias", Provider: "imap", Email: "x@example.at", Host: "h", SMTPHost: "s", Password: "p"},
		}},
	}
	specs, errs := connectorSpecs(connectors)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "bad alias") {
		t.Fatalf("errs = %v, want the invalid alias reported", errs)
	}
	spec := findSpec(t, specs, ConnectorMailbox)
	findSpec(t, specs, ConnectorHub)
	configDir := envValue(spec, "MAILBOX_MCP_CONFIG_DIR")
	passphrase := envValue(spec, "MAILBOX_MCP_PASSPHRASE")
	if passphrase != mailboxPassphrase() || len(passphrase) != 64 {
		t.Fatalf("passphrase not set from the process passphrase")
	}
	for _, hidden := range mailboxHiddenTools {
		if !slices.Contains(spec.Exclude, hidden) {
			t.Fatalf("%s is not hidden", hidden)
		}
	}
	// A stale account directory from an earlier configuration is removed.
	if err := os.MkdirAll(filepath.Join(configDir, "accounts", "old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := spec.prepare(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(configDir, "accounts", "old")); !os.IsNotExist(err) {
		t.Fatal("stale account directory kept")
	}
	data, err := os.ReadFile(filepath.Join(configDir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Accounts map[string]map[string]any `json:"accounts"`
	}
	if err = json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	w4y := file.Accounts["w4y"]
	if w4y["provider"] != "imap" || w4y["port"] != float64(993) || w4y["smtpPort"] != float64(587) || w4y["readOnly"] != true || w4y["dailySendLimit"] != float64(5) {
		t.Fatalf("w4y = %v", w4y)
	}
	if file.Accounts["stalwart"]["provider"] != "jmap" || len(file.Accounts) != 2 {
		t.Fatalf("accounts = %v", file.Accounts)
	}
	raw, err := os.ReadFile(filepath.Join(configDir, "accounts", "w4y", "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if creds := decryptMailboxCredentials(t, raw, passphrase); creds["username"] != "login" || creds["password"] != "imap-password" {
		t.Fatalf("creds = %v", creds)
	}
	raw, _ = os.ReadFile(filepath.Join(configDir, "accounts", "stalwart", "credentials.json"))
	if creds := decryptMailboxCredentials(t, raw, passphrase); creds["username"] != "me@example.com" {
		t.Fatalf("jmap username = %q, want the email", creds["username"])
	}
	if !slices.Contains(spec.secrets, "imap-password") || !slices.Contains(spec.secrets, "jmap-password") {
		t.Fatal("passwords are not redacted")
	}
}

func TestMatrixAndMoodleConnectors(t *testing.T) {
	specs, errs := connectorSpecs(config.MCPGatewayConnectors{
		Matrix: config.MCPMatrixConnector{URL: "https://matrix-mcp.example.com/mcp", Account: &config.MCPMatrixAccount{UserID: "@me:example.com", DeviceID: "DEV", AccessToken: "matrix-token"}},
		Moodle: config.MCPMoodleConnector{Account: &config.MCPMoodleAccount{URL: "https://moodle.example.edu", Token: "moodle-token"}},
	})
	if len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
	matrix := findSpec(t, specs, ConnectorMatrix)
	if matrix.Transport != transportStreamableHTTP || matrix.Headers["Authorization"] != "Bearer matrix-token" {
		t.Fatalf("matrix = %+v", matrix)
	}
	moodle := findSpec(t, specs, ConnectorMoodle)
	if moodle.Command != "moodle-mcp" || envValue(moodle, "MOODLE_TOKEN") != "moodle-token" || !slices.Contains(moodle.Exclude, "moodle_course_files") {
		t.Fatalf("moodle = %+v", moodle)
	}
	hubSpec := findSpec(t, specs, ConnectorHub)
	if hubSpec.Transport != transportNative || !slices.Contains(hubSpec.secrets, "moodle-token") {
		t.Fatalf("hub = %+v", hubSpec)
	}
}

func TestConnectorDisabledKeepsHub(t *testing.T) {
	specs, _ := connectorSpecs(config.MCPGatewayConnectors{
		Moodle: config.MCPMoodleConnector{MCPConnectorServer: config.MCPConnectorServer{Disabled: true}, Account: &config.MCPMoodleAccount{URL: "https://m.example.edu", Token: "moodle-token"}},
	})
	if len(specs) != 1 || specs[0].Name != ConnectorHub {
		t.Fatalf("specs = %v, want only the hub", specs)
	}
}

func TestConnectorNameCollisionWithUpstream(t *testing.T) {
	settings, errs := normalizeSettings(config.MCPGatewayConfig{
		Enabled:   true,
		Upstreams: []config.MCPGatewayUpstream{{Name: "moodle", Transport: transportStdio, Command: "x"}},
		Connectors: config.MCPGatewayConnectors{
			Moodle: config.MCPMoodleConnector{Account: &config.MCPMoodleAccount{URL: "https://m.example.edu", Token: "moodle-token"}},
		},
	}, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "duplicate") {
		t.Fatalf("errs = %v", errs)
	}
	if len(settings.upstreams) != 2 || settings.upstreams[0].Command != "x" {
		t.Fatalf("upstreams = %v; the configured upstream must win", settings.upstreams)
	}
}

func TestHubUpstreamConnectsInProcess(t *testing.T) {
	gw := newGateway(config.MCPGatewayConfig{
		Enabled: true,
		Connectors: config.MCPGatewayConnectors{
			Moodle: config.MCPMoodleConnector{MCPConnectorServer: config.MCPConnectorServer{Disabled: true}, Account: &config.MCPMoodleAccount{URL: "https://m.example.edu", Token: "moodle-token"}},
		},
	}, nil, 5*time.Second)
	defer gw.Close()
	gw.UpstreamTools(context.Background(), ConnectorHub)
	status, ok := gw.UpstreamStatus(ConnectorHub)
	if !ok || status.State != stateConnected || status.Transport != transportNative {
		t.Fatalf("status = %+v, ok = %v", status, ok)
	}
}
