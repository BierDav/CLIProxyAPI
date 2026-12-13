package config

import "strings"

// Channel model prefixes (fork patch "channel-model-prefix"): every OAuth
// account of a listed channel also serves its models as "<prefix>/<model>", a
// pool over all accounts of the channel, and an account prefix replaces the
// channel prefix instead of stacking on it. See docs/channel-model-prefix.md.

// DefaultChannelModelPrefix applies when a configuration file has no
// channel-model-prefix section.
func DefaultChannelModelPrefix() map[string]string {
	return map[string]string{"codex": "codex", "claude": "claude", "antigravity": "agy"}
}

// normalizeChannelModelPrefix lower-cases the channels, trims the prefixes and
// their slashes, and fills in the defaults for an empty section. A channel
// with an empty prefix gets none.
func normalizeChannelModelPrefix(prefixes map[string]string) map[string]string {
	if len(prefixes) == 0 {
		return DefaultChannelModelPrefix()
	}
	out := make(map[string]string, len(prefixes))
	for channel, prefix := range prefixes {
		channel = strings.ToLower(strings.TrimSpace(channel))
		if channel == "" {
			continue
		}
		out[channel] = strings.Trim(strings.TrimSpace(prefix), "/")
	}
	return out
}

// ChannelModelPrefixFor returns the model prefix of an OAuth model alias
// channel, or "" when the channel has none.
func (c *Config) ChannelModelPrefixFor(channel string) string {
	if c == nil {
		return ""
	}
	return c.ChannelModelPrefix[strings.ToLower(strings.TrimSpace(channel))]
}
