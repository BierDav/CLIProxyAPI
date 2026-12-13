package config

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
	// Connectors are built-in integrations whose accounts are linked on the
	// management panel's gateway page. Each one with a linked account serves
	// an upstream. See docs/mcp-gateway.md.
	Connectors MCPGatewayConnectors `yaml:"connectors,omitempty" json:"connectors,omitempty"`
}

// MCPGatewayConnectors configures the built-in connectors. The account
// fields are written by the gateway page; the rest may be set by hand.
type MCPGatewayConnectors struct {
	// PublicURL is the external base URL of the management host, used for
	// OAuth redirect URIs ("https://admin.example.com"). Empty uses the origin
	// of the request that starts the link.
	PublicURL string `yaml:"public-url,omitempty" json:"public-url,omitempty"`
	// StateDir holds the files connectors generate for their servers. Empty
	// uses a directory under the system temp directory. It is rewritten from
	// the configuration, so it needs no persistence.
	StateDir string `yaml:"state-dir,omitempty" json:"state-dir,omitempty"`

	Google  MCPGoogleConnector  `yaml:"google,omitempty" json:"google,omitempty"`
	Mailbox MCPMailboxConnector `yaml:"mailbox,omitempty" json:"mailbox,omitempty"`
	Matrix  MCPMatrixConnector  `yaml:"matrix,omitempty" json:"matrix,omitempty"`
	Moodle  MCPMoodleConnector  `yaml:"moodle,omitempty" json:"moodle,omitempty"`
}

// MCPConnectorServer overrides how a connector runs its server. Empty fields
// use the connector's defaults.
type MCPConnectorServer struct {
	// Disabled keeps the connector and its account without serving it.
	Disabled bool `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	// Name is the upstream name and tool prefix.
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	// Command and Args start a stdio server.
	Command string   `yaml:"command,omitempty" json:"command,omitempty"`
	Args    []string `yaml:"args,omitempty" json:"args,omitempty"`
	// Env is added to the server's environment. Values may reference
	// environment variables as ${NAME}.
	Env          map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	IncludeTools []string          `yaml:"include-tools,omitempty" json:"include-tools,omitempty"`
	// ExcludeTools hides tools in addition to the connector's own list.
	ExcludeTools []string `yaml:"exclude-tools,omitempty" json:"exclude-tools,omitempty"`
	Timeout      string   `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// MCPGoogleConnector serves Gmail, Calendar and Contacts through
// workspace-mcp (google_workspace_mcp) for one Google account.
type MCPGoogleConnector struct {
	MCPConnectorServer `yaml:",inline"`
	// ClientID and ClientSecret are a Google OAuth client of type "Web
	// application". Values may reference environment variables as ${NAME}.
	ClientID     string `yaml:"client-id,omitempty" json:"client-id,omitempty"`
	ClientSecret string `yaml:"client-secret,omitempty" json:"client-secret,omitempty"`
	// Account is the linked Google account.
	Account *MCPGoogleAccount `yaml:"account,omitempty" json:"account,omitempty"`
}

// MCPGoogleAccount is a linked Google account.
type MCPGoogleAccount struct {
	Email        string   `yaml:"email" json:"email"`
	RefreshToken string   `yaml:"refresh-token" json:"refresh-token"`
	Scopes       []string `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	LinkedAt     string   `yaml:"linked-at,omitempty" json:"linked-at,omitempty"`
}

// MCPMailboxConnector serves IMAP and JMAP mailboxes through mailbox-mcp.
type MCPMailboxConnector struct {
	MCPConnectorServer `yaml:",inline"`
	Accounts           []MCPMailboxAccount `yaml:"accounts,omitempty" json:"accounts,omitempty"`
}

// MCPMailboxAccount is one IMAP or JMAP mailbox.
type MCPMailboxAccount struct {
	// Alias names the account in mailbox-mcp's tools: letters, digits, '_' and '-'.
	Alias string `yaml:"alias" json:"alias"`
	// Provider is "imap" or "jmap".
	Provider string `yaml:"provider" json:"provider"`
	Email    string `yaml:"email" json:"email"`
	// Host is the IMAP server, or for JMAP the host serving /.well-known/jmap.
	Host string `yaml:"host" json:"host"`
	// Port is the IMAP port (default 993).
	Port int `yaml:"port,omitempty" json:"port,omitempty"`
	// SMTPHost and SMTPPort send mail for IMAP accounts (default port 587).
	SMTPHost string `yaml:"smtp-host,omitempty" json:"smtp-host,omitempty"`
	SMTPPort int    `yaml:"smtp-port,omitempty" json:"smtp-port,omitempty"`
	// SessionURL overrides the JMAP session URL.
	SessionURL string `yaml:"session-url,omitempty" json:"session-url,omitempty"`
	// Username defaults to Email.
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	Password string `yaml:"password" json:"password"`
	// ReadOnly, DraftsOnly, AllowedRecipients and DailySendLimit are
	// mailbox-mcp's per-account guards.
	ReadOnly          bool     `yaml:"read-only,omitempty" json:"read-only,omitempty"`
	DraftsOnly        bool     `yaml:"drafts-only,omitempty" json:"drafts-only,omitempty"`
	AllowedRecipients []string `yaml:"allowed-recipients,omitempty" json:"allowed-recipients,omitempty"`
	DailySendLimit    *int     `yaml:"daily-send-limit,omitempty" json:"daily-send-limit,omitempty"`
}

// MCPMatrixConnector proxies a matrix-mcp server for one Matrix account.
type MCPMatrixConnector struct {
	MCPConnectorServer `yaml:",inline"`
	// URL is matrix-mcp's streamable HTTP endpoint ("https://matrix-mcp.example.com/mcp").
	URL string `yaml:"url,omitempty" json:"url,omitempty"`
	// Homeserver is the Matrix client API base URL ("https://matrix.example.com").
	Homeserver string `yaml:"homeserver,omitempty" json:"homeserver,omitempty"`
	// Account is the linked Matrix login.
	Account *MCPMatrixAccount `yaml:"account,omitempty" json:"account,omitempty"`
}

// MCPMatrixAccount is a Matrix login on matrix-mcp's device.
type MCPMatrixAccount struct {
	UserID      string `yaml:"user-id" json:"user-id"`
	DeviceID    string `yaml:"device-id" json:"device-id"`
	AccessToken string `yaml:"access-token" json:"access-token"`
	LinkedAt    string `yaml:"linked-at,omitempty" json:"linked-at,omitempty"`
}

// MCPMoodleConnector serves one Moodle site through moodle-mcp.
type MCPMoodleConnector struct {
	MCPConnectorServer `yaml:",inline"`
	Account            *MCPMoodleAccount `yaml:"account,omitempty" json:"account,omitempty"`
}

// MCPMoodleAccount is a Moodle web service token.
type MCPMoodleAccount struct {
	URL      string `yaml:"url" json:"url"`
	Token    string `yaml:"token" json:"token"`
	FullName string `yaml:"full-name,omitempty" json:"full-name,omitempty"`
	LinkedAt string `yaml:"linked-at,omitempty" json:"linked-at,omitempty"`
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
