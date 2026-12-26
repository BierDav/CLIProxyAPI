package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"

	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

// legacyConnectorsSection is an mcp-gateway.connectors section as the removed
// gateway page wrote it, with linked accounts.
const legacyConnectorsSection = `  connectors:
    public-url: https://admin.example.com
    state-dir: /var/lib/cliproxy-mcp
    google:
      client-id: ${GOOGLE_OAUTH_CLIENT_ID}
      client-secret: ${GOOGLE_OAUTH_CLIENT_SECRET}
      account:
        email: me@example.com
        refresh-token: google-refresh-token
        scopes: [openid]
    mailbox:
      accounts:
        - alias: work
          provider: imap
          email: me@example.com
          host: imap.example.com
          password: imap-password
          daily-send-limit: 20
    matrix:
      url: https://matrix-mcp.example.com/mcp
      homeserver: https://matrix.example.com
      account:
        user-id: "@me:example.com"
        device-id: DEVICE
        access-token: matrix-token
    moodle:
      disabled: true
      account:
        url: https://moodle.example.com
        token: moodle-token
`

func captureWarnings(t *testing.T) *test.Hook {
	t.Helper()
	hook := test.NewLocal(log.StandardLogger())
	t.Cleanup(hook.Reset)
	return hook
}

func warningsContaining(hook *test.Hook, text string) int {
	n := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel && strings.Contains(entry.Message, text) {
			n++
		}
	}
	return n
}

// An older configuration with linked connector accounts still loads in both
// layouts. The section is ignored with one warning, and its public-url still
// serves upload URLs.
func TestMCPGatewayLegacyConnectorsLoad(t *testing.T) {
	layouts := map[string]string{
		"legacy": "api-keys: [k]\nmcp-gateway:\n  enabled: true\n" + legacyConnectorsSection,
		"v8":     "config-version: 8\naccess:\n  api-keys: [k]\nmcp-gateway:\n  enabled: true\n" + legacyConnectorsSection,
	}
	for name, raw := range layouts {
		t.Run(name, func(t *testing.T) {
			hook := captureWarnings(t)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if errWrite := os.WriteFile(path, []byte(raw), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			cfg, errLoad := LoadConfig(path)
			if errLoad != nil {
				t.Fatalf("load: %v", errLoad)
			}
			if !cfg.MCPGateway.Enabled || len(cfg.APIKeys) != 1 {
				t.Fatalf("loaded = %+v keys=%v", cfg.MCPGateway, cfg.APIKeys)
			}
			if got := cfg.MCPGateway.EffectivePublicURL(); got != "https://admin.example.com" {
				t.Fatalf("EffectivePublicURL = %q", got)
			}
			if got := warningsContaining(hook, "moved to plugins"); got != 1 {
				t.Fatalf("moved-to-plugins warnings = %d, want 1", got)
			}
			if got := warningsContaining(hook, "connectors.public-url is deprecated"); got != 1 {
				t.Fatalf("public-url deprecation warnings = %d, want 1", got)
			}
			saved, _ := os.ReadFile(path)
			if !strings.Contains(string(saved), "refresh-token: google-refresh-token") || strings.Contains(string(saved), "# mcp-gateway.connectors") {
				t.Fatalf("load rewrote the connectors section:\n%s", saved)
			}
		})
	}
}

// A v8 configuration write keeps the old connectors section and every
// unrelated setting, and the result still validates and loads.
func TestMCPGatewayLegacyConnectorsSurviveV8Save(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\naccess:\n  api-keys: [k]\nchannel-model-prefix:\n  codex: cx\nmcp-gateway:\n  enabled: true\n  tool-cache-ttl: 2m\n  upstreams:\n    - name: docs\n      url: https://mcp.example.com/mcp\n  keys:\n    - api-key: k\n      upstreams: [docs]\n" + legacyConnectorsSection
	if errWrite := os.WriteFile(path, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	cfg.MCPGateway.Upstreams[0].ExcludeTools = []string{"delete"}
	if errSave := SaveConfigPreserveComments(path, cfg, true); errSave != nil {
		t.Fatal(errSave)
	}
	saved, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if errValidate := ValidateV8Config(saved); errValidate != nil {
		t.Fatalf("saved config does not validate: %v\n%s", errValidate, saved)
	}
	for _, want := range []string{"config-version: 8", "codex: cx", "tool-cache-ttl: 2m", "api-key: k", "public-url: https://admin.example.com", "refresh-token: google-refresh-token", "password: imap-password", "access-token: matrix-token", "token: moodle-token"} {
		if !strings.Contains(string(saved), want) {
			t.Fatalf("saved config lost %q:\n%s", want, saved)
		}
	}
	reloaded, errReload := LoadConfig(path)
	if errReload != nil {
		t.Fatal(errReload)
	}
	gw := reloaded.MCPGateway
	if !gw.Enabled || gw.ToolCacheTTL != "2m" || len(gw.Upstreams) != 1 || len(gw.Upstreams[0].ExcludeTools) != 1 || len(gw.Keys) != 1 || reloaded.ChannelModelPrefix["codex"] != "cx" {
		t.Fatalf("after save: %+v prefix=%v\n%s", gw, reloaded.ChannelModelPrefix, saved)
	}
}

// mcp-gateway.public-url wins over the deprecated location, which then draws
// no deprecation warning. A connectors section that only held settings does
// not claim that integrations were dropped.
func TestMCPGatewayPublicURL(t *testing.T) {
	hook := captureWarnings(t)
	cfg, errParse := ParseConfigBytes([]byte("mcp-gateway:\n  public-url: https://proxy.example.com\n  connectors:\n    public-url: https://admin.example.com\n"))
	if errParse != nil {
		t.Fatal(errParse)
	}
	if got := cfg.MCPGateway.EffectivePublicURL(); got != "https://proxy.example.com" {
		t.Fatalf("EffectivePublicURL = %q", got)
	}
	if n := warningsContaining(hook, "mcp-gateway"); n != 0 {
		t.Fatalf("got %d mcp-gateway warnings, want none", n)
	}
	encoded, errMarshal := json.Marshal(cfg.MCPGateway)
	if errMarshal != nil || strings.Contains(string(encoded), "admin.example.com") {
		t.Fatalf("legacy connectors leak into JSON: %s (%v)", encoded, errMarshal)
	}
}

// Saving keeps connectors values byte for byte: an unquoted password that
// looks like an octal number stays a string and is not rewritten as 668.
func TestMCPGatewayLegacyConnectorsSaveLossless(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\naccess:\n  api-keys: [k]\nmcp-gateway:\n  enabled: true\n  connectors:\n    public-url: https://admin.example.com\n    mailbox:\n      accounts:\n        - alias: work\n          password: 001234\n          port: 0x3e1\n"
	if errWrite := os.WriteFile(path, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	cfg.MCPGateway.ToolCacheTTL = "2m"
	if errSave := SaveConfigPreserveComments(path, cfg, true); errSave != nil {
		t.Fatal(errSave)
	}
	saved, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	for _, want := range []string{"password: 001234", "port: 0x3e1", "tool-cache-ttl: 2m"} {
		if !strings.Contains(string(saved), want) {
			t.Fatalf("saved config lost %q:\n%s", want, saved)
		}
	}
	reloaded, errReload := LoadConfig(path)
	if errReload != nil {
		t.Fatal(errReload)
	}
	if got := reloaded.MCPGateway.EffectivePublicURL(); got != "https://admin.example.com" {
		t.Fatalf("EffectivePublicURL = %q", got)
	}
}
