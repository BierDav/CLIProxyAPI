package cliproxy

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// applyAuthModelPrefixes publishes an auth's models under its account prefix
// and, for channels with one, under the channel model prefix (fork patch
// "channel-model-prefix", see sdk/cliproxy/auth/channel_model_prefix.go).
func applyAuthModelPrefixes(models []*ModelInfo, auth *coreauth.Auth, cfg *config.Config) []*ModelInfo {
	if auth == nil {
		return models
	}
	forceModelPrefix := cfg.ForceModelPrefixFor(auth.Provider)
	channelPrefix := coreauth.ChannelModelPrefix(cfg, auth)
	if channelPrefix == "" {
		// Without a channel prefix, the plain name is all that forcing drops.
		return applyModelPrefixes(models, auth.Prefix, forceModelPrefix || plainNamesHidden(cfg))
	}
	return applyChannelModelPrefixes(models, strings.TrimSpace(auth.Prefix), channelPrefix, forceModelPrefix, plainNamesHidden(cfg))
}

// plainNamesHidden reports whether prefixed-names-only is on.
func plainNamesHidden(cfg *config.Config) bool {
	return cfg != nil && cfg.PrefixedNamesOnly
}

// applyChannelModelPrefixes publishes every model as is, every upstream model
// (not a configured alias) also as "<channel>/<model>", and, with an account
// prefix, every model as "<account>/<model>", where a model that already
// starts with "<channel>/" loses that part first. forceModelPrefix keeps an
// account with a prefix out of the unprefixed and channel names. hidePlain
// drops only the unprefixed names; an alias without a prefixed copy stays.
func applyChannelModelPrefixes(models []*ModelInfo, accountPrefix, channelPrefix string, forceModelPrefix, hidePlain bool) []*ModelInfo {
	if len(models) == 0 {
		return models
	}
	// Names published explicitly (aliases) win over a generated copy.
	explicit := make(map[string]struct{})
	for _, model := range models {
		if model != nil && model.SourceModelID != "" {
			explicit[strings.ToLower(strings.TrimSpace(model.ID))] = struct{}{}
		}
	}
	out := make([]*ModelInfo, 0, len(models)*3)
	seen := make(map[string]struct{}, len(models)*3)
	add := func(model *ModelInfo, id string) {
		key := strings.ToLower(id)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		out = append(out, model)
	}
	addCopy := func(model *ModelInfo, baseID, id string) {
		key := strings.ToLower(id)
		if _, exists := explicit[key]; exists {
			return
		}
		clone := cloneModelInfoForCatalogRoute(model)
		clone.ID = id
		if clone.MetadataModelID == "" {
			clone.MetadataModelID = baseID
		}
		if clone.Name != "" {
			clone.Name = rewriteModelInfoName(clone.Name, baseID, id)
		}
		add(&clone, id)
	}
	unprefixed := accountPrefix == "" || !forceModelPrefix
	for _, model := range models {
		if model == nil {
			continue
		}
		baseID := strings.TrimSpace(model.ID)
		if baseID == "" {
			continue
		}
		rest, hasChannel := coreauth.TrimChannelModelPrefix(baseID, channelPrefix)
		prefixed := accountPrefix != "" || model.SourceModelID == ""
		if hidePlain && !hasChannel && prefixed {
			// Published below under its prefixes only.
		} else if unprefixed || strings.EqualFold(accountPrefix, baseID) {
			add(model, baseID)
		}
		if unprefixed && !hasChannel && model.SourceModelID == "" {
			addCopy(model, baseID, channelPrefix+"/"+baseID)
		}
		if accountPrefix != "" {
			addCopy(model, baseID, accountPrefix+"/"+rest)
		}
	}
	return out
}
