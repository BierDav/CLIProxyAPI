package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// errGoogleNotLinked is returned by Google tools when no account is linked.
var errGoogleNotLinked = errors.New("no Google account is linked")

// tokenEarlyRefresh renews a cached access token this long before it expires.
const tokenEarlyRefresh = 2 * time.Minute

// googleToken returns a valid access token for the linked Google account,
// refreshing it with the refresh token when the cached one is about to expire.
func (h *hub) googleToken(ctx context.Context) (string, error) {
	account := h.accounts.Google
	if account == nil || account.RefreshToken == "" {
		return "", errGoogleNotLinked
	}
	h.tokenMu.Lock()
	defer h.tokenMu.Unlock()
	if h.accessToken != "" && h.now().Before(h.tokenExpiry.Add(-tokenEarlyRefresh)) {
		return h.accessToken, nil
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {account.RefreshToken},
		"client_id":     {account.ClientID},
		"client_secret": {account.ClientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("google token: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := h.doJSON(req, &out); err != nil {
		return "", fmt.Errorf("google token refresh failed: %w", err)
	}
	if out.AccessToken == "" {
		return "", errors.New("google token refresh failed: no access token in response")
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	h.accessToken = out.AccessToken
	h.tokenExpiry = h.now().Add(time.Duration(out.ExpiresIn) * time.Second)
	return h.accessToken, nil
}

// dropGoogleToken forgets a cached access token the API rejected.
func (h *hub) dropGoogleToken(token string) {
	h.tokenMu.Lock()
	defer h.tokenMu.Unlock()
	if h.accessToken == token {
		h.accessToken = ""
	}
}

// googleDo sends a Google API request built by build with a bearer token and
// decodes the JSON answer into out. A 401 drops the cached token and retries
// once with a fresh one (the rejected request did not run).
func (h *hub) googleDo(ctx context.Context, build func() (*http.Request, error), out any) error {
	for attempt := 0; ; attempt++ {
		token, err := h.googleToken(ctx)
		if err != nil {
			return err
		}
		req, err := build()
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		err = h.doJSON(req, out)
		var httpErr *httpError
		if attempt == 0 && errors.As(err, &httpErr) && httpErr.Status == http.StatusUnauthorized {
			h.dropGoogleToken(token)
			continue
		}
		return err
	}
}

// googleGet is googleDo for a GET of rawURL.
func (h *hub) googleGet(ctx context.Context, rawURL string, out any) error {
	return h.googleDo(ctx, func() (*http.Request, error) {
		return newJSONRequest(ctx, http.MethodGet, rawURL, nil)
	}, out)
}

// googleSend is googleDo for a request with a JSON body.
func (h *hub) googleSend(ctx context.Context, method, rawURL string, body, out any) error {
	return h.googleDo(ctx, func() (*http.Request, error) {
		return newJSONRequest(ctx, method, rawURL, body)
	}, out)
}

// googleStatus returns the HTTP status and Google error status ("NOT_FOUND",
// "FAILED_PRECONDITION", ...) of err, or zero values.
func googleStatus(err error) (int, string) {
	var httpErr *httpError
	if !errors.As(err, &httpErr) {
		return 0, ""
	}
	return httpErr.Status, apiErrorMessage(httpErr.Body)
}
