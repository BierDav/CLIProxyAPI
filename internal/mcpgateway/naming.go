package mcpgateway

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	// toolSeparator joins the upstream name and the upstream tool name.
	// Upstream names cannot contain '_', so the first "__" always ends the prefix.
	toolSeparator = "__"
	// maxToolNameLength keeps prefixed names within the 64-character limit that
	// OpenAI and Anthropic function names share (MCP itself allows 128).
	maxToolNameLength = 64
	// maxUpstreamNameLength leaves at least 30 characters for the tool name.
	maxUpstreamNameLength = 32
	hashSuffixLength      = 8
)

// validUpstreamName reports whether name is 1-32 ASCII letters, digits or '-'.
func validUpstreamName(name string) bool {
	if name == "" || len(name) > maxUpstreamNameLength {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isNameByte(name[i]) || name[i] == '_' {
			return false
		}
	}
	return true
}

// isNameByte reports whether b is allowed in a client-facing tool name:
// [A-Za-z0-9_-], the intersection of the MCP, OpenAI and Anthropic rules.
func isNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

// sanitizeToolName replaces every character outside [A-Za-z0-9_-] with '_'.
func sanitizeToolName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); i++ {
		if isNameByte(name[i]) {
			b.WriteByte(name[i])
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func shortHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])[:hashSuffixLength]
}

// exposedToolName returns the client-facing name for an upstream tool. Names
// that would exceed the length limit, or that had to be sanitized, carry a
// short hash of the original so that distinct tools stay distinct.
func exposedToolName(upstream, tool string) string {
	clean := sanitizeToolName(tool)
	name := upstream + toolSeparator + clean
	if clean == tool && len(name) <= maxToolNameLength {
		return name
	}
	suffix := "_" + shortHash(upstream, tool)
	if len(name)+len(suffix) > maxToolNameLength {
		name = name[:maxToolNameLength-len(suffix)]
	}
	return name + suffix
}

// splitToolName returns the upstream prefix of an exposed tool name.
func splitToolName(name string) (upstream string, ok bool) {
	upstream, _, ok = strings.Cut(name, toolSeparator)
	return upstream, ok && upstream != ""
}
