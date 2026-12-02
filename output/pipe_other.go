//go:build !linux

package output

import "syscall"

// pipeCapacity returns 65536, the default Linux pipe size, where there is no F_GETPIPE_SZ
// to ask a pipe's capacity. A macOS pipe grows to that size under load.
func pipeCapacity(syscall.RawConn) (int, error) {
	return 65536, nil
}
