//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"

	"github.com/levb/job-worker/cgroup"
	"github.com/levb/job-worker/job"
	"github.com/levb/job-worker/server"
	"github.com/levb/job-worker/testutil"
)

// testServer is an server, on a job.Manager of its own, that the CLI talks to.
// Its directory also holds bob.crt and bob.key (role user) and admin.crt and admin.key
// (role admin).
type testServer struct {
	*pki
	grpcAddr, httpAddr string
}

// newTestServer skips the test unless it runs as root on cgroup v2, and serves a new
// Manager, on a cgroup root of its own, on two localhost ports. At cleanup it shuts down
// the Manager and then the server, as worker-server does, so that streams in progress end
// first. It fails the test if a job cgroup or a goroutine is left; the goroutine check
// also catches a CLI run that leaves a connection open. Last, it removes the root, killing
// whatever is left in it.
func newTestServer(t *testing.T) *testServer {
	t.Helper()
	testutil.NeedCgroupV2(t)
	testutil.CheckNoLeaks(t)

	p := newPKI(t)
	issue(t, p.dir, p.clientCA, "bob", "user", x509.ExtKeyUsageClientAuth)
	issue(t, p.dir, p.clientCA, "admin", "admin", x509.ExtKeyUsageClientAuth)
	cfg := p.server(t, p.serverCA, "localhost")

	grpcLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		grpcLn.Close()
		t.Fatal(err)
	}
	root := cgroup.DefaultRoot + "-test-" + rand.Text()[:10]
	t.Cleanup(func() { testutil.Purge(t, root) })
	m, err := job.NewManager(root)
	if err != nil {
		grpcLn.Close()
		httpLn.Close()
		t.Fatalf("NewManager: %v", err)
	}
	srv := server.New(m, cfg)
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(grpcLn, httpLn) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("server Shutdown: %v", err)
		}
		if err := <-serveDone; err != nil {
			t.Errorf("Serve: %v", err)
		}
		// Shutdown removes root once no job cgroup is left in it.
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("job cgroups left after Shutdown: %v", err)
		}
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
		defer cancel()
		if err := m.Shutdown(ctx); err != nil {
			t.Errorf("Manager Shutdown: %v", err)
		}
	})
	port := func(ln net.Listener) string { return fmt.Sprint(ln.Addr().(*net.TCPAddr).Port) }
	// Use the host name in the server cert: the CLI takes ServerName from the address.
	return &testServer{pki: p, grpcAddr: "localhost:" + port(grpcLn), httpAddr: "localhost:" + port(httpLn)}
}

// argv returns the CLI's arguments for args run as user.
func argv(user string, args ...string) []string {
	return append([]string{"--user", user}, args...)
}

// cli runs the CLI with args as user, against the server with the certs in s.dir.
func (s *testServer) cli(t *testing.T, ctx context.Context, user string, args ...string) (stdout, stderr []byte, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(ctx, s.grpcAddr, s.httpAddr, s.dir, argv(user, args...), &out, &errOut)

	return out.Bytes(), errOut.Bytes(), code
}
