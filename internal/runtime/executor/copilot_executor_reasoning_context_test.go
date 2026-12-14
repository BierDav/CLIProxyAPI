package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// copilotContextUpstream refuses reasoning.context "all_turns" for the models
// in refuse, as GitHub does for gpt-5.3-codex.
type copilotContextUpstream struct {
	t        *testing.T
	selected string
	refuse   map[string]bool
	contexts []string // "model context" per inference
}

func (u *copilotContextUpstream) ctx(parent context.Context) context.Context {
	return context.WithValue(parent, "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		reply := func(status int, payload string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Request: r, Body: io.NopCloser(strings.NewReader(payload))}, nil
		}
		switch r.URL.Path {
		case "/auto":
			return reply(http.StatusOK, `{"session_token":"session-1","selected_model":{"id":"`+u.selected+`"}}`)
		case copilot.Responses:
			model, reasoningContext := ojson.GetBytesNoCopy(body, "model").String(), ojson.GetBytesNoCopy(body, "reasoning.context").String()
			u.contexts = append(u.contexts, model+" "+reasoningContext)
			if reasoningContext == "all_turns" && u.refuse[model] {
				return reply(http.StatusBadRequest, `{"error":{"code":"invalid_request_body","message":"Unsupported value: 'all_turns' is not supported with the '`+model+`' model. Supported values are: 'auto' and 'current_turn'."}}`)
			}
			return reply(http.StatusOK, copilotFusionTestResponse)
		}
		u.t.Fatalf("unexpected upstream request %s", r.URL)
		return nil, nil
	}))
}

func executeCopilotContextTest(t *testing.T, e *CopilotExecutor, u *copilotContextUpstream, model string, stream bool, catalog ...string) error {
	t.Helper()
	auth := copilotFusionTestAuth(catalog...)
	req := cliproxyexecutor.Request{Model: copilot.ModelPrefix + model, Payload: []byte(`{"model":"` + model + `","stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,"reasoning":{"effort":"medium","context":"all_turns"},"input":[{"role":"user","content":[{"type":"input_text","text":"Reply with exactly: pong"}]}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: tr.FormatOpenAIResponse, OriginalRequest: req.Payload, Stream: stream}
	ctx := u.ctx(t.Context())
	opts, err := e.PlanRequestRoute(ctx, auth, req, opts, false)
	if err != nil {
		return err
	}
	if !stream {
		_, err = e.Execute(ctx, auth, req, opts)
		return err
	}
	result, err := e.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		return err
	}
	for range result.Chunks {
	}
	return nil
}

func TestCopilotRemembersAllTurnsRefusal(t *testing.T) {
	copilotCurrentTurnOnly.Delete("gpt-5.3-codex")
	t.Cleanup(func() { copilotCurrentTurnOnly.Delete("gpt-5.3-codex") })
	u := &copilotContextUpstream{t: t, selected: "gpt-5.3-codex", refuse: map[string]bool{"gpt-5.3-codex": true}}
	e := NewCopilotExecutor(nil)
	if err := executeCopilotContextTest(t, e, u, "gpt-5.3-codex", false, "gpt-5.3-codex"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(u.contexts, ","); got != "gpt-5.3-codex all_turns,gpt-5.3-codex " {
		t.Fatalf("inferences = %q, want a refusal then a retry without reasoning.context", got)
	}
	// The refusal is remembered: the next request leaves the field out up front.
	u.contexts = nil
	if err := executeCopilotContextTest(t, e, u, "gpt-5.3-codex", true, "gpt-5.3-codex"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(u.contexts, ","); got != "gpt-5.3-codex " {
		t.Fatalf("inferences = %q, want one request without reasoning.context", got)
	}
}

func TestCopilotStreamRetriesWithoutAllTurns(t *testing.T) {
	copilotCurrentTurnOnly.Delete("gpt-5.3-codex")
	t.Cleanup(func() { copilotCurrentTurnOnly.Delete("gpt-5.3-codex") })
	u := &copilotContextUpstream{t: t, refuse: map[string]bool{"gpt-5.3-codex": true}}
	if err := executeCopilotContextTest(t, NewCopilotExecutor(nil), u, "gpt-5.3-codex", true, "gpt-5.3-codex"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(u.contexts, ","); got != "gpt-5.3-codex all_turns,gpt-5.3-codex " {
		t.Fatalf("inferences = %q, want a refusal then a retry without reasoning.context", got)
	}
}

func TestCopilotKeepsAllTurnsForSupportingModel(t *testing.T) {
	u := &copilotContextUpstream{t: t}
	if err := executeCopilotContextTest(t, NewCopilotExecutor(nil), u, "gpt-6-luna", false, "gpt-6-luna"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(u.contexts, ","); got != "gpt-6-luna all_turns" {
		t.Fatalf("inferences = %q, want reasoning.context kept", got)
	}
}
