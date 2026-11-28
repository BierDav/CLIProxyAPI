package helps

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type inferenceOriginKey struct{}

// WithInferenceEgress identifies the origin of a provider inference request.
// A draining deployment may allow this dial without allowing credential or
// state traffic. Redirects to a different authority do not inherit it.
func WithInferenceEgress(req *http.Request) *http.Request {
	if !inferenceEgressEnabled() {
		return req
	}
	return req.WithContext(InferenceEgressContext(req.Context(), req.URL))
}

// InferenceEgressContext is also used by the Codex WebSocket handshake.
func InferenceEgressContext(ctx context.Context, target *url.URL) context.Context {
	if !inferenceEgressEnabled() || target == nil || target.Hostname() == "" {
		return ctx
	}
	port := target.Port()
	if port == "" {
		switch target.Scheme {
		case "http", "ws":
			port = "80"
		case "https", "wss":
			port = "443"
		default:
			return ctx
		}
	}
	return context.WithValue(ctx, inferenceOriginKey{}, net.JoinHostPort(target.Hostname(), port))
}

func inferenceEgressEnabled() bool {
	return inferenceSocketControl != nil && os.Getenv("CLIPROXY_HA_INFERENCE_EGRESS") == "1"
}

var inferenceResolver = net.Resolver{
	PreferGo: true,
	Dial:     (&net.Dialer{Control: inferenceSocketControl}).DialContext,
}

// WithInferenceDial leaves an ordinary dial unchanged unless it is to the
// original inference authority. Auth clients and proxy hops stay unmarked.
func WithInferenceDial(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return withInferenceDial(dialer.DialContext, *dialer)
}

func withInferenceDial(fallback func(context.Context, string, string) (net.Conn, error), dialer net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	dialer.Control = inferenceSocketControl
	dialer.Resolver = &inferenceResolver
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		origin, _ := ctx.Value(inferenceOriginKey{}).(string)
		if origin != "" && strings.EqualFold(address, origin) {
			return dialer.DialContext(ctx, network, address)
		}
		return fallback(ctx, network, address)
	}
}

type inferenceDirectDialer struct {
	dial func(context.Context, string, string) (net.Conn, error)
}

func (d inferenceDirectDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d inferenceDirectDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.dial(ctx, network, address)
}

var directInferenceDialer = inferenceDirectDialer{dial: WithInferenceDial(&net.Dialer{})}

// Use a separate pool so an inference connection cannot be lent to callers of
// the global default HTTP client.
var drainInferenceTransport = sync.OnceValue(func() *http.Transport {
	return enableInferenceDial(http.DefaultTransport.(*http.Transport).Clone())
})

func defaultInferenceTransport() http.RoundTripper {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok && transport.DialContext != nil && inferenceEgressEnabled() {
		return drainInferenceTransport()
	}
	return http.DefaultTransport
}

// enableInferenceDial is only used on freshly constructed direct transports.
// A SOCKS transport dials the proxy from inside DialContext and cannot be
// wrapped here without changing its routing. The role follows the socket in a
// pool; the fence controls new connections, not reuse within an existing pool.
func enableInferenceDial(transport *http.Transport) *http.Transport {
	if transport != nil && transport.DialContext != nil && inferenceEgressEnabled() {
		// These transports clone the standard library default dialer.
		transport.DialContext = withInferenceDial(transport.DialContext, net.Dialer{
			Timeout: 30 * time.Second, KeepAlive: 30 * time.Second,
		})
	}
	return transport
}
