//go:build linux

package job

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestStartInvalid(t *testing.T) {
	m, root := testManager(t, time.Second)
	unreachable := t.TempDir() + "/true" // in a directory only root may enter
	b, err := os.ReadFile("/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unreachable, b, 0o755); err != nil {
		t.Fatal(err)
	}
	// In a directory the job uid may enter, so that execve fails on the file itself.
	open := filepath.Dir(helperPath) + "/" + rand.Text()
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(open+"/text", []byte("not a binary\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(open+"/loop", open+"/loop"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(open) })
	// A good binary that the test holds open for writing, as a job writing it would.
	busy, err := os.OpenFile(open+"/busy", os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if _, err := busy.Write(b); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		owner string
		argv  []string
		errno syscall.Errno // from execve, or 0 if Start refuses before it runs anything
	}{
		{"no owner", "", []string{"/bin/true"}, 0},
		{"no argv", "alice", nil, 0},
		{"relative path", "alice", []string{"bin/true"}, 0},
		{"NUL in path", "alice", []string{"/bin/tr\x00ue"}, 0},
		{"NUL in argument", "alice", []string{"/bin/true", "a\x00b"}, 0},
		{"missing binary", "alice", []string{"/nonexistent/true"}, syscall.ENOENT},
		{"path through a file", "alice", []string{"/etc/passwd/true"}, syscall.ENOTDIR},
		{"symlink loop", "alice", []string{open + "/loop"}, syscall.ELOOP},
		{"name too long", "alice", []string{"/" + strings.Repeat("a", 256)}, syscall.ENAMETOOLONG},
		{"not executable by the job uid", "alice", []string{unreachable}, syscall.EACCES},
		{"not a binary", "alice", []string{open + "/text"}, syscall.ENOEXEC},
		{"binary open for writing", "alice", []string{open + "/busy"}, syscall.ETXTBSY},
		{"argument too long", "alice", []string{"/bin/true", strings.Repeat("a", 1<<17+1)}, syscall.E2BIG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := m.Start(context.Background(), tc.owner, tc.argv)
			if !errors.Is(err, ErrInvalid) || tc.errno != 0 && !errors.Is(err, tc.errno) {
				t.Fatalf("Start = %q, %v; want ErrInvalid, errno %v", id, err, tc.errno)
			}
			if left := children(t, root); len(left) > 0 {
				t.Errorf("failed Start left cgroups %v", left)
			}
		})
	}
	// The failures left the Manager working.
	id := start(t, m, "/bin/true")
	waitEnd(t, m, id)
	if st := status(t, m, id); st.State != Exited || st.ExitCode != 0 {
		t.Errorf("after failed Starts: %+v, want exited 0", st)
	}
}

func TestStartRefused(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, m *Manager) // nil if none
		ctx   context.Context
		want  error
	}{
		{"after Shutdown", func(t *testing.T, m *Manager) {
			if err := m.Shutdown(context.Background()); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
		}, context.Background(), ErrShutdown},
		{"no uids left", func(t *testing.T, m *Manager) {
			m.mu.Lock()
			m.uids = uidCount - 1
			m.mu.Unlock()
			waitEnd(t, m, start(t, m, "/bin/true"))
		}, context.Background(), ErrNoUIDs},
		{"no uids left, after failed Starts gave theirs back", func(t *testing.T, m *Manager) {
			// More failed Starts than uids, from as many goroutines as there are uids, so
			// that they take and give back uids at the same time. With these numbers a
			// Start that does either without the lock fails most runs with -race -cpu 8.
			// Measured on Linux 7.0 with 8 CPUs, in 20 runs: all 20 without the lock around
			// the give-back, and 14 to 16 without it around the take.
			const (
				left   = 4  // uids left in the range
				starts = 32 // failed Starts per goroutine
			)
			m.mu.Lock()
			m.uids = uidCount - left
			m.mu.Unlock()
			var wg sync.WaitGroup
			for range left {
				wg.Go(func() {
					for range starts {
						id, err := m.Start(context.Background(), "alice", []string{"/nonexistent/true"})
						if !errors.Is(err, ErrInvalid) {
							t.Errorf("Start of a missing binary = %q, %v; want ErrInvalid", id, err)

							return
						}
					}
				})
			}
			wg.Wait()
			// Each job that takes one of the uids left says which one it got.
			var got, want []string
			for i := range left {
				id := start(t, m, "/usr/bin/id", "-u")
				got = append(got, string(readAll(t, m, id)))
				want = append(want, fmt.Sprintf("%d\n", uidBase+uidCount-left+i))
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("the jobs after the failed Starts ran as uids %q, want %q", got, want)
			}
		}, context.Background(), ErrNoUIDs},
		{"cancelled ctx", nil, cancelled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, root := testManager(t, time.Second)
			if tc.setup != nil {
				tc.setup(t, m)
			}
			id, err := m.Start(tc.ctx, "alice", []string{"/bin/true"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Start = %q, %v; want %v", id, err, tc.want)
			}
			if left := children(t, root); len(left) > 0 {
				t.Errorf("refused Start left cgroups %v", left)
			}
		})
	}
}

func TestNotFound(t *testing.T) {
	m, _ := testManager(t, time.Second)
	const id = "../x"
	if err := m.Stop(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stop(%q) = %v, want ErrNotFound", id, err)
	}
	if _, err := m.Status(id); !errors.Is(err, ErrNotFound) {
		t.Errorf("Status(%q) = %v, want ErrNotFound", id, err)
	}
	if _, err := m.Output(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Errorf("Output(%q) = %v, want ErrNotFound", id, err)
	}
}

// TestShutdown checks that Shutdown stops every job and ends every output stream.
func TestShutdown(t *testing.T) {
	m, root := testManager(t, 500*time.Millisecond)
	sleeper := start(t, m, "/bin/sleep", "1000")
	ignorer := start(t, m, helperArgv("ignore-term")...)
	if s := readLine(t, m, ignorer); s != "ready" {
		t.Fatalf("first line %q, want ready", s)
	}
	exited := start(t, m, "/bin/true")
	waitEnd(t, m, exited)

	var wg sync.WaitGroup
	for _, id := range []string{sleeper, ignorer} {
		wg.Go(func() { readAll(t, m, id) })
	}
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	wg.Wait()
	for id, want := range map[string]State{sleeper: Stopped, ignorer: Killed, exited: Exited} {
		if st := status(t, m, id); st.State != want {
			t.Errorf("job %s: %+v, want state %d", id, st, want)
		}
	}
	if err := m.Shutdown(ctx); !errors.Is(err, ErrShutdown) {
		t.Errorf("second Shutdown: %v, want ErrShutdown", err)
	}
	if left := children(t, root); len(left) > 0 {
		t.Errorf("job cgroups left after Shutdown: %v", left)
	}
}

// TestShutdownTimeout ends Shutdown's wait during a job's grace period: Shutdown returns
// the ctx error, and the job is still killed when the grace period ends.
func TestShutdownTimeout(t *testing.T) {
	// Long enough that the job is still running when Shutdown checks ctx, under -race -cpu 1.
	m, _ := testManager(t, time.Second)
	id := start(t, m, helperArgv("ignore-term")...)
	if s := readLine(t, m, id); s != "ready" {
		t.Fatalf("first line %q, want ready", s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown with a cancelled ctx = %v, want context.Canceled", err)
	}
	// The waiter may find the cgroup empty and remove it, or find the root closed first
	// and leave it, for the test's cleanup to remove.
	waitEnd(t, m, id)
	if st := status(t, m, id); st.State != Killed {
		t.Errorf("got %+v, want killed", st)
	}
}

// TestShutdownCleanupErr checks that Shutdown reports a job whose waiter could not empty
// its cgroup. That takes a failed kill or a failed read of cgroup.events, which the test
// cannot cause, so it writes the waiter's report itself.
func TestShutdownCleanupErr(t *testing.T) {
	m, _ := testManager(t, time.Second)
	id := start(t, m, "/bin/true")
	waitEnd(t, m, id)
	j, err := m.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("cgroup not emptied")
	j.cleanupErr = failed
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, failed) || !strings.Contains(fmt.Sprint(err), string(id)) {
		t.Errorf("Shutdown = %v, want an error naming job %s and wrapping %v", err, id, failed)
	}
}

// TestStopCleanupErr checks that Stop reports a job whose waiter could not empty its cgroup.
// As in TestShutdownCleanupErr, the test writes the waiter's report itself; the waiter
// writes it only on failure, so it leaves this one alone.
func TestStopCleanupErr(t *testing.T) {
	m, _ := testManager(t, time.Second)
	id := start(t, m, "/bin/sleep", "1000")
	j, err := m.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("cgroup not emptied")
	j.cleanupErr = failed
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	err = m.Stop(ctx, id)
	if !errors.Is(err, failed) || !strings.Contains(fmt.Sprint(err), string(id)) {
		t.Errorf("Stop = %v, want an error naming job %s and wrapping %v", err, id, failed)
	}
	// So that the cleanup's Shutdown, which reports it too, passes.
	waitEnd(t, m, id)
	j.cleanupErr = nil
}

// TestStartDuringShutdown races Starts against Shutdown: every Start either returns a job
// that Shutdown stops, or ErrShutdown, and nothing is left. A starter spends most of its
// time spawning, so Shutdown usually begins during a spawn, the case Start's second
// closing check handles. Measured on Linux 7.0 with 8 CPUs, in 30 runs each: at -cpu 1 all
// 4 starters ended at that check in every run; at -cpu 8, all 4 in 23 runs and 3 of them in
// the other 7 (counted as the uids taken minus the IDs returned; no spawn fails here, so
// no uid is given back).
func TestStartDuringShutdown(t *testing.T) {
	m, root := testManager(t, 500*time.Millisecond)
	const starters = 4
	ids := make([][]string, starters)
	started := make(chan struct{}, starters)
	var wg sync.WaitGroup
	for i := range starters {
		wg.Go(func() {
			// Reports on its first job, or on its way out if it gets none.
			defer func() {
				if len(ids[i]) == 0 {
					started <- struct{}{}
				}
			}()
			for {
				id, err := m.Start(context.Background(), "alice", []string{"/bin/sleep", "1000"})
				if err != nil {
					if !errors.Is(err, ErrShutdown) {
						t.Errorf("Start: %v, want ErrShutdown", err)
					}

					return
				}
				if len(ids[i]) == 0 {
					started <- struct{}{}
				}
				ids[i] = append(ids[i], id)
			}
		})
	}
	for range starters {
		<-started
	}
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	wg.Wait()
	for _, id := range slices.Concat(ids...) {
		if st := status(t, m, id); st.State != Stopped {
			t.Errorf("job %s: %+v, want stopped", id, st)
		}
	}
	if left := children(t, root); len(left) > 0 {
		t.Errorf("job cgroups left after Shutdown: %v", left)
	}
}
