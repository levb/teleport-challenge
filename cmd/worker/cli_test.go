//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/levb/job-worker/testutil"
)

// The text status prints, with <time> for each timestamp: RFC 3339, in UTC, to the second.
const (
	runningStatus = "state: RUNNING\nowner: alice\nstarted: <time>\n"
	stoppedStatus = "state: STOPPED\nsignal: 15\nowner: alice\nstarted: <time>\nended: <time>\n"
	exitedStatus  = "state: EXITED\nexit code: 1\nowner: alice\nstarted: <time>\nended: <time>\n"
)

// interrupted is the exit code of any command whose ctx ends, as on Ctrl-C: 128+SIGINT, as
// the shell reports a process that SIGINT killed. run cannot tell SIGINT from SIGTERM.
const interrupted = 130

// TestCommands runs start, status, and stop, and checks what each prints.
func TestCommands(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	from := time.Now()

	id := s.start(t, ctx, "/usr/bin/sleep", "1000")
	checkStatus(t, s.ok(t, ctx, "alice", "status", id), runningStatus, from)
	if out := s.ok(t, ctx, "alice", "stop", id); out != "" {
		t.Errorf("stop printed %q; want nothing", out)
	}
	// Stop returns once the job has ended, so its state is fixed.
	checkStatus(t, s.ok(t, ctx, "alice", "status", id), stoppedStatus, from)
	s.fail(t, ctx, "alice", []string{"stop", id}, "FailedPrecondition")

	id = s.start(t, ctx, "/usr/bin/false")
	// logs returns once the job has ended, so its state is fixed.
	s.ok(t, ctx, "alice", "logs", id)
	checkStatus(t, s.ok(t, ctx, "alice", "status", id), exitedStatus, from)

	s.fail(t, ctx, "alice", []string{"start", "--", "bin/true"}, "InvalidArgument")
}

// TestLogs streams a job's binary output to two CLIs at once, over gRPC and over HTTP:
// both get all of it while the job runs, and exit 0 once it is stopped.
func TestLogs(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	want := testutil.Pattern(1 << 20)
	// tail prints the file and waits for more, until stopped.
	id := s.start(t, ctx, "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, want))

	clis := []*asyncCLI{
		s.startCLI(t, ctx, "alice", "logs", id),
		s.startCLI(t, ctx, "alice", "logs", "--http", id),
	}
	for i, c := range clis {
		got := make([]byte, len(want))
		if n, err := io.ReadFull(c.stdout, got); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("CLI %d: read %d bytes, equal %t, then %v; want %d bytes", i, n, bytes.Equal(got, want), err, len(want))
		}
	}
	if out := s.ok(t, ctx, "alice", "status", id); !strings.HasPrefix(out, "state: RUNNING\n") {
		t.Errorf("status after the CLIs caught up = %q; want running", out)
	}
	s.ok(t, ctx, "alice", "stop", id)
	for i, c := range clis {
		if rest, stderr, code := c.wait(); code != 0 || len(rest) > 0 || len(stderr) > 0 {
			t.Errorf("CLI %d: then %d more bytes, stderr %q, exit %d; want nothing more, exit 0", i, len(rest), stderr, code)
		}
	}
}

// TestLogsCancel checks that logs exits interrupted once its ctx ends, as on Ctrl-C,
// and that the job runs on.
func TestLogsCancel(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	want := []byte("line\n")
	id := s.start(t, ctx, "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, want))

	for _, tt := range []struct {
		name string
		args []string
	}{
		{"grpc", []string{"logs", id}},
		{"http", []string{"logs", "--http", id}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logsCtx, interrupt := context.WithCancel(ctx)
			defer interrupt()
			c := s.startCLI(t, logsCtx, "alice", tt.args...)
			// The CLI is streaming once the output is here.
			got := make([]byte, len(want))
			if _, err := io.ReadFull(c.stdout, got); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("read %q, %v; want %q", got, err, want)
			}
			interrupt()
			if rest, stderr, code := c.wait(); code != interrupted || len(rest) > 0 || len(stderr) > 0 {
				t.Errorf("after the cancel: %d more bytes, stderr %q, exit %d; want nothing more, exit %d", len(rest), stderr, code, interrupted)
			}
		})
	}
	if out := s.ok(t, ctx, "alice", "status", id); !strings.HasPrefix(out, "state: RUNNING\n") {
		t.Errorf("status after the cancels = %q; want running", out)
	}
	s.ok(t, ctx, "alice", "stop", id)
}

// TestNotFound checks that bob's status of alice's job fails exactly as of an unknown job,
// and that admin's commands on it succeed.
func TestNotFound(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	from := time.Now()
	id := s.start(t, ctx, "/usr/bin/sleep", "1000")
	unknown := rand.Text()

	for _, tt := range []struct {
		name string
		args []string
		code string // the gRPC code or HTTP status the line names
	}{
		{"status", []string{"status"}, "NotFound"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			theirs := s.fail(t, ctx, "bob", append(tt.args, id), tt.code, "job not found")
			none := s.fail(t, ctx, "bob", append(tt.args, unknown), tt.code, "job not found")
			if strings.ReplaceAll(theirs, id, "<id>") != strings.ReplaceAll(none, unknown, "<id>") {
				t.Errorf("bob on alice's job: %q; on an unknown job: %q; want the same but for the ID", theirs, none)
			}
		})
	}

	// Admin sees it, stops it, and reads its output.
	checkStatus(t, s.ok(t, ctx, "admin", "status", id), runningStatus, from)
	s.ok(t, ctx, "admin", "stop", id)
	checkStatus(t, s.ok(t, ctx, "admin", "status", id), stoppedStatus, from)
	s.ok(t, ctx, "admin", "logs", id)
	s.ok(t, ctx, "admin", "logs", "--http", id)
}

// TestWriteError checks that logs and status exit 1 once they cannot write to stdout, as
// when its reader goes away, and that the job runs on.
func TestWriteError(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	// 1 MiB, so the CLI is still writing a chunk when the reader goes.
	id := s.start(t, ctx, "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, testutil.Pattern(1<<20)))

	for _, tt := range []struct {
		name string
		args []string
		want string // in the error line
	}{
		{"grpc", []string{"logs", id}, "writing output: io: read/write on closed pipe"},
		{"http", []string{"logs", "--http", id}, "writing output: io: read/write on closed pipe"},
		{"status", []string{"status", id}, "io: read/write on closed pipe"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := s.startCLI(t, ctx, "alice", tt.args...)
			if _, err := io.ReadFull(c.stdout, make([]byte, 16)); err != nil {
				t.Fatal(err)
			}
			c.stdout.Close()
			_, stderr, code := c.wait()
			if code != 1 {
				t.Errorf("exit %d after its stdout closed; want 1", code)
			}
			// Check the cause too: logs --http would exit 1 even if it dropped the write
			// error, for the trailer it never read.
			checkLine(t, stderr, tt.want)
		})
	}
	if out := s.ok(t, ctx, "alice", "status", id); !strings.HasPrefix(out, "state: RUNNING\n") {
		t.Errorf("status after the write errors = %q; want running", out)
	}
	s.ok(t, ctx, "alice", "stop", id)
}

// start runs start -- argv as alice, which must print only the job's ID, and returns
// the ID.
func (s *testServer) start(t *testing.T, ctx context.Context, argv ...string) string {
	t.Helper()
	out := s.ok(t, ctx, "alice", append([]string{"start", "--"}, argv...)...)
	id, ok := strings.CutSuffix(out, "\n")
	if !ok || id == "" || strings.ContainsAny(id, " \t\n") {
		t.Fatalf("start printed %q; want the job ID and a newline", out)
	}

	return id
}

// ok runs the CLI as user, which must exit 0 with nothing on stderr, and returns its
// stdout.
func (s *testServer) ok(t *testing.T, ctx context.Context, user string, args ...string) string {
	t.Helper()
	stdout, stderr, code := s.cli(t, ctx, user, args...)
	if code != 0 || len(stderr) > 0 {
		t.Fatalf("worker %q as %s = exit %d, stderr %q; want exit 0, nothing on stderr", args, user, code, stderr)
	}

	return string(stdout)
}

// fail runs the CLI as user against s, with the checks of the package-level fail, and
// returns its line on stderr.
func (s *testServer) fail(t *testing.T, ctx context.Context, user string, args []string, want ...string) string {
	t.Helper()

	return fail(t, ctx, s.grpcAddr, s.httpAddr, s.dir, argv(user, args...), want...)
}

// timeRE matches a time in RFC 3339, in UTC, to the second.
const timeRE = `(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ)`

// checkStatus checks that got is the status text want, where each <time> stands for a
// time between from, to the second, and now, each no earlier than the one before.
func checkStatus(t *testing.T, got, want string, from time.Time) {
	t.Helper()
	re := regexp.MustCompile(`\A` + strings.ReplaceAll(regexp.QuoteMeta(want), "<time>", timeRE) + `\z`)
	m := re.FindStringSubmatch(got)
	if m == nil {
		t.Errorf("status printed %q; want %q", got, want)

		return
	}
	prev, now := from.Truncate(time.Second), time.Now()
	for _, s := range m[1:] {
		tm, err := time.Parse(time.RFC3339, s)
		if err != nil || tm.Before(prev) || tm.After(now) {
			t.Errorf("status printed %q: time %s, %v; want one from %v to %v", got, s, err, prev, now)

			return
		}
		prev = tm
	}
}

// asyncCLI is a CLI run in progress, whose stdout the test reads as the CLI writes it.
type asyncCLI struct {
	stdout *io.PipeReader
	stderr bytes.Buffer
	code   int
	done   chan struct{} // closed once run has returned and stdout is closed
}

// startCLI starts run as user in a new goroutine. At cleanup it closes stdout, so that a
// run blocked writing there returns, and waits for run to return.
func (s *testServer) startCLI(t *testing.T, ctx context.Context, user string, args ...string) *asyncCLI {
	t.Helper()
	pr, pw := io.Pipe()
	c := &asyncCLI{stdout: pr, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		c.code = run(ctx, s.grpcAddr, s.httpAddr, s.dir, argv(user, args...), pw, &c.stderr)
		pw.Close()
	}()
	t.Cleanup(func() {
		pr.Close()
		<-c.done
	})

	return c
}

// wait reads the rest of stdout, waits for run to return, and returns that rest, stderr,
// and the exit code.
func (c *asyncCLI) wait() (rest, stderr []byte, code int) {
	rest, _ = io.ReadAll(c.stdout)
	<-c.done

	return rest, c.stderr.Bytes(), c.code
}
