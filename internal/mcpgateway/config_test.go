package mcpgateway

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
)

func TestExposedToolNameStaysWithinClientLimits(t *testing.T) {
	cases := []struct{ upstream, tool string }{
		{"github", "create_issue"},
		{"docs", "search.pages/v2"},
		{strings.Repeat("u", 32), strings.Repeat("t", 100)},
		{"a", "ünïcödé"},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		name := exposedToolName(tc.upstream, tc.tool)
		if len(name) > maxToolNameLength {
			t.Fatalf("%q is %d characters", name, len(name))
		}
		for i := 0; i < len(name); i++ {
			if !isNameByte(name[i]) {
				t.Fatalf("%q contains %q", name, name[i])
			}
		}
		if upstream, ok := splitToolName(name); !ok || upstream != tc.upstream {
			t.Fatalf("split(%q) = %q, %v", name, upstream, ok)
		}
		if seen[name] {
			t.Fatalf("duplicate name %q", name)
		}
		seen[name] = true
	}
	if got := exposedToolName("github", "create_issue"); got != "github__create_issue" {
		t.Fatalf("clean name = %q", got)
	}
	if exposedToolName("a", "x.y") == exposedToolName("a", "x/y") {
		t.Fatal("sanitized names collide")
	}
}

func TestNormalizeSettings(t *testing.T) {
	t.Setenv("MCPGW_TEST_TOKEN", "secret-value")
	got, errs := normalizeSettings(config.MCPGatewayConfig{
		Enabled:      true,
		ToolCacheTTL: "30s",
		Upstreams: []config.MCPGatewayUpstream{
			{Name: "ok", URL: "https://mcp.example.com/mcp", Headers: map[string]string{"Authorization": "Bearer ${MCPGW_TEST_TOKEN}", "X-Literal": "$keep"}},
			{Name: "bad_name", URL: "https://example.com"},
			{Name: "nourl"},
			{Name: "OK", URL: "https://dup.example.com"},
			{Name: "off", Disabled: true, URL: "https://example.com"},
			{Name: "cmd", Transport: "stdio", Command: "server", Env: map[string]string{"TOKEN": "${MCPGW_TEST_TOKEN}"}, Timeout: "2m"},
			{Name: "weird", Transport: "websocket", URL: "https://example.com"},
		},
		Keys: []config.MCPGatewayKeyAccess{{APIKey: "k1", Upstreams: []string{"ok"}}, {APIKey: "gone", Upstreams: []string{"ok"}}},
	}, []string{"k1", "k2"})
	if len(errs) != 4 {
		t.Fatalf("errors = %v, want 4", errs)
	}
	if got.toolTTL != 30*time.Second || len(got.upstreams) != 2 {
		t.Fatalf("settings = %+v", got)
	}
	ok := got.upstreams[0]
	if ok.Headers["Authorization"] != "Bearer secret-value" || ok.Headers["X-Literal"] != "$keep" {
		t.Fatalf("headers = %v", ok.Headers)
	}
	cmd := got.upstreams[1]
	if cmd.Timeout != 2*time.Minute || len(cmd.Env) != 1 || cmd.Env[0] != "TOKEN=secret-value" {
		t.Fatalf("stdio spec = %+v", cmd)
	}
	cfgKey := func(key string) Principal { return Principal{Key: key, Provider: sdkaccess.DefaultAccessProviderName} }
	if !got.allows(cfgKey("k1"), "ok") || got.allows(cfgKey("k1"), "cmd") || !got.allows(cfgKey("k2"), "cmd") {
		t.Fatal("allowlist mismatch")
	}
	// A config key from another generation fails closed; other providers'
	// principals are not config keys.
	if got.allows(cfgKey("k3"), "cmd") || !got.allows(Principal{Key: "k3", Provider: "plugin"}, "cmd") {
		t.Fatal("generation check mismatch")
	}
	// Membership comes before the allowlist: a key removed from api-keys, or
	// accepted from another configuration, is denied even though an
	// allowlist entry still names it.
	if got.allows(cfgKey("gone"), "ok") {
		t.Fatal("allowlist entry granted a key that is not in this configuration")
	}
	if len(ok.secrets) == 0 || !slices.Contains(ok.secrets, "secret-value") || !slices.Contains(cmd.secrets, "secret-value") {
		t.Fatalf("secrets not collected: %v %v", ok.secrets, cmd.secrets)
	}
}

func TestKeyIDDoesNotRevealKey(t *testing.T) {
	id := KeyID("sk-very-secret")
	if strings.Contains(id, "secret") || !strings.HasPrefix(id, "sha256:") || id != KeyID("sk-very-secret") {
		t.Fatalf("KeyID = %q", id)
	}
}
