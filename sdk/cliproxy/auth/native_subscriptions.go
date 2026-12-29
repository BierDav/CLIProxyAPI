package auth

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// NativeSubscriptionsOnly enables the deployment's guard against accidental
// use of an individual subscription from a different client. Client metadata
// helps prevent misrouting. It cannot authenticate the client.
func NativeSubscriptionsOnly() bool {
	return os.Getenv("CLIPROXY_NATIVE_SUBSCRIPTIONS_ONLY") == "1"
}

type subscriptionScope string
type subscriptionScopeKey struct{}

const noSubscriptions subscriptionScope = "none"

func nativeClient(ctx context.Context, opts executor.Options) subscriptionScope {
	h := opts.Headers
	ua := strings.TrimSpace(h.Get("User-Agent"))
	path := requestPathFromMetadata(opts.Metadata)
	switch opts.SourceFormat {
	case translator.FormatClaude:
		if (path == "/v1/messages" || path == "/v1/messages/count_tokens") && strings.HasPrefix(ua, "claude-cli/") {
			return "claude"
		}
	case translator.FormatOpenAIResponse:
		switch path {
		case "/v1/responses", "/v1/responses/compact", "/backend-api/codex/responses", "/backend-api/codex/responses/compact":
			if isNativeCodex(ctx, h) {
				return "codex"
			}
		}
	case translator.FormatGemini:
		if !strings.HasPrefix(path, "/v1beta/models/") {
			break
		}
		if strings.HasPrefix(ua, "antigravity/") || strings.HasPrefix(ua, "google-antigravity-sdk/") {
			return "antigravity"
		}
		// The managed launcher drops User-Agent but preserves the CLI's
		// structured client label. Never infer the client from prompt text.
		if ua == "" && ojson.GetBytesNoCopy(opts.OriginalRequest, "labels.client").String() == "antigravity-cli" {
			return "antigravity"
		}
	}
	return noSubscriptions
}

func isNativeCodex(ctx context.Context, h http.Header) bool {
	return IsCodexClientUserAgent(h.Get("User-Agent"), CodexExtraUserAgentsFromContext(ctx)...) ||
		(strings.HasPrefix(h.Get("User-Agent"), "T3 Code/") && h.Get("Originator") != "")
}

func (s subscriptionScope) restricts(provider string) bool {
	switch provider {
	case "antigravity", "claude", "codex":
		return s != "" && string(s) != provider
	default:
		return false
	}
}

func (s subscriptionScope) allows(a *Auth) bool {
	return s == "" || !s.restricts(canonicalSchedulingProvider(a.Provider)) || a.AuthKind() == AuthKindAPIKey
}

// Capture the original client once, before any provider adapters or retries.
// Filter every credential, including aliases and mixed API-key/OAuth pools.
// For a subscription-only route give a terminal client error before refresh,
// quota checks or scheduler state changes.
func (m *Manager) restrictSubscriptions(ctx context.Context, providers []string, model string, opts executor.Options) (context.Context, error) {
	if !NativeSubscriptionsOnly() {
		return ctx, nil
	}
	scope := nativeClient(ctx, opts)
	ctx = context.WithValue(ctx, subscriptionScopeKey{}, scope)
	if !slices.ContainsFunc(providers, scope.restricts) {
		return ctx, nil
	}
	reg := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	blocked := false
	for _, a := range m.auths {
		if isAuthDisabled(a) || !slices.Contains(providers, executorKeyFromAuth(a)) || !m.authSupportsRouteModel(reg, a, model) {
			continue
		}
		if scope.allows(a) {
			return ctx, nil
		}
		blocked = true
	}
	if blocked {
		return ctx, subscriptionDenied()
	}
	return ctx, nil
}

func subscriptionDenied() error {
	return NewRequestScopedError("this subscription requires its native client and endpoint", http.StatusBadRequest)
}

func selectedSubscriptionScope(ctx context.Context) subscriptionScope {
	if ctx != nil {
		if scope, ok := ctx.Value(subscriptionScopeKey{}).(subscriptionScope); ok {
			return scope
		}
	}
	return ""
}
