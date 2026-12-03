// Command certgen creates the development CAs and certificates for worker-server and worker
// in certs/dev/: a server CA and a client CA, the server cert for localhost, and client
// certs for admin (role admin), alice and bob (role user). It discards the CA keys, so no
// cert can be added to the set later; run it again with -force to make a new set.
package main

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/levb/job-worker/tlsconfig"
)

// TODO: Add configuration system.
// Consider using a CLI library to support both environment variables and reasonable
// default values, for example https://github.com/alecthomas/kingpin
const certDir = "certs/dev"

// validity is how long the CAs and certs are valid from now.
const validity = 30 * 24 * time.Hour

// backdate is how far before now they become valid, so a peer whose clock is a little behind
// does not refuse them.
const backdate = time.Hour

func main() {
	force := flag.Bool("force", false, "overwrite the files in an existing "+certDir)
	flag.Parse()
	if err := run(certDir, *force); err != nil {
		fmt.Fprintln(os.Stderr, "certgen:", err)
		os.Exit(1)
	}
}

func run(dir string, force bool) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	err := os.Mkdir(dir, 0o700)
	switch {
	case errors.Is(err, fs.ErrExist) && force:
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	case errors.Is(err, fs.ErrExist):
		return fmt.Errorf("%s exists; pass -force to overwrite its files", dir)
	case err != nil:
		return err
	}

	now := time.Now()
	notBefore, notAfter := now.Add(-backdate), now.Add(validity)
	serverCA, err := tlsconfig.NewCA("job-worker server CA", notBefore, notAfter)
	if err != nil {
		return err
	}
	clientCA, err := tlsconfig.NewCA("job-worker client CA", notBefore, notAfter)
	if err != nil {
		return err
	}
	if err := writeFile(dir, "server-ca.crt", serverCA.CertPEM, 0o644); err != nil {
		return err
	}
	if err := writeFile(dir, "client-ca.crt", clientCA.CertPEM, 0o644); err != nil {
		return err
	}

	leaves := []struct {
		name     string
		ca       *tlsconfig.CA
		ou       []string
		usage    x509.ExtKeyUsage
		dnsNames []string
	}{
		{"server", serverCA, nil, x509.ExtKeyUsageServerAuth, []string{"localhost"}},
		{"admin", clientCA, []string{"admin"}, x509.ExtKeyUsageClientAuth, nil},
		{"alice", clientCA, []string{"user"}, x509.ExtKeyUsageClientAuth, nil},
		{"bob", clientCA, []string{"user"}, x509.ExtKeyUsageClientAuth, nil},
	}
	for _, l := range leaves {
		subject := pkix.Name{CommonName: l.name, OrganizationalUnit: l.ou}
		certPEM, keyPEM, err := l.ca.Issue(subject, l.dnsNames, l.usage, notBefore, notAfter)
		if err != nil {
			return err
		}
		if err := writeFile(dir, l.name+".crt", certPEM, 0o644); err != nil {
			return err
		}
		if err := writeFile(dir, l.name+".key", keyPEM, 0o600); err != nil {
			return err
		}
	}

	return nil
}

// writeFile creates dir/name with perm, replacing any file there: rewriting an existing
// file in place would keep its old, possibly wider, mode.
func writeFile(dir, name string, data []byte, perm os.FileMode) error {
	name = filepath.Join(dir, name)
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()

		return err
	}

	return f.Close()
}
