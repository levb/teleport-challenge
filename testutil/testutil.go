// Package testutil holds the helpers that the tests of several packages share. It imports
// only the standard library, so that the in-package tests of any package may import it.
package testutil

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"
)

// hangGuard bounds every wait in this package, so that a hang fails the test with a
// message. Nothing relies on it for timing.
const hangGuard = 20 * time.Second

// WaitFor checks cond every 10ms until it holds, and fails the test after 20s. It is for
// states no event announces, such as the goroutine count.
func WaitFor(tb testing.TB, what string, cond func() bool) {
	tb.Helper()
	deadline := time.Now().Add(hangGuard)
	for !cond() {
		if time.Now().After(deadline) {
			tb.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// CheckNoLeaks fails the test if the goroutine count is not back to its current value by
// the time the cleanups registered after this call have run.
func CheckNoLeaks(tb testing.TB) {
	tb.Helper()
	base := runtime.NumGoroutine()
	tb.Cleanup(func() {
		WaitFor(tb, fmt.Sprintf("goroutines back to %d", base), func() bool {
			return runtime.NumGoroutine() <= base
		})
	})
}

// Pattern returns n bytes that cover all 256 values and differ between nearby offsets.
func Pattern(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i ^ i>>8 ^ i>>16)
	}

	return p
}

// PublicFile writes data to a new file that job uids can read, and returns its path. The
// file is removed at cleanup.
func PublicFile(tb testing.TB, data []byte) string {
	tb.Helper()
	dir, err := os.MkdirTemp("", "jobworker-test-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(dir+"/data", data, 0o644); err != nil {
		tb.Fatal(err)
	}

	return dir + "/data"
}
