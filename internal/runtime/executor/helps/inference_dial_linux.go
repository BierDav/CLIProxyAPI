package helps

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// This unprivileged socket priority is the contract with the deployment's
// drain fence. It is applied before connect, including to resolver sockets.
const inferenceSocketPriority = 6

var inferenceSocketControl = func(_, _ string, socket syscall.RawConn) error {
	var errPriority error
	errControl := socket.Control(func(fd uintptr) {
		errPriority = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PRIORITY, inferenceSocketPriority)
	})
	if errControl != nil {
		return errControl
	}
	return errPriority
}
