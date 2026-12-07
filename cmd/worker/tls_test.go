package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/levb/job-worker/tlsconfig"
)

// These tests cover what the CLI decides about TLS: which CA it trusts and which name it
// checks, that a bad file stops it, and how it reports a server it refuses.
// tlsconfig and server test the configs and handshakes themselves.

// tlsCommands returns a command for each connection the CLI makes: gRPC and HTTP. id is a
// job ID that no one has.
func tlsCommands(id string) [][]string {
	return [][]string{
		{"status", id},
		{"logs", "--http", id},
	}
}

// impostor serves TLS handshakes with cfg on a new port, offering the ALPN protocols of
// both of the real server's ports, and returns its address with the host name the CLI
// checks. It closes each connection after the handshake, so a CLI that accepted the cert
// would fail too, but with another error.
func impostor(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	cfg = cfg.Clone()
	cfg.NextProtos = []string{"h2", "http/1.1"}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.SetDeadline(time.Now().Add(hangGuard))
			tls.Server(c, cfg).Handshake()
			c.Close()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
	})

	return fmt.Sprintf("localhost:%d", ln.Addr().(*net.TCPAddr).Port)
}

// TestCLIRefusesServer runs the CLI, as the default user, against servers whose cert is
// valid in every way but one: it is signed by a CA that is not server-ca.crt, or for
// another name than the one the CLI dialed.
func TestCLIRefusesServer(t *testing.T) {
	p := newPKI(t)
	otherCA := newCA(t, "other CA")
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()

	tests := []struct {
		name     string
		issuer   *tlsconfig.CA
		dnsNames []string
		want     string
	}{
		{"signed-by-other-ca", otherCA, []string{"localhost"}, "x509: certificate signed by unknown authority"},
		{"other-name", p.serverCA, []string{"example.com"}, "x509: certificate is valid for example.com, not localhost"},
		// Go checks the name before the signature, so anyone who answers at the address
		// gets the names of their cert into the error.
		{"hostile-name", otherCA, []string{"\x1b[2J\x1b[31mred", "x\nworker: fake"}, "x509: certificate is valid for"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := impostor(t, p.server(t, tt.issuer, tt.dnsNames...))
			for _, cmd := range tlsCommands(rand.Text()) {
				fail(t, ctx, addr, addr, p.dir, cmd, tt.want)
			}
		})
	}
}

// TestCLIRefusesFiles runs the CLI with a file it must refuse, before it dials, and
// checks that the error names the file and the reason. tlsconfig tests the
// reasons; the CLI loads its files in one place for every command. Each test has a
// certDir of its own, where the file it names is the user's.
func TestCLIRefusesFiles(t *testing.T) {
	p := newPKI(t)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	certPEM, err := os.ReadFile(filepath.Join(p.dir, "alice.crt"))
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(p.dir, "alice.key"))
	if err != nil {
		t.Fatal(err)
	}
	serverCAPEM, err := os.ReadFile(filepath.Join(p.dir, "server-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		args []string // before the command
		user string   // whose key is group-readable
		want string
	}{
		{"key-group-readable", nil, "alice", "chmod 600"},
		{"other-user-key-group-readable", []string{"--user", "bob"}, "bob", "chmod 600"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "server-ca.crt", serverCAPEM, 0o644)
			writeFile(t, dir, tt.user+".crt", certPEM, 0o644)
			key0640 := writeFile(t, dir, tt.user+".key", keyPEM, 0o640)
			args := append(tt.args, "status", rand.Text())
			fail(t, ctx, grpcAddr, httpAddr, dir, args, tt.want, key0640)
		})
	}
}
