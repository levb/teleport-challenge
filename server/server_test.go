//go:build linux

package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	jobworkerv1pb "github.com/levb/job-worker/api/v1"
	"github.com/levb/job-worker/cgroup"
	"github.com/levb/job-worker/job"
	"github.com/levb/job-worker/testutil"
	"github.com/levb/job-worker/tlsconfig"
)

// hangGuard bounds every wait in these tests; nothing waits on it to synchronize.
const hangGuard = 20 * time.Second

// outputCap is job's cap on a job's output.
const outputCap = 1 << 30

func TestChunkSize(t *testing.T) {
	if got := proto.Size(&jobworkerv1pb.OutputChunk{Data: make([]byte, grpcChunk)}); got != 32768 {
		t.Errorf("a full OutputChunk encodes to %d bytes; want 32768", got)
	}
}

func TestGRPCError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tt := range []struct {
		name string
		err  error
		code codes.Code
		msg  string // the whole message, or "" to skip the check
	}{
		{"invalid", fmt.Errorf("job: %w: no argv", job.ErrInvalid), codes.InvalidArgument, "job: invalid job: no argv"},
		{"not-found", fmt.Errorf("job %q: %w", "x", job.ErrNotFound), codes.NotFound, "job not found"},
		{"bare-not-found", job.ErrNotFound, codes.NotFound, "job not found"},
		{"ended", fmt.Errorf("job x: %w", job.ErrEnded), codes.FailedPrecondition, ""},
		{"no-uids", job.ErrNoUIDs, codes.ResourceExhausted, ""},
		{"shutdown", job.ErrShutdown, codes.Unavailable, ""},
		{"output-lost", fmt.Errorf("%w: write /var/tmp/job-output-1: ENOSPC", job.ErrOutputLost), codes.DataLoss, "output lost"},
		{"canceled", fmt.Errorf("job x: stop: %w", ctx.Err()), codes.Canceled, ""},
		{"deadline", fmt.Errorf("job x: stop: %w", context.DeadlineExceeded), codes.DeadlineExceeded, ""},
		{"other", errors.New("job: cgroup: write /sys/fs/cgroup/jobworker/x/cpu.max: EIO"), codes.Internal, "internal error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := status.Convert(grpcError(tt.err))
			if st.Code() != tt.code || tt.msg != "" && st.Message() != tt.msg {
				t.Errorf("grpcError(%q) = %v, %q; want %v, %q", tt.err, st.Code(), st.Message(), tt.code, tt.msg)
			}
		})
	}
}

// TestGRPCErrorLog checks that an error grpcError logs takes one log line, whatever its
// text: the error of a failed exec holds the client's argv[0], and a newline in it would
// otherwise forge a log line.
func TestGRPCErrorLog(t *testing.T) {
	var logged bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logged)
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"output-lost", fmt.Errorf("%w: write /var/tmp/x\nserver: forged", job.ErrOutputLost)},
		{"other", errors.New("job: fork/exec /tmp/x\nserver: forged: invalid argument")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logged.Reset()
			grpcError(tt.err)
			if got := logged.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "forged") {
				t.Errorf("grpcError(%q) logged %q; want one line that holds the whole error", tt.err, got)
			}
		})
	}
}

// TestCertError checks that certError tells an RPC ended by the expiry of the client's
// certificate apart from one ended by the client's own deadline or cancel. TestCertExpiry
// cannot check this: a client whose deadline passes reports DeadlineExceeded itself,
// whatever the server sends.
func TestCertError(t *testing.T) {
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	clientDeadline, cancelDeadline := context.WithDeadline(context.Background(), past.Add(-time.Minute))
	defer cancelDeadline()
	clientCanceled, cancelClient := context.WithCancel(context.Background())
	cancelClient()
	deadlineErr := status.FromContextError(context.DeadlineExceeded).Err()
	for _, tt := range []struct {
		name     string
		client   context.Context
		notAfter time.Time
		err      error
		want     codes.Code
	}{
		{"cert-expired", context.Background(), past, deadlineErr, codes.PermissionDenied},
		{"cert-expired-no-error", context.Background(), past, nil, codes.OK},
		{"client-deadline", clientDeadline, future, deadlineErr, codes.DeadlineExceeded},
		{"client-deadline-first", clientDeadline, past, deadlineErr, codes.DeadlineExceeded},
		{"client-canceled", clientCanceled, future, status.FromContextError(context.Canceled).Err(), codes.Canceled},
		{"cert-valid", context.Background(), future, status.Error(codes.NotFound, "job not found"), codes.NotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithDeadlineCause(tt.client, tt.notAfter, errCertExpired)
			defer cancel()
			if got := status.Code(certError(ctx, tt.err)); got != tt.want {
				t.Errorf("certError(%v) = %v; want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestStatusResponse(t *testing.T) {
	started := time.Unix(1700000000, 0)
	ended := started.Add(time.Minute)
	for _, tt := range []struct {
		name   string
		st     job.Status
		state  jobworkerv1pb.JobState
		ended  bool
		term   any // *jobworkerv1pb.StatusResponse_ExitCode, *jobworkerv1pb.StatusResponse_Signal, or nil
		exit   int32
		signal int32
	}{
		{"running", job.Status{State: job.Running}, jobworkerv1pb.JobState_JOB_STATE_RUNNING, false, nil, 0, 0},
		{"exited", job.Status{State: job.Exited, ExitCode: 3}, jobworkerv1pb.JobState_JOB_STATE_EXITED, true, &jobworkerv1pb.StatusResponse_ExitCode{}, 3, 0},
		{"exited-0", job.Status{State: job.Exited}, jobworkerv1pb.JobState_JOB_STATE_EXITED, true, &jobworkerv1pb.StatusResponse_ExitCode{}, 0, 0},
		{"signaled", job.Status{State: job.Signaled, ExitCode: -1, Signal: 9}, jobworkerv1pb.JobState_JOB_STATE_SIGNALED, true, &jobworkerv1pb.StatusResponse_Signal{}, 0, 9},
		{"stopped", job.Status{State: job.Stopped, ExitCode: -1, Signal: 15}, jobworkerv1pb.JobState_JOB_STATE_STOPPED, true, &jobworkerv1pb.StatusResponse_Signal{}, 0, 15},
		{"stopped-exit", job.Status{State: job.Stopped, ExitCode: 0}, jobworkerv1pb.JobState_JOB_STATE_STOPPED, true, &jobworkerv1pb.StatusResponse_ExitCode{}, 0, 0},
		{"killed", job.Status{State: job.Killed, ExitCode: -1, Signal: 9}, jobworkerv1pb.JobState_JOB_STATE_KILLED, true, &jobworkerv1pb.StatusResponse_Signal{}, 0, 9},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.st.Owner, tt.st.Started = "alice", started
			if tt.ended {
				tt.st.Ended = ended
			}
			resp := statusResponse(tt.st)
			if resp.GetState() != tt.state || resp.GetOwner() != "alice" || !resp.GetStartedAt().AsTime().Equal(started) {
				t.Errorf("state, owner, start = %v, %q, %v; want %v, alice, %v", resp.GetState(), resp.GetOwner(), resp.GetStartedAt().AsTime(), tt.state, started)
			}
			if got := resp.GetEndedAt() != nil; got != tt.ended {
				t.Errorf("ended_at set = %t; want %t", got, tt.ended)
			} else if tt.ended && !resp.GetEndedAt().AsTime().Equal(ended) {
				t.Errorf("ended_at = %v; want %v", resp.GetEndedAt().AsTime(), ended)
			}
			if got, want := fmt.Sprintf("%T", resp.GetTermination()), fmt.Sprintf("%T", tt.term); got != want {
				t.Errorf("termination is %s; want %s", got, want)
			}
			if resp.GetExitCode() != tt.exit || resp.GetSignal() != tt.signal {
				t.Errorf("exit code, signal = %d, %d; want %d, %d", resp.GetExitCode(), resp.GetSignal(), tt.exit, tt.signal)
			}
		})
	}
}

// testManager skips the test unless it runs as root on cgroup v2, and returns a Manager on
// a fresh cgroup root. At cleanup it shuts the Manager down unless the test did. It fails
// the test if a job cgroup or a goroutine is left, then removes the root, killing whatever
// is left in it.
func testManager(t testing.TB) *job.Manager {
	t.Helper()
	testutil.NeedCgroupV2(t)
	testutil.CheckNoLeaks(t)
	root := cgroup.DefaultRoot + "-test-" + rand.Text()[:10]
	t.Cleanup(func() { testutil.Purge(t, root) })
	m, err := job.NewManager(root)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
		defer cancel()
		if err := m.Shutdown(ctx); err != nil && !errors.Is(err, job.ErrShutdown) {
			t.Errorf("Shutdown: %v", err)
		}
		// Shutdown removes root once no job cgroup is left in it.
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("job cgroups left after Shutdown: %v", err)
		}
	})

	return m
}

// testPKI is a server CA, a client CA, and the server's config, in a test's directory.
type testPKI struct {
	dir                string
	serverCA, clientCA *tlsconfig.CA
	server             *tls.Config
}

func newPKI(t testing.TB) *testPKI {
	t.Helper()
	p := &testPKI{dir: t.TempDir(), serverCA: newCA(t, "server CA"), clientCA: newCA(t, "client CA")}
	writeFile(t, p.dir, "server-ca.crt", p.serverCA.CertPEM)
	writeFile(t, p.dir, "client-ca.crt", p.clientCA.CertPEM)
	certPEM, keyPEM, err := p.serverCA.Issue(pkix.Name{CommonName: "localhost"}, []string{"localhost"}, x509.ExtKeyUsageServerAuth, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, p.dir, "server.crt", certPEM)
	writeFile(t, p.dir, "server.key", keyPEM)
	p.server, err = tlsconfig.Server(filepath.Join(p.dir, "server.crt"), filepath.Join(p.dir, "server.key"), filepath.Join(p.dir, "client-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// writeFile writes dir/name, 0600 so that it may hold a key.
func writeFile(t testing.TB, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// client returns a client config with a cert for subject signed by ca, valid from
// notBefore to notAfter.
func (p *testPKI) client(t testing.TB, ca *tlsconfig.CA, subject pkix.Name, notBefore, notAfter time.Time) *tls.Config {
	t.Helper()
	certPEM, keyPEM, err := ca.Issue(subject, nil, x509.ExtKeyUsageClientAuth, notBefore, notAfter)
	if err != nil {
		t.Fatal(err)
	}
	name := rand.Text()
	writeFile(t, p.dir, name+".crt", certPEM)
	writeFile(t, p.dir, name+".key", keyPEM)
	cfg, err := tlsconfig.Client(filepath.Join(p.dir, name+".crt"), filepath.Join(p.dir, name+".key"), filepath.Join(p.dir, "server-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

// user returns a client config for user cn in role.
func (p *testPKI) user(t testing.TB, cn, role string) *tls.Config {
	t.Helper()

	return p.client(t, p.clientCA, pkix.Name{CommonName: cn, OrganizationalUnit: []string{role}}, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
}

// serve serves s on two new ports and returns their addresses, using the host name in the
// server cert. At cleanup it shuts s down.
func serve(t testing.TB, s *Server) (grpcAddr, httpAddr string) {
	t.Helper()
	grpcLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve(grpcLn, httpLn) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := <-serveDone; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	port := func(ln net.Listener) string { return fmt.Sprint(ln.Addr().(*net.TCPAddr).Port) }

	return "localhost:" + port(grpcLn), "localhost:" + port(httpLn)
}

// testClient is a client of both ports.
type testClient struct {
	grpc     jobworkerv1pb.JobWorkerClient
	http     *http.Client
	httpAddr string
}

func newClient(t testing.TB, cfg *tls.Config, grpcAddr, httpAddr string) testClient {
	t.Helper()
	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	// ALPN http/1.1, as the CLI offers it; a Transport with its own TLS config offers none.
	httpCfg := cfg.Clone()
	if httpCfg.NextProtos == nil {
		httpCfg.NextProtos = []string{"http/1.1"}
	}
	tr := &http.Transport{TLSClientConfig: httpCfg}
	t.Cleanup(tr.CloseIdleConnections)

	return testClient{grpc: jobworkerv1pb.NewJobWorkerClient(conn), http: &http.Client{Transport: tr}, httpAddr: httpAddr}
}

// output requests the job's output over HTTP.
func (c testClient) output(ctx context.Context, method, id string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.httpAddr+"/v1/jobs/"+id+"/output", nil)
	if err != nil {
		return nil, err
	}

	return c.http.Do(req)
}

// start starts argv as the client's job.
func (c testClient) start(t testing.TB, argv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	resp, err := c.grpc.Start(ctx, &jobworkerv1pb.StartRequest{Argv: argv})
	if err != nil {
		t.Fatalf("Start %q: %v", argv, err)
	}

	return resp.GetJobId()
}

// stop stops the job, which must succeed.
func (c testClient) stop(t testing.TB, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	if _, err := c.grpc.Stop(ctx, &jobworkerv1pb.StopRequest{JobId: id}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// recvAll reads the stream to its end, and returns what it read and nil after OK, or the
// status error.
func recvAll(stream grpc.ServerStreamingClient[jobworkerv1pb.OutputChunk]) ([]byte, error) {
	var b []byte
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			return b, nil
		}
		if err != nil {
			return b, err
		}
		b = append(b, chunk.GetData()...)
	}
}

func TestAuthorization(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	grpcAddr, httpAddr := serve(t, New(m, p.server))
	clients := map[string]testClient{
		"alice": newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr),
		"bob":   newClient(t, p.user(t, "bob", "user"), grpcAddr, httpAddr),
		"admin": newClient(t, p.user(t, "admin", "admin"), grpcAddr, httpAddr),
	}
	alice := clients["alice"]
	running := alice.start(t, "/usr/bin/sleep", "1000")
	ended := alice.start(t, "/usr/bin/sleep", "1000")
	alice.stop(t, ended)
	unknown := rand.Text()

	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	// call makes the RPC, or the HTTP request, and returns its code (HTTP's mapped to
	// gRPC's) and message (HTTP's body).
	call := func(t *testing.T, c testClient, rpc, id string) (codes.Code, string) {
		var err error
		switch rpc {
		case "status":
			_, err = c.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: id})
		case "stop":
			_, err = c.grpc.Stop(ctx, &jobworkerv1pb.StopRequest{JobId: id})
		case "stream":
			var stream grpc.ServerStreamingClient[jobworkerv1pb.OutputChunk]
			stream, err = c.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
			if err == nil {
				_, err = recvAll(stream)
			}
		case "http":
			resp, err := c.output(ctx, http.MethodGet, id)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			switch resp.StatusCode {
			case http.StatusOK:
				return codes.OK, string(body)
			case http.StatusNotFound:
				return codes.NotFound, string(body)
			}

			return codes.Unknown, resp.Status
		default:
			t.Fatalf("unknown rpc %q", rpc)
		}
		st := status.Convert(err)

		return st.Code(), st.Message()
	}

	for _, tt := range []struct {
		caller, rpc, job string
		id               string
		want             codes.Code
	}{
		{"alice", "status", "running", running, codes.OK},
		{"admin", "status", "running", running, codes.OK},
		{"bob", "status", "running", running, codes.NotFound},
		{"alice", "status", "unknown", unknown, codes.NotFound},
		{"bob", "stop", "running", running, codes.NotFound},
		{"alice", "stop", "unknown", unknown, codes.NotFound},
		{"alice", "stop", "ended", ended, codes.FailedPrecondition},
		{"bob", "stop", "ended", ended, codes.NotFound},
		{"alice", "stream", "ended", ended, codes.OK},
		{"admin", "stream", "ended", ended, codes.OK},
		{"bob", "stream", "ended", ended, codes.NotFound},
		{"alice", "stream", "unknown", unknown, codes.NotFound},
		{"alice", "http", "ended", ended, codes.OK},
		{"admin", "http", "ended", ended, codes.OK},
		{"bob", "http", "ended", ended, codes.NotFound},
		{"alice", "http", "unknown", unknown, codes.NotFound},
		{"alice", "http", "malformed", "%2e%2e", codes.NotFound},
		// Still running after bob's Stop.
		{"alice", "status", "running", running, codes.OK},
		{"admin", "stop", "running", running, codes.OK},
	} {
		t.Run(tt.caller+"-"+tt.rpc+"-"+tt.job, func(t *testing.T) {
			c := clients[tt.caller]
			got, msg := call(t, c, tt.rpc, tt.id)
			if got != tt.want {
				t.Errorf("%s %s of %s's %s job = %v, %q; want %v", tt.caller, tt.rpc, "alice", tt.job, got, msg, tt.want)
			}
			if tt.caller != "bob" {
				return
			}
			// Someone else's job reads exactly as an unknown one does.
			if _, none := call(t, c, tt.rpc, unknown); msg != none {
				t.Errorf("bob %s of alice's %s job = %q; of an unknown job = %q", tt.rpc, tt.job, msg, none)
			}
		})
	}

	// Anyone may start jobs, which they own.
	for _, caller := range []string{"alice", "bob", "admin"} {
		c := clients[caller]
		id := c.start(t, "/usr/bin/true")
		resp, err := c.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: id})
		if err != nil || resp.GetOwner() != caller {
			t.Errorf("%s: Status of own job = %v, %v; want owner %s", caller, resp, err, caller)
		}
	}
}

// TestBadIdentity checks that a client cert without a valid identity is refused on each
// path that checks it: the unary and stream interceptors and the HTTP handler. TestIdentify
// covers the ways an identity can be bad.
func TestBadIdentity(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	grpcAddr, httpAddr := serve(t, New(m, p.server))
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	noOU := pkix.Name{CommonName: "alice"}
	c := newClient(t, p.client(t, p.clientCA, noOU, time.Now().Add(-time.Hour), time.Now().Add(time.Hour)), grpcAddr, httpAddr)

	_, err := c.grpc.Start(ctx, &jobworkerv1pb.StartRequest{Argv: []string{"/usr/bin/true"}})
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Errorf("Start = %v; want PermissionDenied", err)
	}
	stream, err := c.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: rand.Text()})
	if err == nil {
		_, err = stream.Recv()
	}
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Errorf("StreamOutput = %v; want PermissionDenied", err)
	}
	resp, err := c.output(ctx, http.MethodGet, rand.Text())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("GET = %s; want 403", resp.Status)
	}
}

// TestStopTimeout checks that a Stop whose wait outlives the server's cap fails with
// DeadlineExceeded at about the cap, even though the client allows longer, and that the
// job is still killed when its grace period ends.
func TestStopTimeout(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	s := New(m, p.server)
	const stopTimeout = 200 * time.Millisecond
	s.h.stopTimeout = stopTimeout
	grpcAddr, httpAddr := serve(t, s)
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	// tail ignores SIGTERM, set by env before it runs tail, so only the kill at the end of
	// job's grace period (5s) ends it.
	id := alice.start(t, "/usr/bin/env", "--ignore-signal=TERM", "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, []byte("line\n")))
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	// Output shows that tail runs, so SIGTERM is ignored by the time Stop sends it. The
	// stream's end is when the job ends.
	stream, err := alice.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("first Recv: %v", err)
	}

	start := time.Now()
	_, err = alice.grpc.Stop(ctx, &jobworkerv1pb.StopRequest{JobId: id})
	took := time.Since(start)
	// The bound is loose: what it catches is a Stop that waits for the kill.
	if status.Code(err) != codes.DeadlineExceeded || took < stopTimeout || took > 2*time.Second {
		t.Errorf("Stop = %v after %v; want DeadlineExceeded after %v to 2s", err, took, stopTimeout)
	}

	if _, err := recvAll(stream); err != nil {
		t.Errorf("stream ended with %v; want OK", err)
	}
	resp, err := alice.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: id})
	if err != nil || resp.GetState() != jobworkerv1pb.JobState_JOB_STATE_KILLED {
		t.Errorf("Status after the stream ended = %v, %v; want killed", resp, err)
	}
}

// TestCertExpiry checks that streams in progress end when the client's certificate
// expires: over gRPC with PermissionDenied, over HTTP without the Job-Output trailer.
// Then a new call on the same connection is refused.
func TestCertExpiry(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	grpcAddr, httpAddr := serve(t, New(m, p.server))
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	// tail prints a line and waits for more.
	id := alice.start(t, "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, []byte("line\n")))
	defer alice.stop(t, id)

	// NotAfter has whole-second precision, so this expires 1-2s from now; the handshakes
	// take about 0.1s under the race detector.
	notAfter := time.Now().Add(2 * time.Second).Truncate(time.Second)
	expiring := newClient(t, p.client(t, p.clientCA, pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"user"}}, time.Now().Add(-time.Hour), notAfter), grpcAddr, httpAddr)

	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	// Output on both streams shows that both passed identify before the expiry. That
	// matters because a stream started after the expiry is refused with the same gRPC code.
	stream, err := expiring.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("gRPC: first Recv: %v", err)
	}
	resp, err := expiring.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %s; want 200", resp.Status)
	}
	if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
		t.Fatalf("HTTP: first Read: %v", err)
	}

	var grpcErr, httpErr error
	var grpcEnd, httpEnd time.Time
	var readers sync.WaitGroup
	readers.Go(func() {
		_, grpcErr = recvAll(stream)
		grpcEnd = time.Now()
	})
	readers.Go(func() {
		_, httpErr = io.Copy(io.Discard, resp.Body)
		httpEnd = time.Now()
	})
	readers.Wait()

	if st := status.Convert(grpcErr); st.Code() != codes.PermissionDenied || st.Message() != "client certificate expired" {
		t.Errorf("gRPC stream ended with %v; want PermissionDenied, client certificate expired", grpcErr)
	}
	if got := resp.Trailer.Get("Job-Output"); httpErr != nil || got != "" {
		t.Errorf("HTTP body ended with %v, Job-Output trailer %q; want a clean end without the trailer", httpErr, got)
	}
	// The bound is loose: what it catches is a stream that ends early, or only at the
	// hang guard.
	if grpcEnd.Before(notAfter) || grpcEnd.After(notAfter.Add(10*time.Second)) {
		t.Errorf("gRPC stream ended %v after the expiry; want within 10s", grpcEnd.Sub(notAfter))
	}
	if httpEnd.Before(notAfter) || httpEnd.After(notAfter.Add(10*time.Second)) {
		t.Errorf("HTTP stream ended %v after the expiry; want within 10s", httpEnd.Sub(notAfter))
	}

	_, err = expiring.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: id})
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Errorf("Status after the expiry = %v; want PermissionDenied", err)
	}
}

// TestTLS checks what each port negotiates with a client of its own, and that it refuses
// a client without a cert and a client of the other port's protocol. tlsconfig
// covers the certs and key exchanges a server refuses.
func TestTLS(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	grpcAddr, httpAddr := serve(t, New(m, p.server))
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	check := func(t *testing.T, cs tls.ConnectionState, alpn string) {
		t.Helper()
		if cs.Version != tls.VersionTLS13 || cs.CurveID != tls.SecP384r1MLKEM1024 || cs.NegotiatedProtocol != alpn {
			t.Errorf("negotiated %s, %v, ALPN %q; want TLS 1.3, %v, %q", tls.VersionName(cs.Version), cs.CurveID, cs.NegotiatedProtocol, tls.SecP384r1MLKEM1024, alpn)
		}
	}

	t.Run("grpc-negotiated", func(t *testing.T) {
		c := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
		var pr peer.Peer
		_, err := c.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: rand.Text()}, grpc.Peer(&pr))
		if status.Code(err) != codes.NotFound {
			t.Fatalf("Status = %v; want NotFound", err)
		}
		info, ok := pr.AuthInfo.(credentials.TLSInfo)
		if !ok {
			t.Fatalf("peer auth info is %T; want credentials.TLSInfo", pr.AuthInfo)
		}
		check(t, info.State, "h2")
	})
	t.Run("http-negotiated", func(t *testing.T) {
		c := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
		resp, err := c.output(ctx, http.MethodGet, rand.Text())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		check(t, *resp.TLS, "http/1.1")
	})

	t.Run("no-client-cert", func(t *testing.T) {
		cfg := p.user(t, "alice", "user")
		cfg.Certificates = nil
		c := newClient(t, cfg, grpcAddr, httpAddr)
		_, err := c.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: rand.Text()})
		if got := status.Code(err); got != codes.Unavailable {
			t.Errorf("gRPC Status = %v; want Unavailable", err)
		}
		if resp, err := c.output(ctx, http.MethodGet, rand.Text()); err == nil {
			resp.Body.Close()
			t.Errorf("GET = %s; want an error", resp.Status)
		}
	})

	t.Run("grpc-on-http-port", func(t *testing.T) {
		c := newClient(t, p.user(t, "alice", "user"), httpAddr, httpAddr)
		_, err := c.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: rand.Text()})
		if got := status.Code(err); got != codes.Unavailable {
			t.Errorf("gRPC Status = %v; want Unavailable", err)
		}
	})
	t.Run("h2-on-http-port", func(t *testing.T) {
		c := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
		c.http.Transport.(*http.Transport).Protocols = new(http.Protocols)
		c.http.Transport.(*http.Transport).Protocols.SetHTTP2(true)
		if resp, err := c.output(ctx, http.MethodGet, rand.Text()); err == nil {
			resp.Body.Close()
			t.Errorf("GET over h2 = %s; want an error", resp.Status)
		}
	})
	t.Run("http1-on-grpc-port", func(t *testing.T) {
		cfg := p.user(t, "alice", "user")
		cfg.NextProtos = []string{"http/1.1"}
		c := newClient(t, cfg, grpcAddr, grpcAddr)
		if resp, err := c.output(ctx, http.MethodGet, rand.Text()); err == nil {
			resp.Body.Close()
			t.Errorf("GET over HTTP/1.1 = %s; want an error", resp.Status)
		}
	})
}

// TestStream streams a job's binary output from its start to a reader on each port at
// once. Both get all of it while the job still runs (over gRPC, in chunks no larger than
// grpcChunk), and both see the end once the job stops (over HTTP, with the eof trailer).
func TestStream(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	grpcAddr, httpAddr := serve(t, New(m, p.server))
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	want := testutil.Pattern(1 << 20)
	// tail prints the file and waits for more, until stopped.
	id := alice.start(t, "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, want))

	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	var caughtUp, done sync.WaitGroup
	caughtUp.Add(2)
	done.Add(2)
	go func() {
		defer done.Done()
		stream, err := alice.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
		if err != nil {
			t.Errorf("StreamOutput: %v", err)
			caughtUp.Done()

			return
		}
		var got []byte
		for len(got) < len(want) {
			chunk, err := stream.Recv()
			if err != nil {
				t.Errorf("gRPC: after %d bytes: %v", len(got), err)
				caughtUp.Done()

				return
			}
			if len(chunk.GetData()) > grpcChunk {
				t.Errorf("gRPC: chunk of %d bytes; want at most %d", len(chunk.GetData()), grpcChunk)
			}
			got = append(got, chunk.GetData()...)
		}
		caughtUp.Done()
		rest, err := recvAll(stream)
		if err != nil || !bytes.Equal(append(got, rest...), want) {
			t.Errorf("gRPC: got %d bytes, equal %t, then %v; want %d bytes, then OK", len(got)+len(rest), bytes.Equal(got, want), err, len(want))
		}
	}()
	go func() {
		defer done.Done()
		resp, err := alice.output(ctx, http.MethodGet, id)
		if err != nil {
			t.Errorf("GET: %v", err)
			caughtUp.Done()

			return
		}
		defer resp.Body.Close()
		got := make([]byte, len(want))
		_, err = io.ReadFull(resp.Body, got)
		caughtUp.Done()
		if err != nil {
			t.Errorf("HTTP: %v", err)

			return
		}
		rest, err := io.ReadAll(resp.Body)
		if err != nil || len(rest) > 0 || !bytes.Equal(got, want) {
			t.Errorf("HTTP: got %d bytes, equal %t, then %d more and %v; want %d bytes", len(got), bytes.Equal(got, want), len(rest), err, len(want))
		}
		if got := resp.Trailer.Get("Job-Output"); got != "eof" {
			t.Errorf("HTTP: Job-Output trailer = %q; want eof", got)
		}
	}()
	caughtUp.Wait()
	// Both readers have all the output, and the job runs on.
	resp, err := alice.grpc.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: id})
	if err != nil || resp.GetState() != jobworkerv1pb.JobState_JOB_STATE_RUNNING {
		t.Errorf("Status after the readers caught up = %v, %v; want running", resp, err)
	}
	alice.stop(t, id)
	done.Wait()
}

// discardStream is the server end of an output stream whose Sends go nowhere.
type discardStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s discardStream) Context() context.Context            { return s.ctx }
func (discardStream) Send(*jobworkerv1pb.OutputChunk) error { return nil }

// TestStreamAllocs checks that StreamOutput's allocations do not grow with the output: it
// reuses one buffer and one message for every chunk it sends. Measured at go1.27.1, with
// and without -race: 5 allocations per call of 64 chunks; with a new message and buffer
// per chunk, 133.
func TestStreamAllocs(t *testing.T) {
	m := testManager(t)
	const chunks = 64
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	id, err := m.Start(ctx, "alice", []string{"/usr/bin/head", "-c", fmt.Sprint(chunks * grpcChunk), "/dev/zero"})
	if err != nil {
		t.Fatal(err)
	}
	// One read to the end waits for the job to end.
	out, err := m.Output(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, out); err != nil || n != chunks*grpcChunk {
		t.Fatalf("first read: %d bytes, %v; want %d", n, err, chunks*grpcChunk)
	}

	h := &handler{jobs: m, grpcChunk: grpcChunk}
	req := &jobworkerv1pb.StreamOutputRequest{JobId: id}
	stream := discardStream{ctx: context.WithValue(ctx, identityKey{}, identity{user: "alice"})}
	var streamErr error
	allocs := testing.AllocsPerRun(10, func() {
		if err := h.StreamOutput(req, stream); err != nil {
			streamErr = err
		}
	})
	if streamErr != nil {
		t.Fatalf("StreamOutput: %v", streamErr)
	}
	if allocs >= chunks {
		t.Errorf("StreamOutput of %d chunks: %v allocations; want fewer than %d", chunks, allocs, chunks)
	}
}

// discardResponse is an http.ResponseWriter whose body goes nowhere. It has the
// FlushError and SetWriteDeadline methods that serveOutput reaches through
// http.NewResponseController.
type discardResponse struct {
	header http.Header
	status int
	n      int64
}

func (w *discardResponse) Header() http.Header              { return w.header }
func (w *discardResponse) WriteHeader(status int)           { w.status = status }
func (w *discardResponse) FlushError() error                { return nil }
func (w *discardResponse) SetWriteDeadline(time.Time) error { return nil }

func (w *discardResponse) Write(p []byte) (int, error) {
	w.n += int64(len(p))

	return len(p), nil
}

// TestHTTPOutputAllocs is TestStreamAllocs for serveOutput, which reuses one buffer for
// every chunk it writes. It calls the handler directly: a verified chain built by hand
// stands in for the TLS handshake, and discardResponse for net/http's writer, so it
// counts serveOutput's allocations, not net/http's. Measured at go1.27.1, with and
// without -race: 9 allocations per call of 64 chunks; with a new buffer per chunk, 73.
func TestHTTPOutputAllocs(t *testing.T) {
	m := testManager(t)
	const chunks = 64
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	id, err := m.Start(ctx, "alice", []string{"/usr/bin/head", "-c", fmt.Sprint(chunks * httpChunk), "/dev/zero"})
	if err != nil {
		t.Fatal(err)
	}
	// One read to the end waits for the job to end.
	out, err := m.Output(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, out); err != nil || n != chunks*httpChunk {
		t.Fatalf("first read: %d bytes, %v; want %d", n, err, chunks*httpChunk)
	}

	h := &handler{jobs: m, httpStreams: make(chan struct{}, 1), writeTimeout: hangGuard, httpChunk: httpChunk}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "/v1/jobs/"+id+"/output", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetPathValue("id", id)
	leaf := &x509.Certificate{
		Subject:  pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"user"}},
		NotAfter: time.Now().Add(time.Hour),
	}
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}
	w := &discardResponse{header: make(http.Header)}
	allocs := testing.AllocsPerRun(10, func() {
		clear(w.header)
		w.status, w.n = 0, 0
		h.serveOutput(w, r)
	})
	if w.status != http.StatusOK || w.n != chunks*httpChunk || w.header.Get("Job-Output") != "eof" {
		t.Fatalf("serveOutput: status %d, %d bytes, Job-Output %q; want 200, %d, eof", w.status, w.n, w.header.Get("Job-Output"), chunks*httpChunk)
	}
	if allocs >= chunks {
		t.Errorf("serveOutput of %d chunks: %v allocations; want fewer than %d", chunks, allocs, chunks)
	}
}

// TestStreamLive checks that output too short to fill any buffer reaches the readers
// while the job still runs.
func TestStreamLive(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	grpcAddr, httpAddr := serve(t, New(m, p.server))
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	want := []byte("live\n")
	id := alice.start(t, "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, want))
	defer alice.stop(t, id)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	stream, err := alice.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := stream.Recv()
	if err != nil || !bytes.Equal(chunk.GetData(), want) {
		t.Errorf("gRPC: %q, %v; want %q", chunk.GetData(), err, want)
	}
	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, want) {
		t.Errorf("HTTP: %q, %v; want %q", got, err, want)
	}
}

// TestDataLoss streams over HTTP the output of a job that writes past the output cap, and
// checks that the body is exactly the cap, then the data-loss trailer. It skips gRPC,
// where 1 GiB takes minutes under the race detector with one CPU; for gRPC,
// TestGRPCError checks that ErrOutputLost maps to DataLoss.
func TestDataLoss(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 1 GiB")
	}
	m := testManager(t)
	p := newPKI(t)
	grpcAddr, httpAddr := serve(t, New(m, p.server))
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	id := alice.start(t, "/usr/bin/cat", "/dev/zero")
	defer alice.stop(t, id)
	ctx, cancel := context.WithTimeout(context.Background(), 3*hangGuard)
	defer cancel()

	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil || n != outputCap {
		t.Errorf("read %d bytes, then %v; want %d", n, err, outputCap)
	}
	if got := resp.Trailer.Get("Job-Output"); got != "data-loss" {
		t.Errorf("Job-Output trailer = %q; want data-loss", got)
	}
}

func TestHTTPRefusals(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	s := New(m, p.server)
	grpcAddr, httpAddr := serve(t, s)
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	id := alice.start(t, "/usr/bin/true")
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodDelete} {
		resp, err := alice.output(ctx, method, id)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodGet {
			t.Errorf("%s = %s, Allow %q; want 405, Allow GET", method, resp.Status, resp.Header.Get("Allow"))
		}
	}

	// With every stream slot taken, a request is refused; with one free, it is served.
	for range cap(s.h.httpStreams) {
		s.h.httpStreams <- struct{}{}
	}
	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("GET with %d streams = %s; want 503", cap(s.h.httpStreams), resp.Status)
	}
	<-s.h.httpStreams
	resp, err = alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Trailer.Get("Job-Output") != "eof" {
		t.Errorf("GET with a free slot = %s, trailer %q; want 200, eof", resp.Status, resp.Trailer.Get("Job-Output"))
	}
}

// TestHTTPBodyRefused checks that the server closes the connection of a refused request
// with a body as soon as it has sent the response, whether or not the path is routed and
// whether or not the body ever ends. Otherwise net/http reads the rest of the body after
// the handler returns, with no deadline, and the client holds the connection for as long
// as it likes.
func TestHTTPBodyRefused(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	_, httpAddr := serve(t, New(m, p.server))
	cfg := p.user(t, "alice", "user")
	cfg.NextProtos = []string{"http/1.1"}
	dialer := &tls.Dialer{Config: cfg}

	// Each body is cut short, and the client sends nothing more: a Content-Length larger
	// than what is sent, but under the 256 KiB net/http reads after the handler, or a
	// chunked body without its last chunk.
	bodies := map[string]string{
		"sized":   "Content-Length: 1024\r\n\r\nx",
		"chunked": "Transfer-Encoding: chunked\r\n\r\n1\r\nx\r\n",
	}
	paths := map[string]string{
		"output":   "/v1/jobs/" + rand.Text() + "/output",
		"unrouted": "/v1/jobs",
	}
	for pathName, path := range paths {
		for bodyName, body := range bodies {
			t.Run(pathName+"-"+bodyName, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
				defer cancel()
				conn, err := dialer.DialContext(ctx, "tcp", httpAddr)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				// One write, so that the server has all of it in its buffer: whatever it
				// does next, no unread data turns its close into a reset.
				req := "GET " + path + " HTTP/1.1\r\nHost: localhost\r\n" + body
				if _, err := io.WriteString(conn, req); err != nil {
					t.Fatal(err)
				}
				if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
					t.Fatal(err)
				}
				br := bufio.NewReader(conn)
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("read response: %v", err)
				}
				msg, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatalf("read response body: %v", err)
				}
				if resp.StatusCode != http.StatusBadRequest {
					t.Errorf("response = %s, %q; want 400", resp.Status, msg)
				}
				n, err := br.Read(make([]byte, 1))
				switch {
				case errors.Is(err, os.ErrDeadlineExceeded):
					t.Errorf("connection still open 2s after the request (response %s); want EOF", resp.Status)
				case n > 0 || err != io.EOF:
					t.Errorf("after the response: %d bytes, %v; want EOF", n, err)
				}
			})
		}
	}
}

// TestDisconnect checks that a client that goes away while its stream waits for output
// ends the stream on the server: the HTTP stream frees its slot, and the leak check at
// cleanup catches a gRPC handler left behind.
func TestDisconnect(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	s := New(m, p.server)
	grpcAddr, httpAddr := serve(t, s)
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	id := alice.start(t, "/usr/bin/sleep", "1000")
	defer alice.stop(t, id)

	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	stream, err := alice.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.h.httpStreams) != 1 {
		t.Fatalf("%d HTTP streams in progress; want 1", len(s.h.httpStreams))
	}
	cancel()
	resp.Body.Close()
	if _, err := stream.Recv(); status.Code(err) != codes.Canceled {
		t.Errorf("gRPC Recv after cancel = %v; want Canceled", err)
	}
	testutil.WaitFor(t, "the HTTP stream to end", func() bool { return len(s.h.httpStreams) == 0 })
}

// stalledOutput is enough output to fill every buffer between the server and a client
// that stops reading: socket buffers and gRPC's flow-control windows hold a few MiB each.
const stalledOutput = 64 << 20

// TestHTTPWriteDeadline checks that a client that stops reading is dropped once a write
// has waited the write timeout, which frees its stream slot and truncates its body.
func TestHTTPWriteDeadline(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	s := New(m, p.server)
	s.h.writeTimeout = 100 * time.Millisecond
	grpcAddr, httpAddr := serve(t, s)
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	id := alice.start(t, "/usr/bin/head", "-c", fmt.Sprint(stalledOutput), "/dev/zero")
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	testutil.WaitFor(t, "the stalled stream to be dropped", func() bool { return len(s.h.httpStreams) == 0 })
	n, err := io.Copy(io.Discard, resp.Body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || n >= stalledOutput {
		t.Errorf("read %d bytes, then %v; want fewer than %d, then a truncated body", n, err, stalledOutput)
	}
}

// TestHTTPWriteDeadlineRefreshed checks that each write gets a fresh deadline: a stream
// that lasts several times the write timeout, to a client that keeps reading, is served
// whole.
func TestHTTPWriteDeadlineRefreshed(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	s := New(m, p.server)
	s.h.writeTimeout = 100 * time.Millisecond
	grpcAddr, httpAddr := serve(t, s)
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	// A line every 100ms, so the body lasts about 500ms.
	id := alice.start(t, "/bin/sh", "-c", "for i in 1 2 3 4 5 6; do echo $i; sleep 0.1; done")
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if want := "1\n2\n3\n4\n5\n6\n"; err != nil || string(got) != want {
		t.Errorf("body = %q, then %v; want %q", got, err, want)
	}
	if got := resp.Trailer.Get("Job-Output"); got != "eof" {
		t.Errorf("Job-Output trailer = %q; want eof", got)
	}
}

// TestShutdownStalled shuts down a server whose clients stopped reading: after the grace
// period both ports close their connections, so Shutdown returns, and the clients see
// their streams cut short.
func TestShutdownStalled(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	s := New(m, p.server)
	grpcAddr, httpAddr := serve(t, s)
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	id := alice.start(t, "/usr/bin/head", "-c", fmt.Sprint(stalledOutput), "/dev/zero")
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	stream, err := alice.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		t.Fatal(err)
	}
	// The handler is streaming once the first chunk is here.
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Manager Shutdown: %v", err)
	}
	shutCtx, shutCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer shutCancel()
	if err := s.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown = %v; want a deadline exceeded", err)
	}
	if _, err := recvAll(stream); status.Code(err) == codes.OK {
		t.Errorf("gRPC stream after Shutdown ended with %v; want an error", err)
	}
	if n, err := io.Copy(io.Discard, resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("HTTP body after Shutdown: %d bytes, then %v; want a truncated body", n, err)
	}
}

// TestShutdownStreaming shuts down a server with live streams: the Manager's Shutdown
// ends them, so the servers stop gracefully and every stream ends complete.
func TestShutdownStreaming(t *testing.T) {
	m := testManager(t)
	p := newPKI(t)
	s := New(m, p.server)
	grpcAddr, httpAddr := serve(t, s)
	alice := newClient(t, p.user(t, "alice", "user"), grpcAddr, httpAddr)
	want := testutil.Pattern(1 << 20)
	id := alice.start(t, "/usr/bin/tail", "-c", "+1", "-f", testutil.PublicFile(t, want))
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	stream, err := alice.grpc.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	resp, err := alice.output(ctx, http.MethodGet, id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := recvAll(stream); err != nil {
			t.Errorf("gRPC stream ended with %v; want OK", err)
		}
	})
	wg.Go(func() {
		n, err := io.Copy(io.Discard, resp.Body)
		if err != nil || n != int64(len(want)) || resp.Trailer.Get("Job-Output") != "eof" {
			t.Errorf("HTTP: %d bytes, then %v, trailer %q; want %d, eof", n, err, resp.Trailer.Get("Job-Output"), len(want))
		}
	})
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Manager Shutdown: %v", err)
	}
	if err := s.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
	wg.Wait()
}
