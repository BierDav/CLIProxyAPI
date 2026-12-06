package mcpgateway

import (
	"net/url"
	"sort"
	"strings"
)

const (
	redacted = "[REDACTED]"
	// minSecretLength skips values too short to redact without mangling text.
	minSecretLength = 4
	maxErrorText    = 300
)

// redactor removes an upstream's configured secrets and URL credentials from
// text before it is stored in status, logged or returned to a client.
type redactor struct {
	secrets []string // longest first, so a token inside a header value goes too
}

func newRedactor(secrets []string) *redactor {
	r := &redactor{}
	seen := make(map[string]bool)
	for _, secret := range secrets {
		if len(secret) < minSecretLength || seen[secret] {
			continue
		}
		seen[secret] = true
		r.secrets = append(r.secrets, secret, url.QueryEscape(secret))
	}
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
	return r
}

// text returns s without secrets, URL userinfo, query strings or fragments,
// shortened to a bounded length.
func (r *redactor) text(s string) string {
	s = stripURLCredentials(s)
	if r != nil {
		for _, secret := range r.secrets {
			if secret != "" {
				s = strings.ReplaceAll(s, secret, redacted)
			}
		}
	}
	if len(s) > maxErrorText {
		s = s[:maxErrorText] + "..."
	}
	return s
}

func (r *redactor) error(err error) string {
	if err == nil {
		return ""
	}
	return r.text(err.Error())
}

// stripURLCredentials rewrites every http(s) URL in s to scheme://host/path.
func stripURLCredentials(s string) string {
	var b strings.Builder
	for {
		start := indexURL(s)
		if start < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:start])
		rest := s[start:]
		end := strings.IndexAny(rest, " \t\r\n\"'<>`")
		if end < 0 {
			end = len(rest)
		}
		raw := rest[:end]
		if parsed, errParse := url.Parse(raw); errParse == nil && parsed.Host != "" {
			b.WriteString(parsed.Scheme + "://" + parsed.Host + parsed.EscapedPath())
		} else {
			b.WriteString(redacted)
		}
		s = rest[end:]
	}
}

func indexURL(s string) int {
	httpIdx := strings.Index(s, "http://")
	httpsIdx := strings.Index(s, "https://")
	switch {
	case httpIdx < 0:
		return httpsIdx
	case httpsIdx < 0:
		return httpIdx
	default:
		return min(httpIdx, httpsIdx)
	}
}
