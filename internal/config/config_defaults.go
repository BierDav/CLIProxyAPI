package config

import "time"

const (
	// DefaultPanelGitHubRepository is this fork's panel (fork patch
	// "management-panel"): upstream's plus the fork's pages.
	DefaultPanelGitHubRepository = "https://github.com/BierDav/Cli-Proxy-API-Management-Center"
	// upstreamPanelGitHubRepository is upstream's panel; a configuration that
	// names it gets the fork's panel instead.
	upstreamPanelGitHubRepository = "https://github.com/router-for-me/Cli-Proxy-API-Management-Center"
	DefaultPprofAddr              = "127.0.0.1:8316"
	DefaultAuthDir                = "~/.cli-proxy-api"
	DefaultDiscoveryServiceType   = "_ai-gateway._tcp"
	DefaultKVStorePath            = "kv.db"
	DefaultThoughtSignatureTTL    = 7 * 24 * time.Hour
	DefaultKVStoreSyncMode        = KVStoreSyncModeSync
	DefaultKVStoreSyncInterval    = 5 * time.Second
	MinKVStoreSyncInterval        = 100 * time.Millisecond
)
