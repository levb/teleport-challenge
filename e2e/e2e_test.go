//go:build e2e && linux

// Package e2e tests worker-server and worker as built: it builds the commands, creates the
// dev certificates with certgen, runs worker-server on its fixed ports and the real
// cgroup, and drives worker as a user would. It needs root and cgroup v2, and skips unless
// localhost:8443 and localhost:8444 are free and /sys/fs/cgroup/jobworker does not exist.
// From the repo root:
//
//	go test -exec sudo -tags e2e -race -count=1 ./e2e/
//
// The commands are built with -race too, so a race in them fails the test. Under sudo
// they are built as SUDO_USER, with that user's Go caches.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/levb/job-worker/testutil"
)

const (
	grpcAddr   = "localhost:8443"
	httpAddr   = "localhost:8444"
	cgroupRoot = "/sys/fs/cgroup/jobworker"

	// buildGuard bounds the build, which takes minutes with a cold cache.
	buildGuard = 5 * time.Minute
	// hangGuard bounds the rest of the test; nothing waits on it to synchronize.
	hangGuard = time.Minute
	// exitGuard bounds the server's exit after SIGTERM. It exceeds the server's own
	// bounds: 10s to stop the jobs, then 5s for the clients.
	exitGuard = 30 * time.Second
)

// The text status prints, with <time> for each timestamp; cmd/worker's tests pin it.
const (
	runningStatus = "state: RUNNING\nowner: alice\nstarted: <time>\n"
	stoppedStatus = "state: STOPPED\nsignal: 15\nowner: alice\nstarted: <time>\nended: <time>\n"
)

// TestEndToEnd runs each command once on its happy path, streams one job to three CLIs at
// once, checks that bob cannot see alice's job and admin can, and that the server exits
// cleanly on SIGTERM with a job still running and a CLI streaming it, whose stream ends
// cleanly too.
func TestEndToEnd(t *testing.T) {
	testutil.NeedCgroupV2(t)
	dir, err := os.MkdirTemp("", "jobworker-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	// So that job uids can read the job's input file here; certgen still makes certs/dev
	// 0700.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	build(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	certgen := exec.CommandContext(ctx, filepath.Join(dir, "certgen"))
	certgen.Dir = dir
	if out, err := certgen.CombinedOutput(); err != nil {
		t.Fatalf("certgen: %v\n%s", err, out)
	}
	want := testutil.Pattern(1 << 20)
	if err := os.WriteFile(filepath.Join(dir, "input"), want, 0o644); err != nil {
		t.Fatal(err)
	}
	// Checked just before the server starts, not at the top, since the build may take
	// minutes.
	if _, err := os.Stat(cgroupRoot); err == nil {
		t.Skipf("%s exists: a worker-server runs, or one crashed and left jobs behind", cgroupRoot)
	}
	for _, addr := range []string{grpcAddr, httpAddr} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Skipf("%s is taken: %v", addr, err)
		}
		ln.Close()
	}
	srv := startServer(t, ctx, dir)

	// tail prints the file and waits for more, until stopped.
	out := ok(t, ctx, dir, "alice", "start", "--", "/usr/bin/tail", "-c", "+1", "-f", filepath.Join(dir, "input"))
	id, found := strings.CutSuffix(out, "\n")
	if !found || id == "" || strings.ContainsAny(id, " \t\n") {
		t.Fatalf("start printed %q; want the job ID and a newline", out)
	}
	clis := []*asyncWorker{
		startWorker(t, ctx, dir, "alice", "logs", id),
		startWorker(t, ctx, dir, "alice", "logs", "--http", id),
		startWorker(t, ctx, dir, "alice", "logs", id), // to be interrupted
	}
	for i, c := range clis {
		got := make([]byte, len(want))
		if n, err := io.ReadFull(c.stdout, got); err != nil {
			_, stderr, code := c.wait()
			t.Fatalf("logs %d: read %d of %d bytes, then %v; stderr %q, exit %d", i, n, len(want), err, stderr, code)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("logs %d: read other bytes than the job wrote", i)
		}
	}
	if err := clis[2].cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if rest, stderr, code := clis[2].wait(); code != 130 || len(rest) > 0 || stderr != "" {
		t.Errorf("logs after SIGINT: %d more bytes, stderr %q, exit %d; want nothing more, exit 130", len(rest), stderr, code)
	}
	checkStatus(t, ok(t, ctx, dir, "alice", "status", id), runningStatus)

	fail(t, ctx, dir, "bob", []string{"status", id}, "NotFound", "job not found")
	checkStatus(t, ok(t, ctx, dir, "admin", "status", id), runningStatus)

	if out := ok(t, ctx, dir, "alice", "stop", id); out != "" {
		t.Errorf("stop printed %q; want nothing", out)
	}
	for i, c := range clis[:2] {
		if rest, stderr, code := c.wait(); code != 0 || len(rest) > 0 || stderr != "" {
			t.Errorf("logs %d after stop: %d more bytes, stderr %q, exit %d; want nothing more, exit 0", i, len(rest), stderr, code)
		}
	}
	checkStatus(t, ok(t, ctx, dir, "alice", "status", id), stoppedStatus)

	// A job still running at SIGTERM, for the server to stop, with a stream attached that
	// must end cleanly, not be cut.
	out = ok(t, ctx, dir, "alice", "start", "--", "/bin/sh", "-c", "echo ready; exec /usr/bin/sleep 1000")
	id = strings.TrimSuffix(out, "\n")
	logs := startWorker(t, ctx, dir, "alice", "logs", id)
	got := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(logs.stdout, got); err != nil || string(got) != "ready\n" {
		_, stderr, code := logs.wait()
		t.Fatalf("logs: read %q, then %v; stderr %q, exit %d; want ready", got, err, stderr, code)
	}
	if err := srv.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-srv.done:
	case <-time.After(exitGuard):
		t.Fatalf("worker-server still running %v after SIGTERM", exitGuard)
	}
	if code := srv.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("worker-server exited %d after SIGTERM; want 0", code)
	}
	if rest, stderr, code := logs.wait(); code != 0 || len(rest) > 0 || stderr != "" {
		t.Errorf("logs after SIGTERM: %d more bytes, stderr %q, exit %d; want nothing more, exit 0", len(rest), stderr, code)
	}
	// The server removes the jobs' parent cgroup on exit, which it can only once no job
	// cgroup is left in it.
	if _, err := os.Stat(cgroupRoot); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s after the server exited: %v; want it removed", cgroupRoot, err)
	}
}

// build builds the commands into dir. Under sudo it builds as SUDO_USER, with that user's
// home and so that user's Go caches: root's caches may be cold, and root-owned files in
// the user's caches would break the user's later builds.
func build(t *testing.T, dir string) {
	t.Helper()
	// Under -exec sudo the test has the PATH that sudo gives root, not the user's.
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf(`go is not on root's PATH (sudo resets it): run with -exec "sudo env PATH=$PATH" (%v)`, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), buildGuard)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-race", "-o", dir+"/", "./cmd/...")
	cmd.Dir = ".." // the repo root
	if uid := os.Getenv("SUDO_UID"); uid != "" {
		u, err := user.LookupId(uid)
		if err != nil {
			t.Fatal(err)
		}
		uid, err := strconv.Atoi(u.Uid)
		if err != nil {
			t.Fatal(err)
		}
		gid, err := strconv.Atoi(u.Gid)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(dir, uid, gid); err != nil {
			t.Fatal(err)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
		cmd.Env = append(os.Environ(), "HOME="+u.HomeDir)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
}

// server is a worker-server that the test started.
type server struct {
	cmd  *exec.Cmd
	log  logWriter
	done chan struct{} // closed once cmd.Wait has returned
}

// startServer starts worker-server in dir and returns once it serves. At cleanup it kills
// the server if it still runs. If the server served, it also kills the jobs it left and
// removes their cgroups. If the test failed, it logs what the server logged.
func startServer(t *testing.T, ctx context.Context, dir string) *server {
	t.Helper()
	s := &server{
		cmd:  exec.Command(filepath.Join(dir, "worker-server")),
		log:  logWriter{ready: make(chan struct{})},
		done: make(chan struct{}),
	}
	s.cmd.Dir = dir
	s.cmd.Stdout, s.cmd.Stderr = &s.log, &s.log
	ready := s.log.ready
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		s.cmd.Wait()
		close(s.done)
	}()
	t.Cleanup(func() {
		select {
		case <-s.done:
		default:
			s.cmd.Process.Kill()
			<-s.done
		}
		if t.Failed() {
			t.Logf("worker-server log:\n%s", s.log.String())
		}
		// Purge only if this server served: one that never did may have lost the race for
		// the cgroup to another server, whose jobs are not ours to kill.
		select {
		case <-ready:
			testutil.Purge(t, cgroupRoot)
		default:
		}
	})
	select {
	case <-ready:
	case <-s.done:
		t.Fatalf("worker-server exited: %v", s.cmd.ProcessState)
	case <-ctx.Done():
		t.Fatal("worker-server is not serving")
	}

	return s
}

// logWriter keeps what the server logs, and closes ready once the server logs that it
// serves, which it does after it has set up the cgroup and bound both ports.
type logWriter struct {
	mu    sync.Mutex
	b     bytes.Buffer
	ready chan struct{} // nil once closed
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.b.Write(p)
	if w.ready != nil && bytes.Contains(w.b.Bytes(), []byte("serving gRPC on")) {
		close(w.ready)
		w.ready = nil
	}

	return len(p), nil
}

func (w *logWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.b.String()
}

// workerCmd returns the worker CLI, to run in dir as user: alice by default, anyone else
// by --user.
func workerCmd(ctx context.Context, dir, user string, args ...string) *exec.Cmd {
	if user != "alice" {
		args = append([]string{"--user", user}, args...)
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "worker"), args...)
	cmd.Dir = dir
	// The race runtime sleeps 1s before a clean exit, to catch races during exit; over a
	// dozen CLI runs that adds a dozen seconds. The server keeps the sleep.
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")

	return cmd
}

// worker runs the worker CLI as workerCmd says and returns its stdout, stderr, and exit
// code.
func worker(t *testing.T, ctx context.Context, dir, user string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := workerCmd(ctx, dir, user, args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	var exitErr *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("worker %q: %v", args, err)
	}

	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

// ok runs the CLI as user, which must exit 0 with nothing on stderr, and returns its
// stdout.
func ok(t *testing.T, ctx context.Context, dir, user string, args ...string) string {
	t.Helper()
	stdout, stderr, code := worker(t, ctx, dir, user, args...)
	if code != 0 || stderr != "" {
		t.Fatalf("worker %q as %s = exit %d, stderr %q; want exit 0, nothing on stderr", args, user, code, stderr)
	}

	return stdout
}

// fail runs the CLI as user, which must exit 1 with nothing on stdout and one line on
// stderr holding each of want.
func fail(t *testing.T, ctx context.Context, dir, user string, args []string, want ...string) {
	t.Helper()
	stdout, stderr, code := worker(t, ctx, dir, user, args...)
	line, found := strings.CutSuffix(stderr, "\n")
	if code != 1 || stdout != "" || !found || line == "" || strings.Contains(line, "\n") {
		t.Errorf("worker %q as %s = exit %d, stdout %q, stderr %q; want exit 1, one line on stderr only", args, user, code, stdout, stderr)

		return
	}
	for _, w := range want {
		if !strings.Contains(line, w) {
			t.Errorf("worker %q as %s: stderr %q; want it to name %q", args, user, stderr, w)
		}
	}
}

// checkStatus checks that got is the status text want, where each <time> stands for a
// time in RFC 3339, in UTC, to the second.
func checkStatus(t *testing.T, got, want string) {
	t.Helper()
	re := regexp.MustCompile(`\A` + strings.ReplaceAll(regexp.QuoteMeta(want), "<time>", `\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ`) + `\z`)
	if !re.MatchString(got) {
		t.Errorf("status printed %q; want %q", got, want)
	}
}

// asyncWorker is a worker CLI in progress, whose stdout the test reads as the CLI writes
// it.
type asyncWorker struct {
	cmd    *exec.Cmd
	stdout io.Reader
	stderr bytes.Buffer
}

// startWorker starts the CLI as workerCmd says. At cleanup it kills the CLI if it still
// runs, and reaps it.
func startWorker(t *testing.T, ctx context.Context, dir, user string, args ...string) *asyncWorker {
	t.Helper()
	w := &asyncWorker{cmd: workerCmd(ctx, dir, user, args...)}
	w.cmd.Stderr = &w.stderr
	var err error
	if w.stdout, err = w.cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		w.cmd.Process.Kill()
		w.cmd.Wait()
	})

	return w
}

// wait reads the rest of stdout, waits for the CLI to exit, and returns that rest,
// stderr, and the exit code.
func (w *asyncWorker) wait() (rest []byte, stderr string, code int) {
	rest, _ = io.ReadAll(w.stdout)
	w.cmd.Wait()

	return rest, w.stderr.String(), w.cmd.ProcessState.ExitCode()
}
