//go:build !linux

package helps

import "syscall"

var inferenceSocketControl func(string, string, syscall.RawConn) error
