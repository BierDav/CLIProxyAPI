package auth

import (
	"strings"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Channel model prefixes (fork patch "channel-model-prefix", configured in
// channel-model-prefix): every OAuth account of a listed channel also serves
// its models as "<channel prefix>/<model>", a pool over all accounts of the
// channel, the way Copilot serves "copilot/<model>". An account prefix replaces
// the channel prefix instead of stacking on it: an account with prefix
// "codex-david" serves "codex-david/gpt-6.2-sol", also for a configured alias
// "codex/gpt-6.2-sol".

// ChannelModelPrefix returns the channel model prefix of an OAuth auth under
// cfg, or "" for API key auths and channels without one.
func ChannelModelPrefix(cfg *internalconfig.Config, auth *Auth) string {
	channel := modelAliasChannel(auth)
	if channel == "" {
		return ""
	}
	return cfg.ChannelModelPrefixFor(channel)
}

// TrimChannelModelPrefix removes "<prefix>/" from the start of model, ignoring
// case. It reports false when model does not start with it or nothing is left.
func TrimChannelModelPrefix(model, prefix string) (string, bool) {
	if prefix == "" || len(model) <= len(prefix)+1 {
		return model, false
	}
	if model[len(prefix)] != '/' || !strings.EqualFold(model[:len(prefix)], prefix) {
		return model, false
	}
	return model[len(prefix)+1:], true
}

// resolveChannelPrefixedModel resolves "<channel prefix>/<model>" for an auth
// once no alias matched the full name: the rest resolves through the aliases,
// or else is the upstream model itself.
func (m *Manager) resolveChannelPrefixedModel(auth *Auth, requestedModel string) OAuthModelAliasResult {
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	rest, ok := TrimChannelModelPrefix(strings.TrimSpace(requestedModel), ChannelModelPrefix(cfg, auth))
	if !ok {
		return OAuthModelAliasResult{}
	}
	if result := m.resolveOAuthModelAliasWithResult(auth, rest); result.UpstreamModel != "" {
		return result
	}
	return OAuthModelAliasResult{UpstreamModel: rest}
}

// rewriteModelForAuthChannel removes the account prefix like
// RewriteModelForAuth. For an auth with a channel prefix it puts the channel
// prefix in its place, because "<account>/<rest>" is published for
// "<channel>/<rest>" and must resolve through the same aliases.
func (m *Manager) rewriteModelForAuthChannel(model string, auth *Auth) string {
	rewritten := RewriteModelForAuth(model, auth)
	if rewritten == model {
		return rewritten
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	channelPrefix := ChannelModelPrefix(cfg, auth)
	if channelPrefix == "" {
		return rewritten
	}
	if _, hasChannel := TrimChannelModelPrefix(rewritten, channelPrefix); hasChannel {
		return rewritten
	}
	return channelPrefix + "/" + rewritten
}
