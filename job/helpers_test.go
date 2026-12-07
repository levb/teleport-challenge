//go:build linux

package job

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/levb/job-worker/cgroup"
	"github.com/levb/job-worker/testutil"
)

// hangGuard bounds every wait in these tests, so that a hang fails the test with a message.
// No test relies on it for timing.
const hangGuard = 20 * time.Second

// helperArg, as the first argument of the test binary, makes it run the helper named by
// the second; see TestMain. Jobs run with an empty environment, so it cannot be an
// environment variable.
const helperArg = "jobworker-job-helper"

// helperPath is a copy of the test binary that job uids can execute; the go command
// builds it in a directory only its own user can enter. Set by TestMain.
var helperPath string

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == helperArg {
		helper(os.Args[2], os.Args[3:])
		syscall.Exit(2)
	}
	dir, err := copyHelper()
	if err != nil {
		fmt.Fprintln(os.Stderr, "copy test binary:", err)
		os.Exit(1)
	}
	helperPath = dir + "/helper"
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// copyHelper copies the test binary to a new directory that anyone may enter and returns
// the directory.
func copyHelper() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "jobworker-test-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		os.RemoveAll(dir)

		return "", err
	}
	if err := os.WriteFile(dir+"/helper", b, 0o755); err != nil {
		os.RemoveAll(dir)

		return "", err
	}

	return dir, nil
}

// helper runs as a job, as the test binary re-executed with helperArg and a role. It
// exits with syscall.Exit: in a -cover build, os.Exit prints a warning to the job's
// output.
func helper(role string, args []string) {
	switch role {
	case "exit":
		code, _ := strconv.Atoi(args[0])
		syscall.Exit(code)
	case "self-term":
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(time.Hour)
	case "oom-child":
		// The child runs the job out of memory; this process only waits for it, and exits
		// 1 if the OOM kill spares it.
		exec.Command(os.Args[0], helperArg, "alloc").Run()
		syscall.Exit(1)
	case "alloc":
		b := make([]byte, 1<<30)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
	case "ignore-term":
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		time.Sleep(time.Hour)
	case "trap-term":
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		fmt.Println("ready")
		<-c
		fmt.Println("bye")
		syscall.Exit(0)
	case "orphan":
		// Starts args as a child in its own session and exits 0, leaving the child
		// behind. If the child is this test binary, it first waits for its "ready".
		cmd := exec.Command(args[0], args[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		out, err := cmd.StdoutPipe()
		if err != nil || cmd.Start() != nil {
			syscall.Exit(1)
		}
		if args[0] == os.Args[0] {
			if s, err := bufio.NewReader(out).ReadString('\n'); err != nil || s != "ready\n" {
				syscall.Exit(1)
			}
		}
		fmt.Println("ready")
		syscall.Exit(0)
	case "spin":
		// Busy-loops until the process has used args[0] of CPU time.
		d, _ := time.ParseDuration(args[0])
		var ts unix.Timespec
		for unix.ClockGettime(unix.CLOCK_PROCESS_CPUTIME_ID, &ts) == nil && time.Duration(ts.Nano()) < d {
		}
		syscall.Exit(0)
	case "write-direct":
		// Writes args[1] MiB to the file args[0] with O_DIRECT, which bypasses the page
		// cache, so that each write reaches the disk, and its io.max limit, as the job
		// makes it. O_DIRECT needs an aligned buffer, and memory from mmap is page
		// aligned.
		mib, _ := strconv.Atoi(args[1])
		buf, err := unix.Mmap(-1, 0, 1<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
		if err != nil {
			fmt.Println(err)
			syscall.Exit(1)
		}
		f, err := os.OpenFile(args[0], os.O_WRONLY|syscall.O_DIRECT, 0)
		if err != nil {
			fmt.Println(err)
			syscall.Exit(1)
		}
		for range mib {
			if _, err := f.Write(buf); err != nil {
				fmt.Println(err)
				syscall.Exit(1)
			}
		}
		syscall.Exit(0)
	case "close-output":
		// Closes its stdout and stderr, then runs on for args[0] before it exits 0.
		syscall.Close(1)
		syscall.Close(2)
		d, _ := time.ParseDuration(args[0])
		time.Sleep(d)
		syscall.Exit(0)
	case "bytes":
		os.Stdout.Write(testutil.Pattern(1 << 20))
		os.Stderr.Write(testutil.Pattern(1 << 20))
		syscall.Exit(0)
	case "probe":
		probe(args[0])
		syscall.Exit(0)
	}
}

// probe prints, one per line, what a job sees of its own setup and what it cannot do,
// for TestDispatch. target is the pid of another job.
func probe(target string) {
	errno := func(err error) string {
		if err == nil {
			return "ok"
		}
		var e syscall.Errno
		if errors.As(err, &e) {
			return e.Error()
		}

		return err.Error()
	}
	var stdin, null syscall.Stat_t
	syscall.Fstat(0, &stdin)
	syscall.Stat("/dev/null", &null)
	groups, _ := os.Getgroups()
	cwd, _ := os.Getwd()
	sid, _ := unix.Getsid(0)
	b, _ := os.ReadFile("/proc/self/cgroup")
	cg := "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(string(b), "0::"))

	fmt.Printf("uid %d\n", os.Getuid())
	fmt.Printf("gid %d\n", os.Getgid())
	fmt.Printf("groups %v\n", groups)
	fmt.Printf("cwd %s\n", cwd)
	fmt.Printf("env %d\n", len(os.Environ()))
	fmt.Printf("session leader %t\n", sid == os.Getpid())
	fmt.Printf("stdin is /dev/null %t\n", stdin.Rdev == null.Rdev && stdin.Mode&syscall.S_IFMT == syscall.S_IFCHR)
	fmt.Printf("cgroup %s\n", cg)
	_, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	fmt.Printf("open /dev/tty: %s\n", errno(err))
	_, err = os.OpenFile(cg+"/cpu.max", os.O_WRONLY, 0)
	fmt.Printf("raise cpu.max: %s\n", errno(err))
	_, err = os.OpenFile(filepath.Dir(cg)+"/cgroup.procs", os.O_WRONLY, 0)
	fmt.Printf("leave cgroup: %s\n", errno(err))
	pid, _ := strconv.Atoi(target)
	fmt.Printf("kill other job: %s\n", errno(syscall.Kill(pid, syscall.SIGKILL)))
}

// helperArgv returns the argv that runs the helper role.
func helperArgv(role string, args ...string) []string {
	return append([]string{helperPath, helperArg, role}, args...)
}

// testManager skips the test unless it runs as root on cgroup v2, and returns a Manager on
// a fresh cgroup root. At cleanup it shuts the Manager down unless the test did, fails
// the test if that leaves a job cgroup or if a goroutine is left, and removes the root,
// killing whatever is left in it.
func testManager(t *testing.T, killGrace time.Duration) (*Manager, string) {
	t.Helper()
	testutil.NeedCgroupV2(t)
	testutil.CheckNoLeaks(t)
	root := cgroup.DefaultRoot + "-test-" + rand.Text()[:10]
	t.Cleanup(func() { testutil.Purge(t, root) })
	m, err := NewManager(root)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	m.killGrace = killGrace
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
		defer cancel()
		err := m.Shutdown(ctx)
		if errors.Is(err, ErrShutdown) {
			return
		}
		if err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if left := children(t, root); len(left) > 0 {
			t.Errorf("job cgroups left after Shutdown: %v", left)
		}
	})

	return m, root
}

// children returns the names of the child cgroups of root: none once Shutdown has
// removed root, which it does when no job cgroup is left in it.
func children(tb testing.TB, root string) []string {
	tb.Helper()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		tb.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}

	return names
}

// start starts argv as alice's job.
func start(t *testing.T, m *Manager, argv ...string) string {
	t.Helper()
	id, err := m.Start(context.Background(), "alice", argv)
	if err != nil {
		t.Fatalf("Start %q: %v", argv, err)
	}

	return id
}

// readLine reads the first line of the job's output.
func readLine(t *testing.T, m *Manager, id string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	r, err := m.Output(ctx, id)
	if err != nil {
		t.Fatalf("Output: %v", err)
	}
	s, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		t.Fatalf("read output: %v", err)
	}

	return strings.TrimSuffix(s, "\n")
}

// waitEnd waits until the job has ended and its waiter has cleaned up after it.
func waitEnd(t *testing.T, m *Manager, id string) {
	t.Helper()
	j, err := m.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-j.done:
	case <-time.After(hangGuard):
		t.Fatalf("job %s still running at the hang guard", id)
	}
}

// readAll reads all of the job's output, which ends once the job has. It does not stop
// the test, so it may run on any goroutine.
func readAll(t *testing.T, m *Manager, id string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	r, err := m.Output(ctx, id)
	if err != nil {
		t.Errorf("Output: %v", err)

		return nil
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Errorf("read output: %v", err)
	}

	return b
}

// stop is Stop under the hang guard.
func stop(t *testing.T, m *Manager, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	if err := m.Stop(ctx, id); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// status is Status that must succeed.
func status(t *testing.T, m *Manager, id string) Status {
	t.Helper()
	st, err := m.Status(id)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}

	return st
}
