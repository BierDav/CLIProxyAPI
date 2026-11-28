package helps

import (
	"context"
	"net"
	"net/http"
	"testing"

	"golang.org/x/net/proxy"
	"golang.org/x/sys/unix"
)

func TestInferenceEgressMarksOnlyOriginalAuthority(t *testing.T) {
	t.Setenv("CLIPROXY_HA_INFERENCE_EGRESS", "1")
	listen := func() net.Listener {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	origin, other := listen(), listen()
	req, err := http.NewRequest(http.MethodPost, "http://"+origin.Addr().String()+"/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithInferenceEgress(req).Context()
	type dialFunc func(context.Context, string, string) (net.Conn, error)
	dialers := map[string]dialFunc{
		"Claude Code uTLS":  claudeCodeDialer("").(proxy.ContextDialer).DialContext,
		"Codex Chrome uTLS": newUtlsRoundTripper("").dialer.(proxy.ContextDialer).DialContext,
		"default HTTP":      defaultInferenceTransport().(*http.Transport).DialContext,
	}
	for _, setting := range []string{"", "direct"} {
		transport, errBuild := buildPooledBaseTransport(setting)
		if errBuild != nil {
			t.Fatal(errBuild)
		}
		dialers["pooled HTTP ("+setting+")"] = transport.DialContext
	}
	// K3s separately tests the marked DNS resolver while the fence is closed.
	for name, dial := range dialers {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				ctx  context.Context
				addr string
				want int
			}{
				{"inference", ctx, origin.Addr().String(), inferenceSocketPriority},
				{"redirect or proxy hop", ctx, other.Addr().String(), 0},
				{"unclassified", req.Context(), origin.Addr().String(), 0},
			} {
				t.Run(tc.name, func(t *testing.T) {
					conn, errDial := dial(tc.ctx, "tcp", tc.addr)
					if errDial != nil {
						t.Fatal(errDial)
					}
					defer func() { _ = conn.Close() }()
					socket, errSocket := conn.(*net.TCPConn).SyscallConn()
					if errSocket != nil {
						t.Fatal(errSocket)
					}
					var got int
					if errControl := socket.Control(func(fd uintptr) {
						got, errSocket = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PRIORITY)
					}); errControl != nil || errSocket != nil || got != tc.want {
						t.Fatalf("priority = %d, want %d; control=%v socket=%v", got, tc.want, errControl, errSocket)
					}
				})
			}
		})
	}
}
