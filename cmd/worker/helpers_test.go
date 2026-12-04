package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/levb/job-worker/tlsconfig"
)

// hangGuard bounds every wait in these tests; nothing waits on it to synchronize.
const hangGuard = 20 * time.Second

// pki is a server CA, a client CA, and a directory that holds server-ca.crt,
// client-ca.crt, and alice.crt and alice.key, for alice in role user: the CLI's certDir.
type pki struct {
	dir                string
	serverCA, clientCA *tlsconfig.CA // to mint more certs
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	p := &pki{dir: t.TempDir(), serverCA: newCA(t, "server CA"), clientCA: newCA(t, "client CA")}
	writeFile(t, p.dir, "server-ca.crt", p.serverCA.CertPEM, 0o644)
	writeFile(t, p.dir, "client-ca.crt", p.clientCA.CertPEM, 0o644)
	issue(t, p.dir, p.clientCA, "alice", "user", x509.ExtKeyUsageClientAuth)

	return p
}

// server returns a server config that presents a new cert from issuer for dnsNames and
// requires a client cert from p's client CA.
func (p *pki) server(t *testing.T, issuer *tlsconfig.CA, dnsNames ...string) *tls.Config {
	t.Helper()
	cert, key := issue(t, t.TempDir(), issuer, "server", "", x509.ExtKeyUsageServerAuth, dnsNames...)
	cfg, err := tlsconfig.Server(cert, key, filepath.Join(p.dir, "client-ca.crt"))
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func newCA(t *testing.T, cn string) *tlsconfig.CA {
	t.Helper()
	ca, err := tlsconfig.NewCA(cn, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	return ca
}

// writeFile writes data to dir/name with mode perm, whatever the umask, and returns its
// path.
func writeFile(t *testing.T, dir, name string, data []byte, perm os.FileMode) string {
	t.Helper()
	name = filepath.Join(dir, name)
	if err := os.WriteFile(name, data, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, perm); err != nil {
		t.Fatal(err)
	}

	return name
}

// issue mints a cert from ca for cn in role ou, if set, with usage and dnsNames, valid for
// the next hour, and writes it to dir as cn.crt, and its key as cn.key, 0600.
func issue(t *testing.T, dir string, ca *tlsconfig.CA, cn, ou string, usage x509.ExtKeyUsage, dnsNames ...string) (certFile, keyFile string) {
	t.Helper()
	var ous []string
	if ou != "" {
		ous = []string{ou}
	}
	certPEM, keyPEM, err := ca.Issue(pkix.Name{CommonName: cn, OrganizationalUnit: ous}, dnsNames, usage, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	return writeFile(t, dir, cn+".crt", certPEM, 0o644), writeFile(t, dir, cn+".key", keyPEM, 0o600)
}

// fail runs the CLI with args against grpcAddr and httpAddr, with the certs in certDir,
// and returns its line on stderr. The CLI must exit 1 before ctx ends (logs has no
// deadline of its own), print nothing on stdout, and print one line on stderr that holds
// each of want.
func fail(t *testing.T, ctx context.Context, grpcAddr, httpAddr, certDir string, args []string, want ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(ctx, grpcAddr, httpAddr, certDir, args, &stdout, &stderr)
	if ctx.Err() != nil {
		t.Fatalf("worker %q still running at the hang guard; stderr %q", args, stderr.Bytes())
	}
	if code != 1 || stdout.Len() > 0 {
		t.Errorf("worker %q = exit %d, stdout %q; want exit 1, nothing on stdout", args, code, stdout.Bytes())
	}
	checkLine(t, stderr.Bytes(), want...)

	return stderr.String()
}

// checkLine checks that stderr is one line, with no control characters, that holds each
// of want.
func checkLine(t *testing.T, stderr []byte, want ...string) {
	t.Helper()
	line, ok := strings.CutSuffix(string(stderr), "\n")
	if !ok || line == "" || strings.ContainsFunc(line, unicode.IsControl) {
		t.Errorf("stderr %q; want one line with no control characters", stderr)

		return
	}
	for _, w := range want {
		if !strings.Contains(line, w) {
			t.Errorf("stderr %q; want it to name %q", stderr, w)
		}
	}
}
