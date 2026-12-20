package live

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type liveSessionTestResponse struct {
	Session   map[string]any `json:"session"`
	Transport struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	} `json:"transport"`
	Error struct {
		Type string `json:"type"`
	} `json:"error"`
}

func newLiveSessionTestHandler(t *testing.T, upstreamAnswer string) (*Handler, *captureExecutor, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := auth.NewManager(nil, nil, nil)
	executor := &captureExecutor{responseBody: &trackedResponseBody{Reader: strings.NewReader(upstreamAnswer)}}
	manager.RegisterExecutor(executor)
	registerCredential(t, manager, &auth.Auth{
		ID:       "codex-oauth",
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{"access_token": "oauth-token"},
	})
	handler := NewHandler(manager, nil)
	router := gin.New()
	router.POST("/v1/live/sessions", handler.HandleLiveSession)
	return handler, executor, router
}

func postLiveSession(router *gin.Engine, body string) (*httptest.ResponseRecorder, liveSessionTestResponse) {
	request := httptest.NewRequest(http.MethodPost, "/v1/live/sessions", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	var response liveSessionTestResponse
	_ = json.Unmarshal(recorder.Body.Bytes(), &response)
	return recorder, response
}

func TestHandleLiveSessionRelaysMediaAndReturnsLiveShape(t *testing.T) {
	handler, executor, router := newLiveSessionTestHandler(t, "v=0\r\no=upstream-answer\r\n")
	mediaSession := &fakeMediaSession{downstreamSDP: "v=0\r\no=downstream-answer\r\n"}
	mediaRelay := &fakeMediaRelay{upstreamOffer: "v=0\r\no=gateway-offer\r\n", session: mediaSession}
	handler.mediaRelay = mediaRelay

	recorder, response := postLiveSession(router, `{
		"session":{"model":"gpt-live-1.2","instructions":"help"},
		"transport":{"type":"webrtc","sdp":"v=0\r\no=browser-offer\r\n"}
	}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusCreated, recorder.Body.String())
	}
	if got := recorder.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := recorder.Header().Get("Location"); got != "/v1/live/sessions/call-123" {
		t.Fatalf("Location = %q, want Live session location", got)
	}
	if response.Session["id"] != "call-123" || response.Session["model"] != "gpt-live-1.2" || response.Session["instructions"] != "help" {
		t.Fatalf("response session = %#v", response.Session)
	}
	if response.Transport.Type != "webrtc" || response.Transport.SDP != mediaSession.downstreamSDP {
		t.Fatalf("response transport = %#v", response.Transport)
	}
	if mediaRelay.clientOffer != "v=0\r\no=browser-offer\r\n" {
		t.Fatalf("media client offer = %q", mediaRelay.clientOffer)
	}
	if mediaSession.upstreamAnswer != "v=0\r\no=upstream-answer\r\n" {
		t.Fatalf("accepted upstream answer = %q", mediaSession.upstreamAnswer)
	}

	var upstreamPayload struct {
		SDP     string         `json:"sdp"`
		Session map[string]any `json:"session"`
	}
	if errUnmarshal := json.Unmarshal(executor.body, &upstreamPayload); errUnmarshal != nil {
		t.Fatalf("unmarshal upstream body: %v; body=%s", errUnmarshal, executor.body)
	}
	if upstreamPayload.SDP != mediaRelay.upstreamOffer {
		t.Fatalf("upstream SDP = %q, want gateway offer", upstreamPayload.SDP)
	}
	if upstreamPayload.Session["model"] != "gpt-live-1.2-codex" || upstreamPayload.Session["instructions"] != "help" {
		t.Fatalf("upstream session = %#v", upstreamPayload.Session)
	}
	if got := executor.request.URL.String(); got != upstreamCallURL {
		t.Fatalf("upstream URL = %q, want %q", got, upstreamCallURL)
	}
	if got := executor.request.Header.Get("OpenAI-Alpha"); got != defaultLiveAlpha {
		t.Fatalf("upstream OpenAI-Alpha = %q, want %q", got, defaultLiveAlpha)
	}
	stored, ok := handler.sessions.peek("call-123")
	if !ok || stored.model != "gpt-live-1.2-codex" {
		t.Fatalf("stored live session = %#v, ok=%t", stored, ok)
	}
	if mediaSession.closed.Load() {
		t.Fatal("retained media session was closed")
	}
}

func TestHandleLiveSessionWithoutMediaRelayReturnsUpstreamAnswer(t *testing.T) {
	_, executor, router := newLiveSessionTestHandler(t, "v=0\r\no=upstream-answer\r\n")

	recorder, response := postLiveSession(router, `{"transport":{"sdp":"v=0\r\no=browser-offer\r\n"}}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusCreated, recorder.Body.String())
	}
	if response.Session["id"] != "call-123" || response.Transport.SDP != "v=0\r\no=upstream-answer\r\n" {
		t.Fatalf("response = %#v", response)
	}
	var upstreamPayload struct {
		SDP     string         `json:"sdp"`
		Session map[string]any `json:"session"`
	}
	if errUnmarshal := json.Unmarshal(executor.body, &upstreamPayload); errUnmarshal != nil {
		t.Fatalf("unmarshal upstream body: %v; body=%s", errUnmarshal, executor.body)
	}
	if upstreamPayload.SDP != "v=0\r\no=browser-offer\r\n" || upstreamPayload.Session["model"] != defaultLiveModel {
		t.Fatalf("upstream payload = %#v", upstreamPayload)
	}
}

func TestHandleLiveSessionRejectsInvalidRequests(t *testing.T) {
	_, executor, router := newLiveSessionTestHandler(t, "v=0\r\n")
	for name, body := range map[string]string{
		"not JSON":          `v=0`,
		"missing transport": `{"session":{"model":"gpt-live-1.2"}}`,
		"empty SDP":         `{"transport":{"type":"webrtc","sdp":" "}}`,
		"websocket":         `{"transport":{"type":"websocket","sdp":"v=0"}}`,
		"session array":     `{"session":[],"transport":{"sdp":"v=0"}}`,
	} {
		recorder, response := postLiveSession(router, body)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want %d; body=%s", name, recorder.Code, http.StatusBadRequest, recorder.Body.String())
		}
		if response.Error.Type != "invalid_request_error" {
			t.Errorf("%s: error type = %q, want invalid_request_error; body=%s", name, response.Error.Type, recorder.Body.String())
		}
	}
	if executor.httpCalls.Load() != 0 {
		t.Fatalf("invalid requests reached the upstream %d times", executor.httpCalls.Load())
	}
}
