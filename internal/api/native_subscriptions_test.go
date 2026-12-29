package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type subscriptionRecorder struct {
	codexSearchCaptureExecutor
	provider string
	last     atomic.Value
}

func (r *subscriptionRecorder) Identifier() string { return r.provider }

func (r *subscriptionRecorder) Execute(_ context.Context, a *auth.Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	r.last.Store(a.ID)
	return executor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (r *subscriptionRecorder) CountTokens(ctx context.Context, a *auth.Auth, req executor.Request, opts executor.Options) (executor.Response, error) {
	return r.Execute(ctx, a, req, opts)
}

func (r *subscriptionRecorder) ExecuteStream(_ context.Context, a *auth.Auth, _ executor.Request, _ executor.Options) (*executor.StreamResult, error) {
	r.last.Store(a.ID)
	ch := make(chan executor.StreamChunk, 1)
	ch <- executor.StreamChunk{Payload: []byte("data: {}\n\n")}
	close(ch)
	return &executor.StreamResult{Chunks: ch}, nil
}

func TestNativeSubscriptionRoutes(t *testing.T) {
	t.Setenv("CLIPROXY_NATIVE_SUBSCRIPTIONS_ONLY", "1")
	srv := newTestServer(t)
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	m := srv.handlers.AuthManager
	recorders := map[string]*subscriptionRecorder{}
	for _, spec := range []struct {
		provider, kind, id string
		models             []string
	}{
		{"claude", "oauth", "claude-sub", []string{"one/opus", "mixed"}},
		{"claude", "apikey", "claude-key", []string{"key/opus", "mixed"}},
		{"codex", "oauth", "codex-sub", []string{"two/gpt"}},
		{"codex", "apikey", "codex-key", []string{"key/gpt"}},
		{"antigravity", "oauth", "agy-sub", []string{"three/neon", "three/opus"}},
		{"gemini-free", "oauth", "cloud", []string{"cloud/neon", "auto"}},
	} {
		if recorders[spec.provider] == nil {
			rec := &subscriptionRecorder{provider: spec.provider}
			m.RegisterExecutor(rec)
			recorders[spec.provider] = rec
		}
		a := &auth.Auth{ID: spec.id, Provider: spec.provider, Status: auth.StatusActive, Attributes: map[string]string{auth.AttributeAuthKind: spec.kind}}
		if _, err := m.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		var models []*registry.ModelInfo
		for _, id := range spec.models {
			models = append(models, &registry.ModelInfo{ID: id})
		}
		registry.GetGlobalRegistry().RegisterClient(spec.id, spec.provider, models)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(spec.id) })
	}
	const (
		chat   = "/v1/chat/completions"
		claude = "/v1/messages"
		codex  = "/v1/responses"
		agy    = "/v1beta/models/three/neon:"
		native = `{"labels":{"client":"antigravity-cli"},"contents":[]}`
	)
	for _, tc := range []struct {
		name, path, ua, body string
		status               int
		want                 string
	}{
		{"claude", claude, "claude-cli/2", `{"model":"one/opus","messages":[]}`, 200, "claude-sub"},
		{"claude-count", claude + "/count_tokens", "claude-cli/2", `{"model":"one/opus","messages":[]}`, 200, "claude-sub"},
		{"codex", codex, "T3 Code/1", `{"model":"two/gpt","input":[],"stream":true}`, 200, "codex-sub"},
		{"codex-compact", "/backend-api/codex/responses/compact", "codex_cli_rs/1", `{"model":"two/gpt","input":[]}`, 200, "codex-sub"},
		{"antigravity", agy + "streamGenerateContent", "", native, 200, "agy-sub"},
		{"antigravity-opus", "/v1beta/models/three/opus:generateContent", "", native, 200, "agy-sub"},
		{"antigravity-count", agy + "countTokens", "", native, 200, "agy-sub"},
		{"chat-claude", chat, "claude-cli/2", `{"model":"one/opus","messages":[]}`, 400, ""},
		{"chat-codex", chat, "Prism-Assistant", `{"model":"two/gpt","stream":true,"messages":[]}`, 400, ""},
		{"chat-agy", chat, "Bun/1", `{"model":"three/neon","messages":[]}`, 400, ""},
		{"wrong-codex-client", codex, "other", `{"model":"two/gpt","input":[]}`, 400, ""},
		{"wrong-claude-client", claude, "other", `{"model":"one/opus","messages":[]}`, 400, ""},
		{"wrong-agy-client", agy + "generateContent", "", `{"systemInstruction":{"parts":[{"text":"Antigravity"}]},"contents":[]}`, 400, ""},
		{"wrong-agy-transport", agy + "generateContent", "other", native, 400, ""},
		{"messages-count-agy", claude + "/count_tokens", "claude-cli/2", `{"model":"three/opus","messages":[]}`, 400, ""},
		{"gemini-claude", "/v1beta/models/one/opus:generateContent", "", native, 400, ""},
		{"codex-claude", codex, "codex_cli_rs/1", `{"model":"one/opus","input":[]}`, 400, ""},
		{"messages-codex", claude, "claude-cli/2", `{"model":"two/gpt(high)","messages":[]}`, 400, ""},
		{"claude-key", codex, "T3 Code/1", `{"model":"key/opus","input":[]}`, 200, "claude-key"},
		{"codex-key", chat, "other", `{"model":"key/gpt","messages":[]}`, 200, "codex-key"},
		{"mixed", chat, "other", `{"model":"mixed","messages":[]}`, 200, "claude-key"},
		{"cloud", chat, "Bun/1", `{"model":"cloud/neon","messages":[]}`, 200, "cloud"},
		{"auto", codex, "codex_cli_rs/1", `{"model":"auto","input":[]}`, 400, ""},
		{"auto-suffix", chat, "other", `{"model":"auto(high)","messages":[],"stream":true}`, 400, ""},
		{"voice", chat, "other", `{"model":"claude-voice","messages":[]}`, 400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, r := range recorders {
				r.last.Store("")
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer test-key")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", tc.ua)
			if tc.ua == "T3 Code/1" {
				req.Header.Set("Originator", "T3 Code")
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			var got string
			for _, r := range recorders {
				got += r.last.Load().(string)
			}
			if got != tc.want || rec.Code != tc.status {
				t.Fatalf("got %d via %q, want %d via %q: %s", rec.Code, got, tc.status, tc.want, rec.Body.String())
			}
		})
	}

	t.Run("direct Codex selection", func(t *testing.T) {
		opts := executor.Options{Headers: http.Header{"User-Agent": {"other"}}}
		if a, err := m.SelectAuthByKind(t.Context(), "codex", "", auth.AuthKindOAuth, opts); a != nil || err == nil {
			t.Fatalf("unexpected Live credential %v, error %v", a, err)
		}
		if a, err := m.SelectAuthWithCredentialPolicy(t.Context(), "codex", "two/gpt", auth.CredentialPolicyCodexAlphaSearchV1, opts); a != nil || err == nil {
			t.Fatalf("unexpected search credential %v, error %v", a, err)
		}
	})
	t.Run("websocket", func(t *testing.T) {
		wsServer := httptest.NewServer(srv.Handler())
		defer wsServer.Close()
		for _, model := range []string{"auto", "auto(high)", "one/opus", "two/gpt", "three/neon"} {
			for _, r := range recorders {
				r.last.Store("")
			}
			header := http.Header{"Authorization": {"Bearer test-key"}, "User-Agent": {"other"}}
			conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(wsServer.URL, "http")+"/v1/responses", header)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+model+`","input":[]}`)); err != nil {
				_ = conn.Close()
				t.Fatal(err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, frame, err := conn.ReadMessage()
			_ = conn.Close()
			if err != nil || !strings.Contains(string(frame), `"status":400`) {
				t.Fatalf("%s: expected error, got %s (%v)", model, frame, err)
			}
			for _, r := range recorders {
				if id := r.last.Load().(string); id != "" {
					t.Fatalf("%s reached %s", model, id)
				}
			}
		}
	})
}
