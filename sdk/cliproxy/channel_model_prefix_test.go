package cliproxy

import (
	"reflect"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func channelPrefixTestModels() []*ModelInfo {
	return []*ModelInfo{
		{ID: "gpt-6-sol", Name: "gpt-6-sol"},
		// A configured alias (non-fork) that already carries the channel prefix.
		{ID: "codex/gpt-6.1-sol", SourceModelID: "gpt-6.1-sol"},
		// A per-account alias without it.
		{ID: "gpt-6.1-sol-pin", SourceModelID: "gpt-6.1-sol"},
	}
}

func publishedIDs(models []*ModelInfo) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func TestApplyAuthModelPrefixesChannel(t *testing.T) {
	oauth := map[string]string{"auth_kind": "oauth"}
	tests := []struct {
		name  string
		auth  *coreauth.Auth
		force bool
		want  []string
	}{
		{
			name: "codex without account prefix",
			auth: &coreauth.Auth{Provider: "codex", Attributes: oauth},
			want: []string{"gpt-6-sol", "codex/gpt-6-sol", "codex/gpt-6.1-sol", "gpt-6.1-sol-pin"},
		},
		{
			name: "account prefix replaces the channel prefix",
			auth: &coreauth.Auth{Provider: "codex", Prefix: "codex-david", Attributes: oauth},
			want: []string{
				"gpt-6-sol", "codex/gpt-6-sol", "codex-david/gpt-6-sol",
				"codex/gpt-6.1-sol", "codex-david/gpt-6.1-sol",
				"gpt-6.1-sol-pin", "codex-david/gpt-6.1-sol-pin",
			},
		},
		{
			name:  "force-model-prefix keeps a prefixed account to its prefix",
			auth:  &coreauth.Auth{Provider: "codex", Prefix: "codex-david", Attributes: oauth},
			force: true,
			want:  []string{"codex-david/gpt-6-sol", "codex-david/gpt-6.1-sol", "codex-david/gpt-6.1-sol-pin"},
		},
		{
			name: "antigravity uses agy",
			auth: &coreauth.Auth{Provider: "antigravity", Attributes: oauth},
			want: []string{"gpt-6-sol", "agy/gpt-6-sol", "codex/gpt-6.1-sol", "gpt-6.1-sol-pin"},
		},
		{
			name: "api key auths keep the upstream behaviour",
			auth: &coreauth.Auth{Provider: "codex", Prefix: "team", Attributes: map[string]string{"auth_kind": "apikey"}},
			want: []string{
				"gpt-6-sol", "team/gpt-6-sol",
				"codex/gpt-6.1-sol", "team/codex/gpt-6.1-sol",
				"gpt-6.1-sol-pin", "team/gpt-6.1-sol-pin",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{ChannelModelPrefix: config.DefaultChannelModelPrefix()}
			cfg.ForceModelPrefix = tt.force
			got := publishedIDs(applyAuthModelPrefixes(channelPrefixTestModels(), tt.auth, cfg))
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("published %v, want %v", got, tt.want)
			}
		})
	}
}

func TestApplyAuthModelPrefixesExplicitAliasWins(t *testing.T) {
	models := []*ModelInfo{
		{ID: "gpt-6-sol"},
		{ID: "codex/gpt-6-sol", SourceModelID: "gpt-6-sol-mini"},
	}
	auth := &coreauth.Auth{Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}}
	got := applyAuthModelPrefixes(models, auth, &config.Config{ChannelModelPrefix: config.DefaultChannelModelPrefix()})
	if ids := publishedIDs(got); !reflect.DeepEqual(ids, []string{"gpt-6-sol", "codex/gpt-6-sol"}) {
		t.Fatalf("published %v", ids)
	}
	if got[1].SourceModelID != "gpt-6-sol-mini" {
		t.Fatalf("codex/gpt-6-sol must be the configured alias, not a generated copy")
	}
}

func TestApplyAuthModelPrefixesOffWithoutConfig(t *testing.T) {
	auth := &coreauth.Auth{Provider: "codex", Prefix: "codex-david", Attributes: map[string]string{"auth_kind": "oauth"}}
	got := publishedIDs(applyAuthModelPrefixes(channelPrefixTestModels(), auth, &config.Config{}))
	want := []string{
		"gpt-6-sol", "codex-david/gpt-6-sol",
		"codex/gpt-6.1-sol", "codex-david/codex/gpt-6.1-sol",
		"gpt-6.1-sol-pin", "codex-david/gpt-6.1-sol-pin",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("published %v, want %v", got, want)
	}
}

func TestApplyAuthModelPrefixesAccountPrefixOnly(t *testing.T) {
	models := []*ModelInfo{{ID: "claude-opus-5-6"}, {ID: "opus", SourceModelID: "claude-opus-5-6"}}
	cfg := &config.Config{ChannelModelPrefix: config.DefaultChannelModelPrefix(), AccountPrefixOnly: []string{" Claude "}}
	for _, tt := range []struct {
		name, provider, prefix, kind string
		want                         []string
	}{
		{"login", "claude", "claude-alex", "oauth", []string{"claude-alex/claude-opus-5-6", "claude-alex/opus"}},
		{"api key", "claude", "claude-api-alex", "apikey", []string{"claude-api-alex/claude-opus-5-6", "claude-api-alex/opus"}},
		{"login without prefix", "claude", "", "oauth", []string{"claude-opus-5-6", "claude/claude-opus-5-6", "opus"}},
		{"other provider", "antigravity", "agy-1", "oauth", []string{
			"claude-opus-5-6", "agy/claude-opus-5-6", "agy-1/claude-opus-5-6", "opus", "agy-1/opus"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			auth := &coreauth.Auth{Provider: tt.provider, Prefix: tt.prefix, Attributes: map[string]string{"auth_kind": tt.kind}}
			if got := publishedIDs(applyAuthModelPrefixes(models, auth, cfg)); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("published %v, want %v", got, tt.want)
			}
		})
	}
}

func TestApplyAuthModelPrefixesPrefixedNamesOnly(t *testing.T) {
	cfg := &config.Config{ChannelModelPrefix: config.DefaultChannelModelPrefix(), PrefixedNamesOnly: true}
	for _, tt := range []struct {
		name, provider, prefix, kind string
		want                         []string
	}{
		{"account prefix", "codex", "codex-david", "oauth", []string{
			"codex/gpt-6-sol", "codex-david/gpt-6-sol", "codex/gpt-6.1-sol", "codex-david/gpt-6.1-sol", "codex-david/gpt-6.1-sol-pin"}},
		{"pool only", "codex", "", "oauth", []string{"codex/gpt-6-sol", "codex/gpt-6.1-sol", "gpt-6.1-sol-pin"}},
		{"api key", "codex", "team", "apikey", []string{"team/gpt-6-sol", "team/codex/gpt-6.1-sol", "team/gpt-6.1-sol-pin"}},
		{"no prefix at all", "codex", "", "apikey", []string{"gpt-6-sol", "codex/gpt-6.1-sol", "gpt-6.1-sol-pin"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			auth := &coreauth.Auth{Provider: tt.provider, Prefix: tt.prefix, Attributes: map[string]string{"auth_kind": tt.kind}}
			if got := publishedIDs(applyAuthModelPrefixes(channelPrefixTestModels(), auth, cfg)); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("published %v, want %v", got, tt.want)
			}
		})
	}
}
