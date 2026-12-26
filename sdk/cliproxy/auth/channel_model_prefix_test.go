package auth

import (
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestChannelModelPrefixExecutionModel(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{ChannelModelPrefix: internalconfig.DefaultChannelModelPrefix()})
	mgr.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"codex": {
			{Name: "gpt-6.1-sol", Alias: "codex/gpt-6.1-sol"},
			{Name: "gpt-5", Alias: "g5"},
			{Name: "gpt-6.1-sol(high)", Alias: "codex/gpt-6.1-sol-high"},
		},
	})

	codex := createAuthForChannel("codex")
	codex.Prefix = "codex-david"
	tests := []struct {
		auth  *Auth
		model string
		want  string
	}{
		{codex, "codex/gpt-6-sol", "gpt-6-sol"},
		{codex, "CODEX/gpt-6-sol", "gpt-6-sol"},
		{codex, "codex/gpt-6-sol(high)", "gpt-6-sol(high)"},
		{codex, "codex-david/gpt-6-sol", "gpt-6-sol"},
		// A configured alias that starts with the channel prefix still wins,
		// and the account prefix replaces the channel prefix.
		{codex, "codex/gpt-6.1-sol", "gpt-6.1-sol"},
		{codex, "codex-david/gpt-6.1-sol", "gpt-6.1-sol"},
		// An account name reaches the channel alias even when the alias's
		// upstream name differs from the rest.
		{codex, "codex/gpt-6.1-sol-high", "gpt-6.1-sol(high)"},
		{codex, "codex-david/gpt-6.1-sol-high", "gpt-6.1-sol(high)"},
		{codex, "codex-david/g5", "gpt-5"},
		// The rest after the channel prefix resolves through the aliases.
		{codex, "codex/g5", "gpt-5"},
		{codex, "gpt-6-sol", "gpt-6-sol"},
		{createAuthForChannel("claude"), "claude/claude-opus-5-5", "claude-opus-5-5"},
		{createAuthForChannel("antigravity"), "agy/gemini-4-neon", "gemini-4-neon"},
		// Other channels and API keys have no channel prefix.
		{createAuthForChannel("antigravity"), "antigravity/gemini-4-neon", "antigravity/gemini-4-neon"},
		{createAuthForChannel("meta"), "meta/muse", "meta/muse"},
		{&Auth{Provider: "codex", Attributes: map[string]string{"auth_kind": "apikey"}}, "codex/gpt-6-sol", "codex/gpt-6-sol"},
	}
	for _, tt := range tests {
		if got := mgr.ResolveExecutionModel(tt.auth, tt.model); got != tt.want {
			t.Errorf("ResolveExecutionModel(%s, %q) = %q, want %q", tt.auth.Provider, tt.model, got, tt.want)
		}
	}
}

func TestChannelModelPrefixOffWithoutConfig(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	if got := mgr.ResolveExecutionModel(createAuthForChannel("codex"), "codex/gpt-6-sol"); got != "codex/gpt-6-sol" {
		t.Fatalf("ResolveExecutionModel without channel-model-prefix = %q", got)
	}
}

func TestTrimChannelModelPrefix(t *testing.T) {
	for _, tt := range []struct {
		model, prefix, want string
		ok                  bool
	}{
		{"codex/gpt", "codex", "gpt", true},
		{"Codex/gpt", "codex", "gpt", true},
		{"codex/", "codex", "codex/", false},
		{"codexx/gpt", "codex", "codexx/gpt", false},
		{"codex-david/gpt", "codex", "codex-david/gpt", false},
		{"gpt", "", "gpt", false},
	} {
		got, ok := TrimChannelModelPrefix(tt.model, tt.prefix)
		if got != tt.want || ok != tt.ok {
			t.Errorf("TrimChannelModelPrefix(%q, %q) = %q, %v; want %q, %v", tt.model, tt.prefix, got, ok, tt.want, tt.ok)
		}
	}
}
