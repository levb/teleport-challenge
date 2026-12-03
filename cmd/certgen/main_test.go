package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/levb/job-worker/tlsconfig"
)

// hangGuard bounds every network wait in these tests.
const hangGuard = 20 * time.Second

var wantFiles = []string{
	"admin.crt", "admin.key",
	"alice.crt", "alice.key",
	"bob.crt", "bob.key",
	"client-ca.crt",
	"server-ca.crt",
	"server.crt", "server.key",
}

func TestRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs", "dev")
	if err := run(dir, false); err != nil {
		t.Fatal(err)
	}
	checkFiles(t, dir)

	for _, user := range []struct{ name, ou string }{{"admin", "admin"}, {"alice", "user"}, {"bob", "user"}} {
		t.Run(user.name, func(t *testing.T) {
			peer := handshake(t, dir, user.name)
			if got := peer.Subject.CommonName; got != user.name {
				t.Errorf("client CN = %q; want %q", got, user.name)
			}
			if got := peer.Subject.OrganizationalUnit; !slices.Equal(got, []string{user.ou}) {
				t.Errorf("client OU = %q; want [%q]", got, user.ou)
			}
			if age := time.Since(peer.NotBefore); age < backdate-time.Minute {
				t.Errorf("client cert valid from %v ago; want backdated by %v", age, backdate)
			}
		})
	}
}

func TestRunExisting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dev")
	if err := run(dir, false); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "server-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := run(dir, false); err == nil {
		t.Fatal("second run without -force succeeded; want an error")
	}

	// -force must restore the modes, not keep the ones it finds.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "alice.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(dir, true); err != nil {
		t.Fatal(err)
	}
	checkFiles(t, dir)
	after, err := os.ReadFile(filepath.Join(dir, "server-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, after) {
		t.Error("run with -force left server-ca.crt unchanged")
	}
	handshake(t, dir, "alice")
}

// checkFiles checks that dir is 0700 and holds exactly the expected files (so no CA key),
// with each key at 0600.
func checkFiles(t *testing.T, dir string) {
	t.Helper()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("%s mode = %#o; want 0700", dir, got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, wantFiles) {
		t.Fatalf("files = %q; want %q", names, wantFiles)
	}
	for _, name := range names {
		if filepath.Ext(name) != ".key" {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != 0o600 {
			t.Errorf("%s mode = %#o; want 0600", name, got)
		}
	}
}

// handshake connects user to the server over loopback with the certs in dir, and returns
// the client cert the server verified.
func handshake(t *testing.T, dir, user string) *x509.Certificate {
	t.Helper()
	file := func(name string) string { return filepath.Join(dir, name) }
	server, err := tlsconfig.Server(file("server.crt"), file("server.key"), file("client-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := tlsconfig.Client(file(user+".crt"), file(user+".key"), file("server-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	client.ServerName = "localhost" // as the caller's dialer does

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type result struct {
		peer *x509.Certificate
		err  error
	}
	done := make(chan result, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- result{err: err}

			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(hangGuard))
		tc := tls.Server(c, server)
		if err := tc.Handshake(); err != nil {
			done <- result{err: err}

			return
		}
		_, err = tc.Write([]byte("x"))
		done <- result{tc.ConnectionState().PeerCertificates[0], err}
	}()

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(hangGuard))
	tc := tls.Client(c, client)
	_, cerr := io.ReadFull(tc, make([]byte, 1)) // the server's byte: it accepted our cert
	tc.Close()
	r := <-done
	if r.err != nil || cerr != nil {
		t.Fatalf("handshake as %s: server: %v; client: %v", user, r.err, cerr)
	}

	return r.peer
}
