package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/google/jsonschema-go/jsonschema"
	log "github.com/sirupsen/logrus"
)

const (
	// maxResponseBytes caps a response body read from an upstream API.
	maxResponseBytes = 16 << 20
	// maxErrorText caps upstream error text quoted in tool errors.
	maxErrorText = 300
)

// httpError is a non-2xx answer from an upstream API.
type httpError struct {
	Status int
	// Body is the start of the response body, for error text.
	Body []byte
}

func (e *httpError) Error() string {
	msg := apiErrorMessage(e.Body)
	if msg == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, msg)
}

// apiErrorMessage extracts the message of a Google style error body
// ({"error":{"message","status"}} or {"error":"x","error_description":"y"}),
// falling back to the shortened raw body.
func apiErrorMessage(body []byte) string {
	var google struct {
		Error json.RawMessage `json:"error"`
		Desc  string          `json:"error_description"`
	}
	if json.Unmarshal(body, &google) == nil && len(google.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		}
		if json.Unmarshal(google.Error, &obj) == nil && (obj.Message != "" || obj.Status != "") {
			return shorten(strings.TrimSpace(obj.Status+" "+obj.Message), maxErrorText)
		}
		var code string
		if json.Unmarshal(google.Error, &code) == nil {
			return shorten(strings.TrimSpace(code+" "+google.Desc), maxErrorText)
		}
	}
	return shorten(strings.TrimSpace(string(body)), maxErrorText)
}

// doJSON sends req, checks for a 2xx status and decodes the JSON body into out
// (if out is non-nil). Errors never include request headers or bodies.
func (h *hub) doJSON(req *http.Request, out any) error {
	return h.doJSONWith(h.client, req, out)
}

// doJSONWith is doJSON with another client.
func (h *hub) doJSONWith(client *http.Client, req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return cleanURLError(err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("mcp hub: close response body: %v", errClose)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("response larger than %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if len(body) > 4096 {
			body = body[:4096]
		}
		return &httpError{Status: resp.StatusCode, Body: body}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// sameSiteClient returns a copy of client that refuses redirects to another
// host or from https to http. Go resends a POST body on 307 and 308
// redirects, and Moodle requests carry the token in the body.
func sameSiteClient(client *http.Client) *http.Client {
	c := *client
	next := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		first := via[0].URL
		if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
			return fmt.Errorf("refused redirect to another site (%s)", req.URL.Host)
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

// newJSONRequest builds a request with a JSON body (nil for none).
func newJSONRequest(ctx context.Context, method, rawURL string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// cleanURLError drops the query string from a *url.Error so tokens passed in
// URLs never reach error text.
func cleanURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		u, errParse := url.Parse(urlErr.URL)
		if errParse == nil {
			u.RawQuery = ""
			u.Fragment = ""
			u.User = nil
			return fmt.Errorf("%s %s: %w", urlErr.Op, u.String(), urlErr.Err)
		}
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

// shorten cuts s to at most n runes.
func shorten(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n])
}

// cleanText makes untrusted text safe to return: valid UTF-8, no control
// characters, runs of white space collapsed to one space, at most n runes.
func cleanText(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	b.Grow(min(len(s), n*4))
	space := false
	count := 0
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '\u200b' || r == '\u200c' || r == '\u034f' || r == '\ufeff' {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			if count >= n {
				break
			}
			b.WriteByte(' ')
			count++
		}
		space = false
		if count >= n {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// errorText is error text safe for tool results and the cursor status.
func errorText(err error) string {
	return shorten(cleanText(err.Error(), 1000), maxErrorText)
}

// inputSchema infers the input schema of T and lets patch add bounds and
// defaults the struct tags cannot express.
func inputSchema[T any](patch func(props map[string]*jsonschema.Schema)) *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		// The input types are static; a failure is a programming error that
		// the tests catch. Fall back to letting the SDK infer the schema.
		return nil
	}
	if patch != nil {
		patch(schema.Properties)
	}
	return schema
}

func floatPtr(v float64) *float64 { return &v }

// rawDefault returns v as a JSON schema default value.
func rawDefault(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return data
}
