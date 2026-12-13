// Package hub implements the gateway's own MCP tools ("hub" upstream). They
// give machine clients structured contracts over the linked accounts: mail
// change events, contacts and Moodle assignments. See docs/mcp-gateway.md.
package hub

import (
	"context"
	"crypto/tls"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Accounts is the credential snapshot the hub tools work with. A nil or empty
// field means the account is not linked; tools that need it return an error.
type Accounts struct {
	Google    *GoogleAccount
	Mailboxes []config.MCPMailboxAccount
	Moodle    *config.MCPMoodleAccount
}

// GoogleAccount is a linked Google account with the OAuth client that issued
// its refresh token.
type GoogleAccount struct {
	Email        string
	RefreshToken string
	ClientID     string
	ClientSecret string
}

// Options tunes the hub. Zero values use defaults.
type Options struct {
	// HTTPClient is used for every outbound HTTP request. Nil uses a default
	// client.
	HTTPClient *http.Client
	// Now returns the current time. Nil uses time.Now. Tests set a fixed clock.
	Now func() time.Time
	// ToolTimeout bounds one tool call, including every outbound request it
	// makes. Zero uses 14 seconds.
	ToolTimeout time.Duration
	// GoogleTokenURL, GmailBaseURL and PeopleBaseURL override the Google
	// endpoints (tests). Empty uses the public Google endpoints.
	GoogleTokenURL string
	GmailBaseURL   string
	PeopleBaseURL  string
	// IMAPTLSConfig is the base TLS configuration for IMAP connections. Nil
	// uses the system roots. ServerName is set from the account host when
	// empty.
	IMAPTLSConfig *tls.Config
}

const (
	defaultGoogleTokenURL = "https://oauth2.googleapis.com/token"
	defaultGmailBaseURL   = "https://gmail.googleapis.com"
	defaultPeopleBaseURL  = "https://people.googleapis.com"

	// defaultToolTimeout bounds every hub tool call. This is a deliberate
	// exception to the AGENTS.md rule against timeouts after a connection is
	// established: hub clients sit behind a credential proxy that gives up
	// after 20 seconds, so each tool must answer (possibly with per-account
	// errors) within about 15 seconds. Every outbound call runs under the
	// request context narrowed to this budget.
	defaultToolTimeout = 14 * time.Second
	// accountMargin is kept from the tool budget for assembling the answer
	// after the per-account work, so a slow account becomes an "error" entry
	// instead of failing the whole call.
	accountMargin = 1500 * time.Millisecond
)

// hub holds the account snapshot and the caches shared by the tool calls of
// one server instance.
type hub struct {
	accounts Accounts
	client   *http.Client
	// moodleClient is client without redirects to other sites.
	moodleClient *http.Client
	now          func() time.Time
	timeout      time.Duration

	tokenURL  string
	gmailURL  string
	peopleURL string
	imapTLS   *tls.Config

	tokenMu     sync.Mutex
	accessToken string
	tokenExpiry time.Time
}

// NewServer returns an MCP server exposing the hub tools for accounts.
func NewServer(accounts Accounts, opts Options) *mcp.Server {
	h := newHub(accounts, opts)
	server := mcp.NewServer(&mcp.Implementation{Name: "cliproxy-hub", Version: "1"}, nil)
	h.register(server)
	return server
}

func newHub(accounts Accounts, opts Options) *hub {
	h := &hub{
		accounts:  accounts,
		client:    opts.HTTPClient,
		now:       opts.Now,
		timeout:   opts.ToolTimeout,
		tokenURL:  opts.GoogleTokenURL,
		gmailURL:  opts.GmailBaseURL,
		peopleURL: opts.PeopleBaseURL,
		imapTLS:   opts.IMAPTLSConfig,
	}
	if h.client == nil {
		h.client = &http.Client{}
	}
	h.moodleClient = sameSiteClient(h.client)
	if h.now == nil {
		h.now = time.Now
	}
	if h.timeout <= 0 {
		h.timeout = defaultToolTimeout
	}
	if h.tokenURL == "" {
		h.tokenURL = defaultGoogleTokenURL
	}
	if h.gmailURL == "" {
		h.gmailURL = defaultGmailBaseURL
	}
	if h.peopleURL == "" {
		h.peopleURL = defaultPeopleBaseURL
	}
	return h
}

// toolContext narrows ctx to the tool budget (see defaultToolTimeout).
func (h *hub) toolContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, h.timeout)
}

func (h *hub) register(server *mcp.Server) {
	h.registerMail(server)
	h.registerContacts(server)
	h.registerMoodle(server)
	h.registerMoodleSubmit(server)
	h.registerMoodleFiles(server)
}

// textResult is the short human-readable summary sent next to the structured
// content. It never contains mail or contact text.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
