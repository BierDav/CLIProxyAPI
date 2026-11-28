package executor

import (
	"context"
	"net"
	"net/url"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"golang.org/x/sys/unix"
)

func TestCodexWebsocketInferenceDialPriority(t *testing.T) {
	t.Setenv("CLIPROXY_HA_INFERENCE_EGRESS", "1")
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	defer func() { _ = listener.Close() }()

	ctx := context.Background()
	target := &url.URL{Scheme: "ws", Host: listener.Addr().String(), Path: "/responses"}
	dialer := newProxyAwareWebsocketDialer(ctx, nil, nil)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want int
	}{
		{"inference", helps.InferenceEgressContext(ctx, target), 6},
		{"unclassified", ctx, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, errDial := dialer.NetDialContext(tc.ctx, "tcp", target.Host)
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
}
