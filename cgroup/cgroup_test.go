//go:build linux

package cgroup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/levb/job-worker/testutil"
)

// hangGuard bounds every wait in these tests, so that a hang fails the test with a message.
// No test relies on it for timing.
const hangGuard = 20 * time.Second

// helperEnv, when set, makes the test binary run as the helper it names instead of the
// tests; see init.
const helperEnv = "JOBWORKER_CGROUP_HELPER"

// forks is how many children the forker starts before it reports ready the second time.
// With that many, one sweep by Signal takes long enough that the forker starts new
// children during it, the race that Kill's freeze exists for.
const forks = 1000

func init() {
	switch os.Getenv(helperEnv) {
	case "":
		return
	case "leader":
		exitLeader(false)
	case "forker":
		exitLeader(true)
	case "tree":
		tree()
	case "tracer":
		tracer()
	case "vfork":
		vfork()
	}
	os.Exit(2)
}

// exitLeader exits the process's main thread while another thread keeps running:
// cgroup.kill does not kill a process in that state. Once the main thread is gone, it
// prints "ready". Then, with fork set (the forker role), it starts /bin/sleep children
// forever and prints "ready" again after the first forks of them. Otherwise (the leader
// role) it echoes stdin to stdout, so that the test can see it is alive.
func exitLeader(fork bool) {
	runtime.LockOSThread() // init runs on the main thread; keep it there
	// After set_tid_address below, the kernel zeroes tid and wakes futex waiters on it
	// when the main thread exits, as it does for pthread_join. The goroutine waits for
	// that.
	tid := new(uint32)
	*tid = 1
	go func() {
		for v := atomic.LoadUint32(tid); v != 0; v = atomic.LoadUint32(tid) {
			syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(tid)), 0 /* FUTEX_WAIT */, uintptr(v), 0, 0, 0)
		}
		os.Stdout.WriteString("ready\n")
		if fork {
			for n := 0; ; {
				if _, err := syscall.ForkExec("/bin/sleep", []string{"sleep", "1000"}, &syscall.ProcAttr{}); err != nil {
					continue
				}
				if n++; n == forks {
					os.Stdout.WriteString("ready\n")
				}
			}
		}
		var b [1]byte
		for {
			if _, err := os.Stdin.Read(b[:]); err != nil {
				os.Exit(1)
			}
			os.Stdout.Write(b[:])
		}
	}()
	syscall.RawSyscall(syscall.SYS_SET_TID_ADDRESS, uintptr(unsafe.Pointer(tid)), 0, 0)
	// Syscall, not RawSyscall: the runtime must see this thread enter a system call, so
	// that it hands the thread's scheduler slot (its P) to another thread. Otherwise the
	// next garbage collection waits forever for a thread that never returns.
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

// tree starts a /bin/sleep in a new session, prints its pid, and becomes /bin/sleep.
func tree() {
	pid, err := syscall.ForkExec("/bin/sleep", []string{"sleep", "1000"},
		&syscall.ProcAttr{Sys: &syscall.SysProcAttr{Setsid: true}})
	if err != nil {
		os.Exit(1)
	}
	fmt.Println(pid)
	syscall.Exec("/bin/sleep", []string{"sleep", "1000"}, nil)
	os.Exit(1)
}

// tracer starts /bin/sleep under ptrace, so that the child stops at its exec, and waits for
// that stop. Then it prints the child's pid and execs /bin/sleep itself, which never
// resumes the child. All of it runs on one locked thread, since ptrace ties the child to
// the thread that started it.
func tracer() {
	runtime.LockOSThread()
	pid, err := syscall.ForkExec("/bin/sleep", []string{"sleep", "1000"},
		&syscall.ProcAttr{Sys: &syscall.SysProcAttr{Ptrace: true}})
	if err != nil {
		os.Exit(1)
	}
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, 0, nil); err != nil || !ws.Stopped() {
		os.Exit(1)
	}
	fmt.Println(pid)
	syscall.Exec("/bin/sleep", []string{"sleep", "1000"}, nil)
	os.Exit(1)
}

// vfork clones a child with CLONE_VFORK, which blocks the calling thread until the child
// execs or exits; the child does neither. The child prints "ready" and blocks for good. It
// makes raw system calls only: it is a one-thread copy of a multithreaded Go process, in
// which the runtime cannot run safely.
func vfork() {
	runtime.LockOSThread()
	msg := []byte("ready\n")
	pid, _, errno := syscall.RawSyscall6(syscall.SYS_CLONE, syscall.CLONE_VFORK|uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if errno != 0 {
		os.Exit(1)
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_WRITE, 1, uintptr(unsafe.Pointer(&msg[0])), uintptr(len(msg)))
		for {
			syscall.RawSyscall6(syscall.SYS_PPOLL, 0, 0, 0, 0, 0, 0)
		}
	}
	os.Exit(1)
}

// waitParked waits until exactly n goroutines are blocked in a select inside (*Group).Wait.
// A goroutine woken by a close shows as runnable until it parks again.
func waitParked(t *testing.T, n int) {
	t.Helper()
	buf := make([]byte, 1<<20)
	testutil.WaitFor(t, fmt.Sprintf("%d goroutines parked in (*Group).Wait", n), func() bool {
		parked := 0
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, "[select") && strings.Contains(g, "cgroup.(*Group).Wait(") {
				parked++
			}
		}

		return parked == n
	})
}

// state returns the scheduler state of thread tid of process pid, from /proc: 'S'
// (sleeping), 'T' (stopped), 't' (stopped by a tracer), 'D' (uninterruptible), 'Z'
// (zombie), and so on, or 0 if it is gone.
func state(pid, tid int) byte {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/stat", pid, tid))
	i := bytes.LastIndexByte(b, ')')
	if err != nil || i < 0 || i+2 >= len(b) {
		return 0
	}

	return b[i+2]
}

// waitState waits until thread tid of process pid is in state s.
func waitState(t *testing.T, pid, tid int, s byte) {
	t.Helper()
	testutil.WaitFor(t, fmt.Sprintf("pid %d thread %d in state %c", pid, tid, s), func() bool { return state(pid, tid) == s })
}

// testRootPath skips the test unless it runs as root on cgroup v2 with the controllers
// Setup needs, and returns a fresh root path that is purged and removed at cleanup.
func testRootPath(tb testing.TB) string {
	tb.Helper()
	testutil.NeedCgroupV2(tb)
	path := mount + "/jobworker-test-" + rand.Text()[:10]
	tb.Cleanup(func() { testutil.Purge(tb, path) })

	return path
}

// newRoot is Setup on a fresh test root, closed at cleanup.
func newRoot(tb testing.TB) *Root {
	tb.Helper()
	r, _, err := Setup(testRootPath(tb))
	if err != nil {
		tb.Fatalf("Setup: %v", err)
	}
	tb.Cleanup(func() { r.Close() })

	return r
}

// newGroupT is Create with a random name.
func newGroupT(tb testing.TB, r *Root) *Group {
	tb.Helper()
	g, err := r.Create(rand.Text())
	if err != nil {
		tb.Fatalf("Create: %v", err)
	}

	return g
}

// proc is a process started in a cgroup, killed and reaped at cleanup.
type proc struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func (p *proc) pid() int { return p.cmd.Process.Pid }

// start starts argv in the cgroup at fd, in a new session; a role in place of argv
// re-executes the test binary as that helper.
func start(tb testing.TB, fd int, role string, argv ...string) *proc {
	tb.Helper()
	if role != "" {
		exe, err := os.Executable()
		if err != nil {
			tb.Fatal(err)
		}
		argv = []string{exe}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{helperEnv + "=" + role}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, UseCgroupFD: true, CgroupFD: fd}
	in, err := cmd.StdinPipe()
	if err != nil {
		tb.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		tb.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		tb.Fatalf("start %s: %v", argv[0], err)
	}
	tb.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	out.(*os.File).SetReadDeadline(time.Now().Add(hangGuard))

	return &proc{cmd: cmd, in: in, out: bufio.NewReader(out)}
}

// line reads one line of the process's output.
func (p *proc) line(t *testing.T) string {
	t.Helper()
	s, err := p.out.ReadString('\n')
	if err != nil {
		t.Fatalf("pid %d: read output: %v", p.pid(), err)
	}

	return strings.TrimSuffix(s, "\n")
}

// wantSignaled reaps the process and checks that sig ended it. Past the hang guard it kills
// the process and fails.
func (p *proc) wantSignaled(t *testing.T, sig syscall.Signal) {
	t.Helper()
	var fired atomic.Bool
	guard := time.AfterFunc(hangGuard, func() {
		fired.Store(true)
		p.cmd.Process.Kill()
	})
	p.cmd.Wait()
	guard.Stop()
	if fired.Load() {
		t.Errorf("pid %d: still running at the hang guard", p.pid())

		return
	}
	ws := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ws.Signaled() || ws.Signal() != sig {
		t.Errorf("pid %d: got %v, want killed by %v", p.pid(), p.cmd.ProcessState, sig)
	}
}

// wait is Wait under the hang guard.
func wait(t *testing.T, g *Group) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	if err := g.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

func readText(tb testing.TB, path string) string {
	tb.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		tb.Fatal(err)
	}

	return string(b)
}

// unthrottle lifts cpu.max from g. With half a CPU shared by a thousand processes, the
// forker is so slow that one sweep outruns it, and the race it exists to cause does not
// happen.
func unthrottle(t *testing.T, g *Group) {
	t.Helper()
	if err := write(g.path+"/cpu.max", "max"); err != nil {
		t.Fatal(err)
	}
}

// watches returns the number of inotify watches r holds, from the kernel's view.
func watches(t *testing.T, r *Root) int {
	t.Helper()
	var n int
	if err := r.rc.Control(func(fd uintptr) {
		n = strings.Count(readText(t, fmt.Sprintf("/proc/self/fdinfo/%d", fd)), "inotify wd:")
	}); err != nil {
		t.Fatal(err)
	}

	return n
}

func TestCheckRoot(t *testing.T) {
	tests := []struct {
		path string
		ok   bool
	}{
		{mount + "/jobworker", true},
		{mount + "/jobworker-test-X", true},
		{"", false},
		{"jobworker", false},
		{"/tmp/jobworker", false},
		{mount, false},
		{mount + "/", false},
		{mount + "/system.slice", false},
		{mount + "/jobworker/", false},
		{mount + "/jobworker/x", false},
		{mount + "/x/jobworker", false},
		{mount + "/../jobworker", false},
		{mount + "/./jobworker", false},
	}
	for _, tt := range tests {
		t.Run(strconv.Quote(tt.path), func(t *testing.T) {
			if err := checkRoot(tt.path); (err == nil) != tt.ok {
				t.Errorf("checkRoot(%q): got %v, want ok %v", tt.path, err, tt.ok)
			}
		})
	}
}

// TestCheckHostRoot checks that a mount whose root has a cgroup.events file is refused: the
// host's root cgroup has none, and the root of a cgroup namespace, as in a container, does.
// A mount that cannot be checked is refused too.
func TestCheckHostRoot(t *testing.T) {
	host, nested := t.TempDir(), t.TempDir()
	if err := os.WriteFile(nested+"/cgroup.events", []byte("populated 1\nfrozen 0\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	file := nested + "/cgroup.events"
	tests := []struct {
		name  string
		mount string
		want  string // in the error, or "" if the mount passes
	}{
		{"no cgroup.events", host, ""},
		{"cgroup.events", nested, nested + " is not the host's root cgroup"},
		{"not a directory", file, file + "/cgroup.events: " + syscall.ENOTDIR.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkHostRoot(tt.mount)
			if tt.want == "" {
				if err != nil {
					t.Errorf("checkHostRoot(%q): got %v, want nil", tt.mount, err)
				}

				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("checkHostRoot(%q): got %v, want an error that holds %q", tt.mount, err, tt.want)
			}
		})
	}
}

// TestReadFile checks the contract signal relies on: readFile returns bare errnos, so that
// signal can compare its error with ENOENT to see that a process is gone.
func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/f", []byte("0::/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		path string
		want string
		err  error
	}{
		{"file", dir + "/f", "0::/x\n", nil},
		{"missing", dir + "/missing", "", syscall.ENOENT},
		{"directory", dir, "", syscall.EISDIR},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf [64]byte
			n, err := readFile(tt.path, buf[:])
			if err != tt.err || string(buf[:n]) != tt.want {
				t.Errorf("readFile(%q): got %q, %v; want %q, %v", tt.path, buf[:n], err, tt.want, tt.err)
			}
		})
	}
}

func TestSetup(t *testing.T) {
	testutil.CheckNoLeaks(t)
	path := testRootPath(t)
	r, skipped, err := Setup(path)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	if got := readText(t, path+"/cgroup.subtree_control"); got != "cpu io memory\n" {
		t.Errorf("subtree_control: got %q, want %q", got, "cpu io memory\n")
	}
	disks, err := filepath.Glob("/sys/block/*/dev")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.disks)+len(skipped) != len(disks) {
		t.Errorf("disks: %d limited, %d skipped (%v); want %d in all", len(r.disks), len(skipped), skipped, len(disks))
	}
}

// TestClose checks that Close removes the root cgroup once it is empty, and leaves it,
// with a job cgroup still in it, for the next Setup to name.
func TestClose(t *testing.T) {
	testutil.CheckNoLeaks(t)
	for _, tt := range []struct {
		name      string
		leftover  bool
		wantExist bool
	}{
		{"empty", false, false},
		{"job cgroup left", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := testRootPath(t)
			r, _, err := Setup(path)
			if err != nil {
				t.Fatalf("Setup: %v", err)
			}
			if tt.leftover {
				newGroupT(t, r)
			}
			if err := r.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			_, err = os.Stat(path)
			if exists := err == nil; exists != tt.wantExist {
				t.Errorf("after Close: root exists %v (%v), want %v", exists, err, tt.wantExist)
			}
		})
	}
}

func TestSetupLeftovers(t *testing.T) {
	testutil.CheckNoLeaks(t)
	path := testRootPath(t)
	if err := os.MkdirAll(path+"/EMPTY", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+"/SLEEP", 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path + "/SLEEP")
	if err != nil {
		t.Fatal(err)
	}
	start(t, int(f.Fd()), "", "/bin/sleep", "1000") // killed and reaped at cleanup
	f.Close()
	r, _, err := Setup(path)
	if err == nil {
		r.Close()
		t.Fatal("Setup: got nil, want an error naming the leftovers")
	}
	if !strings.Contains(err.Error(), "EMPTY, SLEEP") {
		t.Errorf("Setup: got %v, want it to name EMPTY and SLEEP", err)
	}
	// The root was there before Setup, so it is not Setup's to remove. A try would fail,
	// since the root has children, and show in the error.
	if strings.Contains(err.Error(), "rmdir") {
		t.Errorf("Setup: got %v, want no try to remove the root", err)
	}
	if got := readText(t, path+"/SLEEP/cgroup.events"); !strings.Contains(got, "populated 1\n") {
		t.Errorf("leftover: got %q, want it untouched and populated", got)
	}
}

func TestSetupRootIOMax(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	disk := r.disks[0]
	gone := "4095:1048575"
	block := t.TempDir()
	for name, dev := range map[string]string{"real": disk, "gone": gone} {
		if err := os.Mkdir(block+"/"+name, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(block+"/"+name+"/dev", []byte(dev+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	limitable, rejected, err := setupRootIOMax(r.path, block)
	if err != nil || !slices.Equal(limitable, []string{disk}) || !slices.Equal(rejected, []string{gone}) {
		t.Errorf("setupRootIOMax: got %q, %q, %v; want [%s], [%s], nil", limitable, rejected, err, disk, gone)
	}
}

func TestCreate(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	existing := newGroupT(t, r)
	if err := write(existing.path+"/cpu.max", "max"); err != nil {
		t.Fatal(err)
	}
	broken := newRoot(t)
	broken.disks = append(slices.Clone(broken.disks), "bogus")
	tests := []struct {
		name string
		r    *Root
		arg  string
		want error // nil: any error
	}{
		{"empty", r, "", nil},
		{"dot", r, ".", nil},
		{"dot dot", r, "..", nil},
		{"slash", r, "a/b", nil},
		{"leading slash", r, "/a", nil},
		{"newline", r, "a\nb", nil},
		{"existing", r, filepath.Base(existing.path), fs.ErrExist},
		{"limit write fails", broken, rand.Text(), syscall.EINVAL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := os.ReadDir(tt.r.path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tt.r.Create(tt.arg); err == nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("Create(%q): got %v, want an error wrapping %v", tt.arg, err, tt.want)
			}
			after, err := os.ReadDir(tt.r.path)
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != len(before) {
				t.Errorf("Create(%q) left %d entries in %s, had %d", tt.arg, len(after), tt.r.path, len(before))
			}
			tt.r.mu.Lock()
			n := len(tt.r.groups)
			tt.r.mu.Unlock()
			if want := map[*Root]int{r: 1, broken: 0}[tt.r]; n != want || watches(t, tt.r) != want {
				t.Errorf("Create(%q): %d groups, %d watches; want %d", tt.arg, n, watches(t, tt.r), want)
			}
		})
	}
	if got := readText(t, existing.path+"/cpu.max"); got != "max 100000\n" {
		t.Errorf("existing cgroup's cpu.max: got %q, want it untouched", got)
	}
}

func TestCreateDiskGone(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	r.disks = append(slices.Clone(r.disks), "4095:1048575")
	g, err := r.Create(rand.Text())
	if err != nil {
		t.Fatalf("Create with a disk gone since Setup: %v", err)
	}
	if err := r.Remove(g); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

func TestLimits(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	g := newGroupT(t, r)
	var ioMax []string
	for _, d := range r.disks {
		ioMax = append(ioMax, d+" rbps=52428800 wbps=52428800 riops=max wiops=max")
	}
	tests := []struct {
		file string
		want []string
	}{
		{"cpu.max", []string{"50000 100000"}},
		{"memory.max", []string{"536870912"}},
		{"memory.swap.max", []string{"0"}},
		{"memory.oom.group", []string{"1"}},
		{"io.max", ioMax},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			got := strings.FieldsFunc(readText(t, g.path+"/"+tt.file), func(r rune) bool { return r == '\n' })
			want := slices.Clone(tt.want)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}

	t.Run("process in cgroup", func(t *testing.T) {
		p := start(t, g.FD(), "", "/bin/sleep", "1000")
		if got := readText(t, fmt.Sprintf("/proc/%d/cgroup", p.pid())); got != string(g.member) {
			t.Errorf("/proc/%d/cgroup: got %q, want %q", p.pid(), got, g.member)
		}
		if got := readText(t, g.path+"/cgroup.procs"); got != strconv.Itoa(p.pid())+"\n" {
			t.Errorf("cgroup.procs: got %q, want only pid %d", got, p.pid())
		}
	})
}

func TestSignal(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)

	t.Run("every process, nothing outside", func(t *testing.T) {
		g, out := newGroupT(t, r), newGroupT(t, r)
		outside := start(t, out.FD(), "", "/bin/sleep", "1000")
		sleeps := []*proc{start(t, g.FD(), "", "/bin/sleep", "1000"), start(t, g.FD(), "", "/bin/sleep", "1000")}
		tr := start(t, g.FD(), "tree")
		grandchild, err := strconv.Atoi(tr.line(t))
		if err != nil {
			t.Fatal(err)
		}
		if sid, err := unix.Getsid(grandchild); err != nil || sid != grandchild {
			t.Fatalf("grandchild %d: session %d, %v; want its own", grandchild, sid, err)
		}
		if err := g.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("Signal: %v", err)
		}
		// The cgroup empties only if SIGTERM reached the grandchild too.
		wait(t, g)
		for _, p := range append(sleeps, tr) {
			p.wantSignaled(t, syscall.SIGTERM)
		}
		outside.cmd.Process.Kill()
		outside.wantSignaled(t, syscall.SIGKILL)
	})

	t.Run("pid that left is skipped", func(t *testing.T) {
		g, other := newGroupT(t, r), newGroupT(t, r)
		p := start(t, g.FD(), "", "/bin/sleep", "1000")
		if err := write(other.path+"/cgroup.procs", strconv.Itoa(p.pid())); err != nil {
			t.Fatal(err)
		}
		if err := g.signal(p.pid(), syscall.SIGTERM, make([]byte, len(g.member)+1)); err != nil {
			t.Fatalf("signal: %v", err)
		}
		p.cmd.Process.Kill()
		p.wantSignaled(t, syscall.SIGKILL)
	})

	// The kernel hands out pids in turn, so the reaped pid is not reused this soon.
	t.Run("pid that exited is skipped", func(t *testing.T) {
		g := newGroupT(t, r)
		cmd := exec.Command("/bin/true")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		if err := g.signal(cmd.Process.Pid, 0, make([]byte, len(g.member)+1)); err != nil {
			t.Fatalf("signal: %v", err)
		}
	})

	// Membership is the whole line: a cgroup whose name extends another's is not in it.
	t.Run("pid in a cgroup with a longer name is skipped", func(t *testing.T) {
		name := rand.Text()
		g, err := r.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		longer, err := r.Create(name + "B")
		if err != nil {
			t.Fatal(err)
		}
		p := start(t, longer.FD(), "", "/bin/sleep", "1000")
		if err := g.signal(p.pid(), syscall.SIGTERM, make([]byte, len(g.member)+1)); err != nil {
			t.Fatalf("signal: %v", err)
		}
		p.cmd.Process.Kill()
		p.wantSignaled(t, syscall.SIGKILL)
	})
}

func TestKill(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	forker := func(t *testing.T, g *Group) []*proc {
		p := start(t, g.FD(), "forker")
		p.line(t)
		p.line(t)

		return []*proc{p}
	}
	tests := []struct {
		name  string
		start func(t *testing.T, g *Group) []*proc
	}{
		{"setsid grandchild", func(t *testing.T, g *Group) []*proc {
			p := start(t, g.FD(), "tree")
			p.line(t)

			return []*proc{p}
		}},
		{"stopped tree", func(t *testing.T, g *Group) []*proc {
			p := start(t, g.FD(), "tree")
			grandchild, err := strconv.Atoi(p.line(t))
			if err != nil {
				t.Fatal(err)
			}
			for _, pid := range []int{p.pid(), grandchild} {
				syscall.Kill(pid, syscall.SIGSTOP)
				waitState(t, pid, pid, 'T')
			}

			return []*proc{p}
		}},
		{"tracer and its ptrace-stopped tracee", func(t *testing.T, g *Group) []*proc {
			p := start(t, g.FD(), "tracer")
			tracee, err := strconv.Atoi(p.line(t))
			if err != nil {
				t.Fatal(err)
			}
			waitState(t, tracee, tracee, 't')

			return []*proc{p}
		}},
		{"parent blocked in vfork", func(t *testing.T, g *Group) []*proc {
			p := start(t, g.FD(), "vfork")
			p.line(t)
			waitState(t, p.pid(), p.pid(), 'D')

			return []*proc{p}
		}},
		{"exited leader", func(t *testing.T, g *Group) []*proc {
			p := start(t, g.FD(), "leader")
			p.line(t)

			return []*proc{p}
		}},
		{"exited leader forking", func(t *testing.T, g *Group) []*proc {
			unthrottle(t, g)

			return forker(t, g)
		}},
		{"exited leader forking, throttled", forker},
		{"exited leader forking, stopped", func(t *testing.T, g *Group) []*proc {
			unthrottle(t, g)
			ps := forker(t, g)
			pid := ps[0].pid()
			syscall.Kill(pid, syscall.SIGSTOP)
			testutil.WaitFor(t, "every live thread of the forker stopped", func() bool {
				tasks, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
				live := 0
				for _, task := range tasks {
					tid, _ := strconv.Atoi(task.Name())
					switch state(pid, tid) {
					case 'T':
						live++
					case 'Z', 0:
					default:
						return false
					}
				}

				return live > 0
			})

			return ps
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGroupT(t, r)
			ps := tt.start(t, g)
			if err := r.Remove(g); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Remove while populated: got %v, want EBUSY", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
			defer cancel()
			t0 := time.Now()
			if err := g.Kill(); err != nil {
				t.Fatalf("Kill: %v", err)
			}
			if err := g.Wait(ctx); err != nil {
				t.Fatalf("Wait after %v: %v", time.Since(t0), err)
			}
			for _, p := range ps {
				p.wantSignaled(t, syscall.SIGKILL)
			}
			if err := r.Remove(g); err != nil {
				t.Errorf("Remove: %v", err)
			}
		})
	}
}

// TestKillRaces checks that this kernel has the two cases Kill handles beyond cgroup.kill:
// an exited leader, which cgroup.kill skips, and children forked faster than one sweep
// can signal them. If a case does not happen, TestKill proves less for it, and this test
// says so by skipping.
func TestKillRaces(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)

	t.Run("cgroup.kill skips an exited leader", func(t *testing.T) {
		g := newGroupT(t, r)
		p := start(t, g.FD(), "leader")
		p.line(t)
		if err := write(g.path+"/cgroup.kill", "1"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(p.in, "x"); err != nil {
			t.Skipf("cgroup.kill killed the exited leader on this kernel (write: %v)", err)
		}
		if b, err := p.out.ReadByte(); err != nil || b != 'x' {
			t.Skipf("cgroup.kill killed the exited leader on this kernel (read %q, %v)", b, err)
		}
	})

	t.Run("one sweep misses children of an exited leader", func(t *testing.T) {
		g := newGroupT(t, r)
		unthrottle(t, g)
		p := start(t, g.FD(), "forker")
		p.line(t)
		p.line(t)
		if err := write(g.path+"/cgroup.kill", "1"); err != nil {
			t.Fatal(err)
		}
		if err := g.Signal(syscall.SIGKILL); err != nil {
			t.Fatalf("Signal: %v", err)
		}
		p.wantSignaled(t, syscall.SIGKILL)
		// Once frozen, whatever is left is alive and not dying: a process with SIGKILL
		// pending exits instead of freezing.
		if err := write(g.path+"/cgroup.freeze", "1"); err != nil {
			t.Fatal(err)
		}
		testutil.WaitFor(t, "frozen 1", func() bool {
			return strings.Contains(readText(t, g.path+"/cgroup.events"), "frozen 1\n")
		})
		left := strings.Fields(readText(t, g.path+"/cgroup.procs"))
		if len(left) == 0 {
			t.Skipf("cgroup.kill and one sweep left nothing with %d CPUs; the race did not happen", runtime.NumCPU())
		}
		t.Logf("cgroup.kill and one sweep left %d processes", len(left))
	})
}

func TestWait(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	freeze := func(t *testing.T, g *Group) {
		if err := write(g.path+"/cgroup.freeze", "1"); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		run  func(t *testing.T, ctx context.Context, g *Group) error // returns what Wait returned
		want error
	}{
		{"empty", func(t *testing.T, ctx context.Context, g *Group) error {
			return g.Wait(ctx)
		}, nil},
		{"last process exits", func(t *testing.T, ctx context.Context, g *Group) error {
			p := start(t, g.FD(), "", "/bin/cat")
			p.in.Close()

			return g.Wait(ctx)
		}, nil},
		{"frozen", func(t *testing.T, ctx context.Context, g *Group) error {
			sleep := start(t, g.FD(), "", "/bin/sleep", "1000")
			freeze(t, g)
			if err := g.Wait(ctx); err != nil {
				return err
			}
			sleep.wantSignaled(t, syscall.SIGKILL)

			return nil
		}, nil},
		{"two waiters woken without an event", func(t *testing.T, ctx context.Context, g *Group) error {
			sleep := start(t, g.FD(), "", "/bin/sleep", "1000")
			done := make(chan error, 2)
			for range 2 {
				go func() { done <- g.Wait(ctx) }()
			}
			waitParked(t, 2)
			r.wakeAll()
			waitParked(t, 2)
			if err := g.Kill(); err != nil {
				return err
			}
			first, second := <-done, <-done
			sleep.wantSignaled(t, syscall.SIGKILL)
			if first != nil {
				return first
			}

			return second
		}, nil},
		{"ctx canceled", func(t *testing.T, ctx context.Context, g *Group) error {
			start(t, g.FD(), "", "/bin/sleep", "1000")
			ctx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- g.Wait(ctx) }()
			waitParked(t, 1)
			cancel()
			select {
			case err := <-done:
				return err
			case <-time.After(5 * time.Second):
				t.Fatal("still blocked 5s after cancel")

				return nil
			}
		}, context.Canceled},
		{"root closed", func(t *testing.T, ctx context.Context, _ *Group) error {
			r := newRoot(t)
			g := newGroupT(t, r)
			start(t, g.FD(), "", "/bin/sleep", "1000")
			done := make(chan error, 1)
			go func() { done <- g.Wait(ctx) }()
			waitParked(t, 1)
			r.Close()

			return <-done
		}, os.ErrClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGroupT(t, r)
			ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
			defer cancel()
			if err := tt.run(t, ctx, g); !errors.Is(err, tt.want) {
				t.Fatalf("Wait: got %v, want %v", err, tt.want)
			}
		})
	}
}

// TestWaitSweepFails checks that Wait returns the error when its Kill of a frozen cgroup
// fails, since no event would come to retry it. The test leaves the process one free
// descriptor. The sweep's pidfd_open (which opens a file descriptor for a process) for the
// exited leader takes it; cgroup.kill skips that leader, so it is still there to sweep.
// The read of /proc/<pid>/cgroup then fails with EMFILE.
func TestWaitSweepFails(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	g := newGroupT(t, r)
	p := start(t, g.FD(), "leader")
	p.line(t)
	if err := write(g.path+"/cgroup.freeze", "1"); err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, "frozen 1", func() bool {
		return strings.Contains(readText(t, g.path+"/cgroup.events"), "frozen 1\n")
	})
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	err := func() error {
		fd, err := syscall.Open("/dev/null", syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		syscall.Close(fd)
		var old syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
			return err
		}
		lim := old
		lim.Cur = uint64(fd) + 1
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
			return err
		}
		defer syscall.Setrlimit(syscall.RLIMIT_NOFILE, &old)

		return g.Wait(ctx)
	}()
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("Wait with one descriptor free: got %v, want EMFILE", err)
	}
	if err := g.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	wait(t, g)
	p.wantSignaled(t, syscall.SIGKILL)
}

// TestRemoveRaces runs each call against a Remove of a cgroup whose last process is
// exiting. A read or write through a file opened before the removal fails with ENODEV;
// each call must return nil, since a removed cgroup is empty.
func TestRemoveRaces(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	const rounds = 200
	tests := []struct {
		name string
		call func(*Group, context.Context) error
	}{
		{"Wait", (*Group).Wait},
		{"Kill", func(g *Group, _ context.Context) error { return g.Kill() }},
		{"Signal", func(g *Group, _ context.Context) error { return g.Signal(syscall.SIGKILL) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
			defer cancel()
			for range rounds {
				g := newGroupT(t, r)
				p := start(t, g.FD(), "", "/bin/cat")
				done := make(chan error, 1)
				go func() { done <- tt.call(g, ctx) }()
				p.in.Close()
				for {
					err := r.Remove(g)
					if err == nil {
						break
					}
					if !errors.Is(err, syscall.EBUSY) || ctx.Err() != nil {
						t.Fatalf("Remove: %v", err)
					}
					runtime.Gosched()
				}
				p.cmd.Wait()
				if err := <-done; err != nil {
					t.Fatalf("%s racing Remove: %v", tt.name, err)
				}
			}
		})
	}
}

func TestRemoved(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	g := newGroupT(t, r)
	if err := r.Remove(g); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	tests := []struct {
		name string
		call func() error
		want error
	}{
		{"Kill", g.Kill, nil},
		{"Signal", func() error { return g.Signal(syscall.SIGTERM) }, nil},
		{"Wait", func() error { return g.Wait(context.Background()) }, nil},
		{"Remove", func() error { return r.Remove(g) }, fs.ErrNotExist},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if !errors.Is(err, tt.want) {
				t.Fatalf("%s on a removed cgroup: got %v, want %v", tt.name, err, tt.want)
			}
			if err != nil && !strings.Contains(err.Error(), g.path) {
				t.Errorf("%s on a removed cgroup: error %q does not name %s", tt.name, err, g.path)
			}
		})
	}
}

func TestConcurrent(t *testing.T) {
	testutil.CheckNoLeaks(t)
	r := newRoot(t)
	const n = 200
	groups := make([]*Group, n)
	for i := range groups {
		groups[i] = newGroupT(t, r)
		start(t, groups[i].FD(), "", "/bin/sleep", "1000")
	}
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	errs := make(chan error, n)
	for _, g := range groups {
		go func() {
			if err := g.Kill(); err != nil {
				errs <- err

				return
			}
			if err := g.Wait(ctx); err != nil {
				errs <- err

				return
			}
			errs <- r.Remove(g)
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	r.mu.Lock()
	left := len(r.groups)
	r.mu.Unlock()
	if left != 0 {
		t.Errorf("groups after Remove: got %d, want 0", left)
	}
	if got := watches(t, r); got != 0 {
		t.Errorf("inotify watches after Remove: got %d, want 0", got)
	}
}

// BenchmarkSignal times a Signal(0) sweep (signal 0 checks a process but sends nothing) of
// a group of 10 processes and of a group of 100, one of each per op. It reports the cost of
// each extra pid, in ns and allocations: the difference between the two sweeps divided by
// 90.
func BenchmarkSignal(b *testing.B) {
	sizes := [2]int{10, 100}
	r := newRoot(b)
	var gs [2]*Group
	var allocs [2]float64
	for i, n := range sizes {
		gs[i] = newGroupT(b, r)
		for range n {
			start(b, gs[i].FD(), "", "/bin/sleep", "1000")
		}
		allocs[i] = testing.AllocsPerRun(10, func() { gs[i].Signal(0) })
	}
	b.ReportAllocs()
	var ns [2]time.Duration
	for b.Loop() {
		for i, g := range gs {
			t0 := time.Now()
			if err := g.Signal(0); err != nil {
				b.Fatal(err)
			}
			ns[i] += time.Since(t0)
		}
	}
	d := float64(sizes[1] - sizes[0])
	b.ReportMetric(float64(ns[1]-ns[0])/float64(b.N)/d, "ns/pid")
	b.ReportMetric((allocs[1]-allocs[0])/d, "allocs/pid")
}
