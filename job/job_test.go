//go:build linux

package job

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/levb/job-worker/testutil"
)

// TestStates runs a job to each end state and checks its Status before and after.
func TestStates(t *testing.T) {
	const killGrace = time.Second
	m, _ := testManager(t, killGrace)
	for _, tc := range []struct {
		name     string
		argv     []string
		ready    bool // wait for the job to print "ready" first
		stop     bool
		want     State
		exitCode int
		signal   syscall.Signal
		output   string
	}{
		{name: "exited 0", argv: []string{"/bin/true"}, want: Exited},
		{name: "exited 3", argv: helperArgv("exit", "3"), want: Exited, exitCode: 3},
		{name: "signaled", argv: helperArgv("self-term"), want: Signaled, exitCode: -1, signal: syscall.SIGTERM},
		{name: "OOM in a child kills the main process", argv: helperArgv("oom-child"), want: Signaled, exitCode: -1, signal: syscall.SIGKILL},
		{name: "stopped", argv: []string{"/bin/sleep", "1000"}, stop: true, want: Stopped, exitCode: -1, signal: syscall.SIGTERM},
		{name: "stopped, handles SIGTERM", argv: helperArgv("trap-term"), ready: true, stop: true, want: Stopped, output: "ready\nbye\n"},
		{name: "killed, ignores SIGTERM", argv: helperArgv("ignore-term"), ready: true, stop: true, want: Killed, exitCode: -1, signal: syscall.SIGKILL, output: "ready\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now()
			id := start(t, m, tc.argv...)
			if tc.ready {
				if s := readLine(t, m, id); s != "ready" {
					t.Fatalf("first line %q, want ready", s)
				}
			}
			var stopped time.Duration
			if tc.stop {
				if st := status(t, m, id); st.State != Running || !st.Ended.IsZero() {
					t.Errorf("before Stop: %+v, want running", st)
				}
				t0 := time.Now()
				stop(t, m, id)
				stopped = time.Since(t0)
			}
			if out := readAll(t, m, id); string(out) != tc.output {
				t.Errorf("output %q, want %q", out, tc.output)
			}
			st := status(t, m, id)
			if st.State != tc.want || st.ExitCode != tc.exitCode || st.Signal != int(tc.signal) {
				t.Errorf("got %+v, want state %d, exit code %d, signal %d", st, tc.want, tc.exitCode, tc.signal)
			}
			if st.Owner != "alice" || st.Started.Before(before) || st.Ended.Before(st.Started) {
				t.Errorf("got %+v: wrong owner or times", st)
			}
			if tc.want == Killed && stopped < killGrace {
				t.Errorf("killed after %v, before the grace period of %v", stopped, killGrace)
			}
			if err := m.Stop(context.Background(), id); !errors.Is(err, ErrEnded) {
				t.Errorf("Stop on an ended job: %v, want ErrEnded", err)
			}
		})
	}
}

// TestOutputEndsAfterState checks that when a reader reaches the end of the output of a
// job that ends on its own, Status already says how the job ended, on every run.
func TestOutputEndsAfterState(t *testing.T) {
	m, _ := testManager(t, time.Second)
	for _, tc := range []struct {
		name string
		argv []string
		runs int
	}{
		// The output ends as the job exits: the reader races the waiter.
		{"exits", []string{"/bin/true"}, 200},
		// The output ends while the job still runs.
		{"closes its output, then exits", helperArgv("close-output", "100ms"), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running := 0
			for range tc.runs {
				id := start(t, m, tc.argv...)
				if out := readAll(t, m, id); len(out) > 0 {
					t.Fatalf("output %q, want none", out)
				}
				st := status(t, m, id)
				if st.State == Running {
					running++

					continue
				}
				if st.State != Exited || st.ExitCode != 0 || st.Ended.IsZero() {
					t.Fatalf("at the end of the output: %+v, want exited 0", st)
				}
			}
			if running > 0 {
				t.Errorf("%d of %d runs: running at the end of the output, want exited 0", running, tc.runs)
			}
		})
	}
}

// TestOutputEndCancel checks that a reader held at the end of the output of a job that
// still runs returns once its ctx ends.
func TestOutputEndCancel(t *testing.T) {
	m, _ := testManager(t, time.Second)
	id := start(t, m, helperArgv("close-output", "1000s")...)
	j, err := m.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-j.stream.Done():
	case <-time.After(hangGuard):
		t.Fatal("output still open at the hang guard")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r, err := m.Output(ctx, id)
	if err != nil {
		t.Fatalf("Output: %v", err)
	}
	if n, err := r.Read(make([]byte, 1)); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Read at the end of a running job's output = %d, %v; want 0, %v", n, err, context.DeadlineExceeded)
	}
	if st := status(t, m, id); st.State != Running {
		t.Errorf("got %+v, want running", st)
	}
	stop(t, m, id)
}

// TestLimits runs work that takes a known time at the job's limits, half a CPU and 50 MiB/s
// of disk IO, and checks that it takes at least 70% of that time. There is no upper bound,
// so a slow or busy machine cannot fail it.
func TestLimits(t *testing.T) {
	m, _ := testManager(t, time.Second)
	// The job's uid is unknown before Start, so the file is created here, writable by
	// anyone. It goes in outputDir, which is usually on disk: tmpfs (a filesystem in RAM)
	// accepts O_DIRECT (writes that bypass the page cache) since Linux 6.6 but has no
	// block device, so io.max never applies there.
	name := filepath.Join(outputDir, "jobworker-test-"+rand.Text())
	t.Cleanup(func() { os.Remove(name) })
	var skipIO string
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_DIRECT, 0o666)
	if err != nil {
		skipIO = fmt.Sprintf("open with O_DIRECT: %v", err)
	} else {
		defer f.Close()
		var fs unix.Statfs_t
		if err := f.Chmod(0o666); err != nil {
			t.Fatal(err)
		}
		if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
			t.Fatal(err)
		}
		if fs.Type == unix.TMPFS_MAGIC {
			skipIO = outputDir + " is tmpfs"
		}
	}

	for _, tc := range []struct {
		name    string
		argv    []string
		atLimit time.Duration
		skip    string
	}{
		{"CPU", helperArgv("spin", "1s"), 2 * time.Second, ""},
		{"disk IO", helperArgv("write-direct", name, "100"), 2 * time.Second, skipIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			t.Parallel()
			t0 := time.Now()
			id := start(t, m, tc.argv...)
			out := readAll(t, m, id)
			took := time.Since(t0)
			if st := status(t, m, id); st.State != Exited || st.ExitCode != 0 || len(out) > 0 {
				t.Fatalf("got %+v, output %q; want exited 0, no output", st, out)
			}
			if floor := tc.atLimit * 7 / 10; took < floor {
				t.Errorf("took %v, want at least %v at the limit", took, floor)
			}
		})
	}
}

// TestStopping cancels a Stop during the grace period: the job keeps running until the
// kill, and a second Stop waits for it.
func TestStopping(t *testing.T) {
	// Long enough that the job is still running when checked, under -race -cpu 1.
	const killGrace = time.Second
	m, _ := testManager(t, killGrace)
	id := start(t, m, helperArgv("ignore-term")...)
	if s := readLine(t, m, id); s != "ready" {
		t.Fatalf("first line %q, want ready", s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t0 := time.Now()
	if err := m.Stop(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop with a cancelled ctx = %v, want context.Canceled", err)
	}
	if st := status(t, m, id); st.State != Running {
		t.Errorf("in the grace period: %+v, want running", st)
	}
	stop(t, m, id)
	if d := time.Since(t0); d < killGrace {
		t.Errorf("second Stop returned after %v, before the grace period of %v", d, killGrace)
	}
	if st := status(t, m, id); st.State != Killed {
		t.Errorf("after the grace period: %+v, want killed", st)
	}
}

// TestRemoveFails checks that a job whose cgroup empties but cannot be removed has
// stopped, as far as Stop and Shutdown are concerned.
func TestRemoveFails(t *testing.T) {
	m, root := testManager(t, time.Second)
	id := start(t, m, "/bin/sleep", "1000")
	// A child cgroup, which holds no process, makes rmdir of the job's cgroup fail.
	child := root + "/" + string(id) + "/child"
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	stop(t, m, id)
	if st := status(t, m, id); st.State != Stopped {
		t.Errorf("got %+v, want stopped", st)
	}
	j, err := m.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Rmdir(child); err != nil {
		t.Fatal(err)
	}
	if err := m.cgroups.Remove(j.cgroup); err != nil {
		t.Fatalf("remove the job's cgroup: %v", err)
	}
}

// TestDescendants checks that a job ends with its main process, and that the end of a job
// leaves nothing of it running.
func TestDescendants(t *testing.T) {
	const killGrace = 500 * time.Millisecond
	m, _ := testManager(t, killGrace)

	for _, tc := range []struct {
		name  string
		child []string
	}{
		{"leftover handles SIGTERM", []string{"/bin/sleep", "1000"}},
		{"leftover ignores SIGTERM", helperArgv("ignore-term")},
	} {
		t.Run("main exits, "+tc.name, func(t *testing.T) {
			id := start(t, m, helperArgv("orphan", tc.child...)...)
			if out := readAll(t, m, id); string(out) != "ready\n" {
				t.Errorf("output %q, want ready", out)
			}
			if st := status(t, m, id); st.State != Exited || st.ExitCode != 0 {
				t.Errorf("got %+v, want exited 0", st)
			}
		})
	}

	// The output stays open until the cgroup is empty, so what a leftover writes in its
	// grace period is kept. The grace period is long enough that the kill never comes.
	t.Run("main exits, leftover writes later", func(t *testing.T) {
		m, _ := testManager(t, 5*time.Second)
		id := start(t, m, "/bin/sh", "-c", `trap "" TERM; (/bin/sleep 0.2; echo late) & echo ready`)
		if out := readAll(t, m, id); string(out) != "ready\nlate\n" {
			t.Errorf("output %q, want ready and late", out)
		}
		if st := status(t, m, id); st.State != Exited || st.ExitCode != 0 {
			t.Errorf("got %+v, want exited 0", st)
		}
	})
}

// TestDispatch checks what a job sees of its setup, and what it cannot do.
func TestDispatch(t *testing.T) {
	m, root := testManager(t, time.Second)
	other := start(t, m, "/bin/sleep", "1000")
	procs, err := os.ReadFile(root + "/" + string(other) + "/cgroup.procs")
	if err != nil {
		t.Fatal(err)
	}
	id := start(t, m, helperArgv("probe", strings.TrimSpace(string(procs)))...)
	got := string(readAll(t, m, id))
	uid := uidBase + 1
	want := fmt.Sprintf(`uid %d
gid %d
groups []
cwd /
env 0
session leader true
stdin is /dev/null true
cgroup %s/%s
open /dev/tty: no such device or address
raise cpu.max: permission denied
leave cgroup: permission denied
kill other job: operation not permitted
`, uid, uid, root, id)
	if got != want {
		t.Errorf("probe output:\n%s\nwant:\n%s", got, want)
	}
	if st := status(t, m, id); st.State != Exited || st.ExitCode != 0 {
		t.Errorf("got %+v, want exited 0", st)
	}
	if st := status(t, m, other); st.State != Running {
		t.Errorf("the other job: %+v, want running", st)
	}
}

// TestOutput checks that stdout and stderr reach every reader, from the start, byte for
// byte.
func TestOutput(t *testing.T) {
	m, _ := testManager(t, time.Second)
	id := start(t, m, helperArgv("bytes")...)
	want := append(testutil.Pattern(1<<20), testutil.Pattern(1<<20)...)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if got := readAll(t, m, id); !bytes.Equal(got, want) {
				t.Errorf("reader during the job: %d bytes, want %d, or wrong bytes", len(got), len(want))
			}
		})
	}
	wg.Wait()
	if got := readAll(t, m, id); !bytes.Equal(got, want) {
		t.Errorf("reader after the job: %d bytes, want %d, or wrong bytes", len(got), len(want))
	}
}
