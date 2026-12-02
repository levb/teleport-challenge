package testutil

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// NeedCgroupV2 skips the test unless it runs as root on cgroup v2 with the cpu, memory,
// and io controllers.
func NeedCgroupV2(tb testing.TB) {
	tb.Helper()
	if os.Geteuid() != 0 {
		tb.Skip("needs root")
	}
	b, err := os.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		tb.Skipf("needs cgroup v2: %v", err)
	}
	for _, c := range []string{"cpu", "memory", "io"} {
		if !slices.Contains(strings.Fields(string(b)), c) {
			tb.Skipf("needs the %s controller; have %q", c, strings.TrimSpace(string(b)))
		}
	}
}

// Purge kills everything in the child cgroups of root, then removes them and root. It does
// not trust the code under test: for each cgroup it thaws it, lifts its limits, and
// repeats cgroup.kill and a SIGKILL to every pid until the cgroup is empty. Between rounds
// it waits for its own inotify watch (a kernel notice that the file changed) on
// cgroup.events to fire, or 100ms at most, and it gives up after 20s. A root that does not
// exist is left alone.
func Purge(tb testing.TB, root string) {
	deadline := time.Now().Add(hangGuard)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		tb.Errorf("purge: %v", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := root + "/" + e.Name()
		fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
		if err != nil {
			tb.Errorf("purge: %v", err)

			continue
		}
		in := os.NewFile(uintptr(fd), "inotify")
		syscall.InotifyAddWatch(fd, p+"/cgroup.events", syscall.IN_MODIFY)
		os.WriteFile(p+"/cgroup.freeze", []byte("0"), 0)
		os.WriteFile(p+"/cpu.max", []byte("max"), 0)
		ioMax, _ := os.ReadFile(p + "/io.max")
		for _, line := range strings.Split(strings.TrimSpace(string(ioMax)), "\n") {
			if dev, _, ok := strings.Cut(line, " "); ok {
				os.WriteFile(p+"/io.max", []byte(dev+" rbps=max wbps=max riops=max wiops=max"), 0)
			}
		}
		var buf [64]byte
		for {
			os.WriteFile(p+"/cgroup.kill", []byte("1"), 0)
			procs, _ := os.ReadFile(p + "/cgroup.procs")
			if len(procs) == 0 {
				break
			}
			for _, f := range strings.Fields(string(procs)) {
				if pid, _ := strconv.Atoi(f); pid > 0 { // 0 or -1 would signal a group
					syscall.Kill(pid, syscall.SIGKILL)
				}
			}
			if time.Now().After(deadline) {
				tb.Errorf("purge %s: still holds pids %s", p, strings.Fields(string(procs)))

				break
			}
			in.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			in.Read(buf[:])
		}
		in.Close()
		if err := os.Remove(p); err != nil {
			tb.Errorf("purge: %v", err)
		}
	}
	if err := os.Remove(root); err != nil {
		tb.Errorf("purge: %v", err)
	}
}
