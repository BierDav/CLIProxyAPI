package mcpgateway

import (
	"context"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"golang.org/x/sys/unix"
)

// MCP traffic is not inference traffic: only an upstream with
// inference-egress set gets the drain-fence socket priority, even for a dial
// whose context carries the inference origin.
func TestUpstreamInferenceEgressIsOptIn(t *testing.T) {
	t.Setenv("CLIPROXY_HA_INFERENCE_EGRESS", "1")
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	defer func() { _ = listener.Close() }()
	target := &url.URL{Scheme: "http", Host: listener.Addr().String(), Path: "/mcp"}

	for _, tc := range []struct {
		name   string
		optIn  bool
		wanted int
	}{
		{"default off", false, 0},
		{"opt in", true, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(upstreamSpec{Name: "u", Transport: transportStreamableHTTP, URL: target.String(), InferenceEgress: tc.optIn}, time.Second, make(chan struct{}, 1))
			defer u.close()
			ctx := helps.InferenceEgressContext(context.Background(), target)
			conn, errDial := u.transport.DialContext(ctx, "tcp", target.Host)
			if errDial != nil {
				t.Fatal(errDial)
			}
			defer func() { _ = conn.Close() }()
			raw, errRaw := conn.(*net.TCPConn).SyscallConn()
			if errRaw != nil {
				t.Fatal(errRaw)
			}
			var got int
			var errOpt error
			if errControl := raw.Control(func(fd uintptr) {
				got, errOpt = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PRIORITY)
			}); errControl != nil || errOpt != nil {
				t.Fatalf("control=%v getsockopt=%v", errControl, errOpt)
			}
			if got != tc.wanted {
				t.Fatalf("SO_PRIORITY = %d, want %d", got, tc.wanted)
			}
		})
	}
}
