//go:build linux

package output

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// pipeCapacity returns the capacity in bytes of the pipe behind rc.
func pipeCapacity(rc syscall.RawConn) (n int, err error) {
	if cerr := rc.Control(func(fd uintptr) {
		n, err = unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0)
	}); cerr != nil {
		return 0, cerr
	}

	return n, err
}
