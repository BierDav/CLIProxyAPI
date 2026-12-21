package live

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// What OpenAI answers a token it no longer takes (seen when an account's plan changed).
const tokenExpiredBody = `{"error":{"message":"Provided authentication token is expired.","type":null,"code":"token_expired","param":null},"status":401}`

// rejectingExecutor answers 401 token_expired to the tokens in rejected and
// a live call to every other; it records each call's token and credential.
type rejectingExecutor struct {
	mu        sync.Mutex
	rejected  map[string]bool
	refreshTo string
	tokens    []string
	authIDs   []string
	refreshes int
	// rejectFirst also rejects the token of the first call, whichever it is.
	rejectFirst bool
}

func (*rejectingExecutor) Identifier() string { return "codex" }

func (*rejectingExecutor) Execute(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (*rejectingExecutor) ExecuteStream(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *rejectingExecutor) Refresh(_ context.Context, credential *auth.Auth) (*auth.Auth, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refreshes++
	if e.refreshTo == "" {
		return nil, errors.New("refresh token revoked")
	}
	updated := credential.Clone()
	updated.Metadata["access_token"] = e.refreshTo
	return updated, nil
}

func (*rejectingExecutor) CountTokens(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (*rejectingExecutor) PrepareRequest(req *http.Request, credential *auth.Auth) error {
	token, _ := credential.Metadata["access_token"].(string)
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func (e *rejectingExecutor) HttpRequest(_ context.Context, credential *auth.Auth, req *http.Request) (*http.Response, error) {
	_, _ = io.ReadAll(req.Body)
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	e.mu.Lock()
	e.tokens = append(e.tokens, token)
	e.authIDs = append(e.authIDs, credential.ID)
	if e.rejectFirst && len(e.tokens) == 1 {
		e.rejected[token] = true
	}
	rejected := e.rejected[token]
	e.mu.Unlock()
	if rejected {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(tokenExpiredBody)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusCreated,
		Header: http.Header{
			"Content-Type": []string{"application/sdp"},
			"Location":     []string{"/v1/live/call-123"},
		},
		Body: io.NopCloser(strings.NewReader("v=0\r\no=upstream-answer\r\n")),
	}, nil
}

// sequenceMediaRelay hands out a new session per call, remembering each route.
type sequenceMediaRelay struct {
	routes   []mediaSessionRoute
	sessions []*fakeMediaSession
}

func (r *sequenceMediaRelay) NewSession(_ context.Context, _ string, route mediaSessionRoute) (mediaRelaySession, string, error) {
	session := &fakeMediaSession{downstreamSDP: "v=0\r\no=downstream-answer\r\n"}
	r.routes = append(r.routes, route)
	r.sessions = append(r.sessions, session)
	return session, "v=0\r\no=gateway-offer\r\n", nil
}

func serveLiveCall(t *testing.T, handler *Handler) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/v1/live", handler.Handle)
	req := httptest.NewRequest(http.MethodPost, "/v1/live", strings.NewReader(`{"model":"gpt-live-1-codex","sdp":"v=0"}`))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

func TestHandlerRefreshesRejectedTokenAndRetries(t *testing.T) {
	manager := auth.NewManager(nil, nil, nil)
	executor := &rejectingExecutor{rejected: map[string]bool{"revoked-token": true}, refreshTo: "fresh-token"}
	manager.RegisterExecutor(executor)
	registerCredential(t, manager, &auth.Auth{
		ID:       "codex-oauth",
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{"access_token": "revoked-token", "refresh_token": "refresh-token"},
	})
	relay := &sequenceMediaRelay{}
	handler := NewHandler(manager, &config.Config{})
	handler.mediaRelay = relay

	recorder := serveLiveCall(t, handler)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusCreated, recorder.Body.String())
	}
	if executor.refreshes != 1 {
		t.Fatalf("refreshes = %d, want 1", executor.refreshes)
	}
	if got := strings.Join(executor.tokens, ","); got != "revoked-token,fresh-token" {
		t.Fatalf("tokens sent = %s, want the rejected one, then the refreshed one", got)
	}
	// The same credential on the same route: its relay session takes the retry.
	if len(relay.sessions) != 1 || relay.sessions[0].closed.Load() {
		t.Fatalf("relay sessions = %d (first closed %v), want the one session kept", len(relay.sessions), len(relay.sessions) > 0 && relay.sessions[0].closed.Load())
	}
	if stored, ok := handler.sessions.peek("call-123"); !ok || stored.authID != "codex-oauth" {
		t.Fatalf("stored live session = %#v, ok=%t", stored, ok)
	}
}

func TestHandlerFailsOverFromRejectedCredential(t *testing.T) {
	manager := auth.NewManager(nil, nil, nil)
	// Whichever credential the selector picks first is the rejected one.
	executor := &rejectingExecutor{rejected: map[string]bool{}, rejectFirst: true}
	manager.RegisterExecutor(executor)
	// Without a refresh token neither can be refreshed: only another credential helps.
	for _, id := range []string{"a", "b"} {
		registerCredential(t, manager, &auth.Auth{
			ID:       "codex-" + id,
			Provider: "codex",
			Status:   auth.StatusActive,
			Metadata: map[string]any{"access_token": "token-" + id},
		})
	}
	relay := &sequenceMediaRelay{}
	handler := NewHandler(manager, &config.Config{})
	handler.mediaRelay = relay

	recorder := serveLiveCall(t, handler)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusCreated, recorder.Body.String())
	}
	if len(executor.authIDs) != 2 || executor.authIDs[0] == executor.authIDs[1] {
		t.Fatalf("credentials used = %v, want the rejected one, then another", executor.authIDs)
	}
	if len(relay.sessions) != 2 {
		t.Fatalf("relay sessions = %d, want one per credential", len(relay.sessions))
	}
	if !relay.sessions[0].closed.Load() || relay.sessions[0].closeReason != "credential_rejected" {
		t.Fatalf("rejected credential's relay session closed=%v reason=%q", relay.sessions[0].closed.Load(), relay.sessions[0].closeReason)
	}
	if relay.sessions[1].closed.Load() {
		t.Fatal("the retry's relay session was closed")
	}
	if relay.routes[0].authIndex == relay.routes[1].authIndex {
		t.Fatalf("relay routes share auth index %q", relay.routes[0].authIndex)
	}
	if stored, ok := handler.sessions.peek("call-123"); !ok || stored.authID != executor.authIDs[1] {
		t.Fatalf("stored live session = %#v, ok=%t, want credential %s", stored, ok, executor.authIDs[1])
	}

	// The rejected token stays skipped: the next call goes straight to the other credential.
	rejectedID := executor.authIDs[0]
	executor.authIDs = nil
	if recorder := serveLiveCall(t, handler); recorder.Code != http.StatusCreated {
		t.Fatalf("second call status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if len(executor.authIDs) != 1 || executor.authIDs[0] == rejectedID {
		t.Fatalf("second call used %v, want only the working credential", executor.authIDs)
	}
}

func TestHandlerPassesUnauthorizedOnWithoutAnotherCredential(t *testing.T) {
	manager := auth.NewManager(nil, nil, nil)
	executor := &rejectingExecutor{rejected: map[string]bool{"revoked-token": true}}
	manager.RegisterExecutor(executor)
	registerCredential(t, manager, &auth.Auth{
		ID:       "codex-oauth",
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{"access_token": "revoked-token"},
	})
	relay := &sequenceMediaRelay{}
	handler := NewHandler(manager, &config.Config{})
	handler.mediaRelay = relay

	recorder := serveLiveCall(t, handler)

	if recorder.Code != http.StatusUnauthorized || recorder.Body.String() != tokenExpiredBody {
		t.Fatalf("status = %d body = %q, want upstream's 401 as it was", recorder.Code, recorder.Body.String())
	}
	if len(executor.tokens) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(executor.tokens))
	}
	if len(relay.sessions) != 1 || !relay.sessions[0].closed.Load() {
		t.Fatal("the unretained relay session was not closed")
	}
}
