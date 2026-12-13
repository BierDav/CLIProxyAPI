package mcpgateway

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
)

const (
	transportStreamableHTTP = "streamable-http"
	transportSSE            = "sse"
	transportStdio          = "stdio"

	defaultToolCacheTTL = 5 * time.Minute
)

// upstreamSpec is a validated upstream with environment references resolved.
// Two equal specs describe the same connection, so a reload keeps it.
type upstreamSpec struct {
	Name      string
	Transport string
	URL       string
	Headers   map[string]string
	Command   string
	Args      []string
	Env       []string
	Include   []string
	Exclude   []string
	Timeout   time.Duration
	// InferenceEgress opts the upstream's HTTP dials into the HA drain mark.
	InferenceEgress bool
	// secrets are the resolved values that must never reach logs, status or
	// clients: header values, env values and URL credentials.
	secrets []string
	// fingerprint covers inputs that are not part of the fields above, such
	// as a connector's generated files; a change reconnects the upstream.
	fingerprint string
	// prepare, if set, runs before every start of a stdio server, for
	// example to write the credential files a connector generates.
	prepare func() error
	// native builds the in-process server of a "native" upstream.
	native func() *mcp.Server
	// fixedArgs are arguments the gateway fills in on every call and hides
	// from the exposed input schemas (see fixedargs.go).
	fixedArgs map[string]string
}

// settings is the validated gateway configuration.
type settings struct {
	enabled   bool
	toolTTL   time.Duration
	upstreams []upstreamSpec
	// keys maps a principal to the upstreams it may use. A principal that is
	// not in the map may use every upstream.
	keys map[string]map[string]bool
	// clientKeys are the config API keys of the same configuration generation.
	// A config-key principal outside this set authenticated against a different
	// generation (a reload is in progress) and is denied, so a newly added key
	// never runs ahead of its allowlist.
	clientKeys map[string]bool
	// publicURL is the configured external base URL, for upload URLs.
	publicURL string
}

// Principal is an authenticated client: the key and the access provider that
// accepted it.
type Principal struct {
	Key      string
	Provider string
}

// expandEnvRefs replaces ${NAME} with the environment variable NAME. Unlike
// os.ExpandEnv it leaves a bare '$' alone, so literal tokens survive.
func expandEnvRefs(value string) string {
	if !strings.Contains(value, "${") {
		return value
	}
	var b strings.Builder
	for {
		start := strings.Index(value, "${")
		if start < 0 {
			b.WriteString(value)
			return b.String()
		}
		end := strings.IndexByte(value[start:], '}')
		if end < 0 {
			b.WriteString(value)
			return b.String()
		}
		b.WriteString(value[:start])
		b.WriteString(os.Getenv(value[start+2 : start+end]))
		value = value[start+end+1:]
	}
}

func parseDuration(field, value string, fallback time.Duration) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid %s %q", field, value)
	}
	return d, nil
}

func normalizeUpstream(raw config.MCPGatewayUpstream) (upstreamSpec, error) {
	spec := upstreamSpec{
		Name:      strings.TrimSpace(raw.Name),
		Transport: strings.ToLower(strings.TrimSpace(raw.Transport)),
		Include:   slices.Clone(raw.IncludeTools),
		Exclude:   slices.Clone(raw.ExcludeTools),

		InferenceEgress: raw.InferenceEgress,
	}
	if !validUpstreamName(spec.Name) {
		return spec, fmt.Errorf("upstream name %q must be 1-%d letters, digits or '-'", raw.Name, maxUpstreamNameLength)
	}
	if spec.Transport == "" {
		spec.Transport = transportStreamableHTTP
	}
	timeout, errTimeout := parseDuration("timeout", raw.Timeout, 0)
	if errTimeout != nil {
		return spec, errTimeout
	}
	spec.Timeout = timeout

	switch spec.Transport {
	case transportStreamableHTTP, transportSSE:
		spec.URL = expandEnvRefs(strings.TrimSpace(raw.URL))
		parsed, errParse := url.Parse(spec.URL)
		if errParse != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return spec, fmt.Errorf("upstream %q needs an http(s) url", spec.Name)
		}
		// URL userinfo, queries and fragments are stripped wherever a URL is
		// redacted. Their values are also redacted as plain text when long
		// enough to do so without mangling normal output.
		if parsed.User != nil {
			if password, ok := parsed.User.Password(); ok {
				spec.secrets = appendSecret(spec.secrets, password)
			}
			spec.secrets = appendSecret(spec.secrets, parsed.User.Username())
		}
		for _, values := range parsed.Query() {
			for _, value := range values {
				spec.secrets = appendSecret(spec.secrets, value)
			}
		}
		if len(raw.Headers) > 0 {
			spec.Headers = make(map[string]string, len(raw.Headers))
			for key, value := range raw.Headers {
				if key = strings.TrimSpace(key); key != "" {
					resolved := expandEnvRefs(value)
					// Header values are treated as credentials. One too short
					// to redact safely is refused rather than left visible.
					if trimmed := strings.TrimSpace(resolved); trimmed != "" && len(trimmed) < minSecretLength {
						return spec, fmt.Errorf("upstream %q header %q is shorter than %d characters and cannot be redacted safely", spec.Name, key, minSecretLength)
					}
					spec.Headers[key] = resolved
					spec.secrets = appendSecret(spec.secrets, resolved)
					if _, token, found := strings.Cut(resolved, " "); found {
						token = strings.TrimSpace(token)
						if len(token) < minSecretLength {
							return spec, fmt.Errorf("upstream %q header %q has a credential shorter than %d characters", spec.Name, key, minSecretLength)
						}
						spec.secrets = appendSecret(spec.secrets, token)
					}
				}
			}
		}
	case transportStdio:
		spec.Command = strings.TrimSpace(raw.Command)
		if spec.Command == "" {
			return spec, fmt.Errorf("upstream %q needs a command", spec.Name)
		}
		spec.Args = slices.Clone(raw.Args)
		for key, value := range raw.Env {
			resolved := expandEnvRefs(value)
			spec.Env = append(spec.Env, key+"="+resolved)
			// Short env values are flags such as DEBUG=1, not secrets;
			// redacting them would mangle normal output.
			spec.secrets = appendSecret(spec.secrets, resolved)
		}
		slices.Sort(spec.Env)
	default:
		return spec, fmt.Errorf("upstream %q has unknown transport %q", spec.Name, raw.Transport)
	}
	return spec, nil
}

// normalizeSettings validates cfg. Invalid upstreams are reported and skipped
// so that one bad entry does not take the others down.
func normalizeSettings(cfg config.MCPGatewayConfig, clientKeys []string) (settings, []error) {
	var errs []error
	out := settings{enabled: cfg.Enabled, clientKeys: make(map[string]bool, len(clientKeys)), publicURL: cfg.Connectors.PublicURL}
	for _, key := range clientKeys {
		if key = strings.TrimSpace(key); key != "" {
			out.clientKeys[key] = true
		}
	}
	ttl, errTTL := parseDuration("tool-cache-ttl", cfg.ToolCacheTTL, defaultToolCacheTTL)
	if errTTL != nil {
		errs = append(errs, errTTL)
		ttl = defaultToolCacheTTL
	}
	out.toolTTL = ttl

	seen := make(map[string]bool)
	var specs []upstreamSpec
	for _, raw := range cfg.Upstreams {
		if raw.Disabled {
			continue
		}
		spec, errSpec := normalizeUpstream(raw)
		if errSpec != nil {
			errs = append(errs, errSpec)
			continue
		}
		specs = append(specs, spec)
	}
	connectors, connectorErrs := connectorSpecs(cfg.Connectors)
	errs = append(errs, connectorErrs...)
	for _, spec := range append(specs, connectors...) {
		folded := strings.ToLower(spec.Name)
		if folded == uploadUpstream {
			errs = append(errs, fmt.Errorf("upstream name %q is reserved for the gateway's own tools", spec.Name))
			continue
		}
		if seen[folded] {
			errs = append(errs, fmt.Errorf("duplicate upstream name %q", spec.Name))
			continue
		}
		seen[folded] = true
		out.upstreams = append(out.upstreams, spec)
	}

	for _, entry := range cfg.Keys {
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		if out.keys == nil {
			out.keys = make(map[string]map[string]bool)
		}
		allowed := out.keys[key]
		if allowed == nil {
			allowed = make(map[string]bool)
			out.keys[key] = allowed
		}
		for _, name := range entry.Upstreams {
			allowed[strings.TrimSpace(name)] = true
		}
	}
	return out, errs
}

// appendSecret records value for redaction if it is long enough to redact
// without mangling normal output (see minSecretLength).
func appendSecret(secrets []string, value string) []string {
	if len(value) < minSecretLength {
		return secrets
	}
	return append(secrets, value)
}

// allows reports whether principal may use the upstream. A config API key
// must belong to this configuration before its allowlist is consulted: a key
// that was removed, or that the access manager accepts from another
// configuration, is denied even if an allowlist entry still names it.
func (s *settings) allows(principal Principal, upstream string) bool {
	if principal.Provider == sdkaccess.DefaultAccessProviderName && !s.clientKeys[principal.Key] {
		return false
	}
	if allowed, restricted := s.keys[principal.Key]; restricted {
		return allowed[upstream]
	}
	return true
}

// toolVisible applies the include and exclude lists to an upstream tool name.
func (s *upstreamSpec) toolVisible(tool string) bool {
	if len(s.Include) > 0 && !slices.Contains(s.Include, tool) {
		return false
	}
	return !slices.Contains(s.Exclude, tool)
}
