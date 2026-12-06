package mcpgateway

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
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
}

// settings is the validated gateway configuration.
type settings struct {
	enabled   bool
	toolTTL   time.Duration
	upstreams []upstreamSpec
	// keys maps a principal to the upstreams it may use. A principal that is
	// not in the map may use every upstream.
	keys map[string]map[string]bool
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
		if len(raw.Headers) > 0 {
			spec.Headers = make(map[string]string, len(raw.Headers))
			for key, value := range raw.Headers {
				if key = strings.TrimSpace(key); key != "" {
					spec.Headers[key] = expandEnvRefs(value)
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
			spec.Env = append(spec.Env, key+"="+expandEnvRefs(value))
		}
		slices.Sort(spec.Env)
	default:
		return spec, fmt.Errorf("upstream %q has unknown transport %q", spec.Name, raw.Transport)
	}
	return spec, nil
}

// normalizeSettings validates cfg. Invalid upstreams are reported and skipped
// so that one bad entry does not take the others down.
func normalizeSettings(cfg config.MCPGatewayConfig) (settings, []error) {
	var errs []error
	out := settings{enabled: cfg.Enabled}
	ttl, errTTL := parseDuration("tool-cache-ttl", cfg.ToolCacheTTL, defaultToolCacheTTL)
	if errTTL != nil {
		errs = append(errs, errTTL)
		ttl = defaultToolCacheTTL
	}
	out.toolTTL = ttl

	seen := make(map[string]bool)
	for _, raw := range cfg.Upstreams {
		if raw.Disabled {
			continue
		}
		spec, errSpec := normalizeUpstream(raw)
		if errSpec != nil {
			errs = append(errs, errSpec)
			continue
		}
		folded := strings.ToLower(spec.Name)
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

// allows reports whether principal may use the upstream.
func (s *settings) allows(principal, upstream string) bool {
	allowed, restricted := s.keys[principal]
	return !restricted || allowed[upstream]
}

// toolVisible applies the include and exclude lists to an upstream tool name.
func (s *upstreamSpec) toolVisible(tool string) bool {
	if len(s.Include) > 0 && !slices.Contains(s.Include, tool) {
		return false
	}
	return !slices.Contains(s.Exclude, tool)
}
