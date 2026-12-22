package config

import (
	"strings"

	log "github.com/sirupsen/logrus"
)

// forkSharedRoots are fork-only root sections that keep their place in both the
// legacy and the v8 layout, so a v8 configuration write keeps them.
var forkSharedRoots = []string{"mcp-gateway", "channel-model-prefix"}

// MCPGatewayConfig configures the MCP gateway served at /mcp. It aggregates
// the tools of several upstream MCP servers behind the proxy's client API keys.
// See docs/mcp-gateway.md.
type MCPGatewayConfig struct {
	// Enabled turns the /mcp endpoint on. When false, /mcp answers 404.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// ToolCacheTTL is how long an upstream tool list is cached, as a Go
	// duration ("5m"). Empty means 5 minutes. A tools/list_changed
	// notification from the upstream invalidates the cache early.
	ToolCacheTTL string `yaml:"tool-cache-ttl,omitempty" json:"tool-cache-ttl,omitempty"`
	// Upstreams are the MCP servers the gateway proxies.
	Upstreams []MCPGatewayUpstream `yaml:"upstreams,omitempty" json:"upstreams,omitempty"`
	// Keys optionally restricts client API keys to a subset of upstreams. A key
	// without an entry here sees every upstream.
	Keys []MCPGatewayKeyAccess `yaml:"keys,omitempty" json:"keys,omitempty"`
	// PublicURL is the external base URL of the proxy
	// ("https://proxy.example.com"), used for upload URLs. Empty uses the
	// origin of the request.
	PublicURL string `yaml:"public-url,omitempty" json:"public-url,omitempty"`
	// LegacyConnectors holds the mcp-gateway.connectors section of older
	// configurations. The built-in connectors moved to plugins
	// (github.com/BierDav/cliproxyapi-plugins); the section is kept so those
	// files still load and save unchanged, and only its public-url is read.
	// It is a plain map so the v8 layout check treats it as opaque, and it is
	// never served as JSON because it may hold account credentials.
	LegacyConnectors map[string]any `yaml:"connectors,omitempty" json:"-"`
}

// legacyConnectorPublicURL returns connectors.public-url from an older
// configuration.
func (c *MCPGatewayConfig) legacyConnectorPublicURL() string {
	value, _ := c.LegacyConnectors["public-url"].(string)
	return strings.TrimSpace(value)
}

// EffectivePublicURL returns public-url, falling back to the deprecated
// connectors.public-url.
func (c *MCPGatewayConfig) EffectivePublicURL() string {
	if value := strings.TrimSpace(c.PublicURL); value != "" {
		return value
	}
	return c.legacyConnectorPublicURL()
}

// legacyConnectorSettings are connectors keys that were never integrations.
var legacyConnectorSettings = map[string]bool{"public-url": true, "state-dir": true}

// WarnLegacyMCPGateway logs, once per load, that the connectors section is
// ignored and that connectors.public-url moved.
func (c *MCPGatewayConfig) WarnLegacyMCPGateway() {
	if len(c.LegacyConnectors) == 0 {
		return
	}
	for key := range c.LegacyConnectors {
		if !legacyConnectorSettings[key] {
			log.Warn("mcp-gateway.connectors is ignored: the built-in Google, mail, Matrix, Moodle and Google Home connectors moved to plugins (github.com/BierDav/cliproxyapi-plugins); install those plugins, link the accounts there and remove this section")
			break
		}
	}
	if strings.TrimSpace(c.PublicURL) == "" && c.legacyConnectorPublicURL() != "" {
		log.Warn("mcp-gateway.connectors.public-url is deprecated; use mcp-gateway.public-url")
	}
}

// MCPGatewayUpstream is one upstream MCP server.
type MCPGatewayUpstream struct {
	// Name prefixes the upstream's tools ("<name>__<tool>"). Letters, digits
	// and '-' only, at most 32 characters.
	Name string `yaml:"name" json:"name"`
	// Disabled keeps the entry in the file without serving it.
	Disabled bool `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	// Transport is "streamable-http" (default), "sse" or "stdio".
	Transport string `yaml:"transport,omitempty" json:"transport,omitempty"`
	// URL is the endpoint for streamable-http and sse upstreams.
	URL string `yaml:"url,omitempty" json:"url,omitempty"`
	// Headers are sent with every HTTP request to the upstream. Values may
	// reference environment variables as ${NAME}.
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	// Command, Args and Env start a stdio upstream. Env values may reference
	// environment variables as ${NAME}.
	Command string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args    []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	// IncludeTools, when set, exposes only these upstream tool names.
	IncludeTools []string `yaml:"include-tools,omitempty" json:"include-tools,omitempty"`
	// ExcludeTools hides these upstream tool names.
	ExcludeTools []string `yaml:"exclude-tools,omitempty" json:"exclude-tools,omitempty"`
	// Timeout bounds a single tool call, as a Go duration ("60s"). Empty means
	// no limit. Connecting and listing tools always use a bounded handshake.
	Timeout string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	// InferenceEgress marks direct HTTP dials to this upstream as inference
	// traffic for the HA drain fence (CLIPROXY_HA_INFERENCE_EGRESS). Off by
	// default: MCP traffic is not inference unless configured so.
	InferenceEgress bool `yaml:"inference-egress,omitempty" json:"inference-egress,omitempty"`
}

// MCPGatewayKeyAccess limits one client API key to the named upstreams.
type MCPGatewayKeyAccess struct {
	// APIKey is a key from api-keys (or another access provider principal).
	APIKey string `yaml:"api-key" json:"api-key"`
	// Upstreams lists the upstream names this key may use. Empty denies all.
	Upstreams []string `yaml:"upstreams" json:"upstreams"`
}
