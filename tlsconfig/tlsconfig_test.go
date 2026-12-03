package tlsconfig

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hangGuard bounds every network wait in these tests.
const hangGuard = 20 * time.Second

// files is a PEM cert (or chain) and key written to disk.
type files struct{ cert, key string }

func newCA(t *testing.T, cn string) *CA {
	t.Helper()
	now := time.Now()
	ca, err := NewCA(cn, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	return ca
}

func writeFile(t *testing.T, name string, data []byte, perm os.FileMode) string {
	t.Helper()
	name = filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(name, data, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, perm); err != nil { // WriteFile's mode is subject to umask
		t.Fatal(err)
	}

	return name
}

// issue mints a leaf from ca and writes it to disk.
func issue(t *testing.T, ca *CA, cn, ou string, usage x509.ExtKeyUsage, dnsNames []string, notBefore, notAfter time.Time) files {
	t.Helper()
	var ous []string
	if ou != "" {
		ous = []string{ou}
	}
	certPEM, keyPEM, err := ca.Issue(pkix.Name{CommonName: cn, OrganizationalUnit: ous}, dnsNames, usage, notBefore, notAfter)
	if err != nil {
		t.Fatal(err)
	}

	return files{writeFile(t, cn+".crt", certPEM, 0o644), writeFile(t, cn+".key", keyPEM, 0o600)}
}

// issueUnder mints a client cert from ca, which is not a trusted root, and writes it to
// disk followed by ca's cert, so the server can try to build a chain through ca.
func issueUnder(t *testing.T, ca *CA, cn string) files {
	t.Helper()
	now := time.Now()
	certPEM, keyPEM, err := ca.Issue(pkix.Name{CommonName: cn, OrganizationalUnit: []string{"admin"}}, nil, x509.ExtKeyUsageClientAuth, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	chain := append(certPEM, ca.CertPEM...)

	return files{writeFile(t, cn+".crt", chain, 0o644), writeFile(t, cn+".key", keyPEM, 0o600)}
}

// signers returns a leaf and an intermediate CA, both issued by parent, each wrapped as a
// CA so it can sign client certs. The server must refuse those certs: a leaf may not sign,
// and parent allows no intermediates.
func signers(t *testing.T, parent *CA) (leaf, intermediate *CA) {
	t.Helper()
	now := time.Now()
	certPEM, keyPEM, err := parent.Issue(pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"user"}}, nil, x509.ExtKeyUsageClientAuth, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	certBlock, _ := pem.Decode(certPEM)
	keyBlock, _ := pem.Decode(keyPEM)
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	leaf = &CA{CertPEM: certPEM, cert: cert, key: key.(*mldsa.PrivateKey)}

	icert, ikey, err := create(&x509.Certificate{
		Subject:               pkix.Name{CommonName: "intermediate CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}, parent.cert, parent.key)
	if err != nil {
		t.Fatal(err)
	}

	return leaf, &CA{CertPEM: encodeCert(icert), cert: icert, key: ikey}
}

// foreignLeaf returns a leaf for key (any algorithm), signed by ca, with the fields
// ca.Issue sets. Only someone holding ca's key, or a buggy Issue, could make such a cert.
func foreignLeaf(t *testing.T, ca *CA, key crypto.Signer, cn, ou string, usage x509.ExtKeyUsage, dnsNames []string) tls.Certificate {
	t.Helper()
	var ous []string
	if ou != "" {
		ous = []string{ou}
	}
	now := time.Now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		Subject:               pkix.Name{CommonName: cn, OrganizationalUnit: ous},
		DNSNames:              dnsNames,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		BasicConstraintsValid: true,
	}, ca.cert, key.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// result is one side's view of a handshake.
type result struct {
	state tls.ConnectionState
	err   error
}

// handshake connects client to server over loopback and returns each side's view. On
// success the server writes a byte and the client reads it: in TLS 1.3 the client's
// Handshake returns before the server has checked the client cert, and a rejection reaches
// the client only on its first read.
func handshake(t *testing.T, server, client *tls.Config) (srv, cli result) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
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
		err = tc.Handshake()
		if err == nil {
			_, err = tc.Write([]byte("x"))
		}
		done <- result{tc.ConnectionState(), err}
	}()

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(hangGuard))
	tc := tls.Client(c, client)
	err = tc.Handshake()
	if err == nil {
		_, err = io.ReadFull(tc, make([]byte, 1))
	}
	cli = result{tc.ConnectionState(), err}
	tc.Close() // so a server still waiting on us fails now, not at hangGuard

	return <-done, cli
}

func TestHandshake(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	serverAuth, clientAuth := x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth
	serverCA := newCA(t, "server CA")
	clientCA := newCA(t, "client CA")
	otherCA := newCA(t, "other CA")
	twinCA := newCA(t, "client CA") // same subject as clientCA, another key
	serverCAFile := writeFile(t, "server-ca.crt", serverCA.CertPEM, 0o644)
	clientCAFile := writeFile(t, "client-ca.crt", clientCA.CertPEM, 0o644)
	leafSigner, intermediate := signers(t, clientCA)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mldsa44Key, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	// Only someone holding a CA key could mint these. load refuses them as our own cert, so
	// a row presents one by swapping it into a config after a good cert has loaded.
	present := func(cert tls.Certificate) func(*tls.Config) {
		return func(c *tls.Config) { c.Certificates = []tls.Certificate{cert} }
	}
	ecdsaAlice := foreignLeaf(t, clientCA, ecKey, "alice", "user", clientAuth, nil)
	mldsa44Alice := foreignLeaf(t, clientCA, mldsa44Key, "alice", "user", clientAuth, nil)
	ecdsaServer := foreignLeaf(t, serverCA, ecKey, "server", "", serverAuth, []string{"localhost"})
	mldsa44Server := foreignLeaf(t, serverCA, mldsa44Key, "server", "", serverAuth, []string{"localhost"})

	server := issue(t, serverCA, "server", "", serverAuth, []string{"localhost"}, now, now.Add(day))
	alice := issue(t, clientCA, "alice", "user", clientAuth, nil, now, now.Add(day))

	// Go's client does not send a cert whose issuer the server did not list. Other clients
	// may, so a row can force it, to reach the server's own check.
	sendAnyway := func(c *tls.Config) {
		cert := c.Certificates[0]
		c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &cert, nil
		}
	}

	tests := []struct {
		name        string
		server      files
		client      files
		tweakServer func(*tls.Config) // if set
		tweakClient func(*tls.Config) // if set
		refuser     string            // the side that refuses: "server" or "client"; "" for success
		wantErr     string            // in the refuser's error
	}{
		{
			name:   "ok",
			server: server,
			client: alice,
		},
		{
			name:        "client-cert-from-other-ca",
			server:      server,
			client:      issue(t, otherCA, "mallory", "admin", clientAuth, nil, now, now.Add(day)),
			tweakClient: sendAnyway,
			refuser:     "server",
			wantErr:     "certificate signed by unknown authority",
		},
		{
			// Same issuer name, so the server gets as far as checking the ML-DSA signature.
			name:    "client-cert-from-twin-ca",
			server:  server,
			client:  issue(t, twinCA, "mallory", "admin", clientAuth, nil, now, now.Add(day)),
			refuser: "server",
			wantErr: "ML-DSA verification failure",
		},
		{
			name:    "client-cert-under-leaf",
			server:  server,
			client:  issueUnder(t, leafSigner, "mallory"),
			refuser: "server",
			wantErr: "parent certificate cannot sign this kind of certificate",
		},
		{
			name:    "client-cert-under-intermediate",
			server:  server,
			client:  issueUnder(t, intermediate, "mallory"),
			refuser: "server",
			wantErr: "too many intermediates for path length constraint",
		},
		{
			name:    "client-cert-expired",
			server:  server,
			client:  issue(t, clientCA, "alice", "user", clientAuth, nil, now.Add(-2*day), now.Add(-day)),
			refuser: "server",
			wantErr: "certificate has expired",
		},
		{
			name:    "client-cert-serverauth-only",
			server:  server,
			client:  issue(t, clientCA, "alice", "user", serverAuth, nil, now, now.Add(day)),
			refuser: "server",
			wantErr: "incompatible key usage",
		},
		{
			name:        "no-client-cert",
			server:      server,
			client:      alice,
			tweakClient: func(c *tls.Config) { c.Certificates = nil },
			refuser:     "server",
			wantErr:     "client didn't provide a certificate",
		},
		{
			name:   "client-tls12",
			server: server,
			client: alice,
			tweakClient: func(c *tls.Config) {
				c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
				c.CurvePreferences = nil // ours is TLS 1.3 only
			},
			refuser: "server",
			wantErr: "client offered only unsupported versions",
		},
		{
			name:        "client-cert-ecdsa-leaf",
			server:      server,
			client:      alice,
			tweakClient: present(ecdsaAlice),
			refuser:     "server",
			wantErr:     "want ML-DSA-87",
		},
		{
			name:        "client-cert-mldsa44-leaf",
			server:      server,
			client:      alice,
			tweakClient: present(mldsa44Alice),
			refuser:     "server",
			wantErr:     "want ML-DSA-87",
		},
		{
			// Every key exchange Go implements, as of go1.27.1, but ours.
			name:   "client-other-key-exchanges",
			server: server,
			client: alice,
			tweakClient: func(c *tls.Config) {
				c.CurvePreferences = []tls.CurveID{
					tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521,
					tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.MLKEM1024,
				}
			},
			refuser: "server",
			wantErr: "no key exchanges supported by both client and server",
		},
		{
			name:        "no-server-name",
			server:      server,
			client:      alice,
			tweakClient: func(c *tls.Config) { c.ServerName = "" },
			refuser:     "client",
			wantErr:     "either ServerName or InsecureSkipVerify must be specified",
		},
		{
			name:    "server-cert-wrong-name",
			server:  issue(t, serverCA, "server", "", serverAuth, []string{"example.com"}, now, now.Add(day)),
			client:  alice,
			refuser: "client",
			wantErr: "certificate is valid for example.com, not localhost",
		},
		{
			name:        "server-cert-ecdsa-leaf",
			server:      server,
			client:      alice,
			tweakServer: present(ecdsaServer),
			refuser:     "client",
			wantErr:     "want ML-DSA-87",
		},
		{
			name:        "server-cert-mldsa44-leaf",
			server:      server,
			client:      alice,
			tweakServer: present(mldsa44Server),
			refuser:     "client",
			wantErr:     "want ML-DSA-87",
		},
		{
			// A client cert cannot pose as the server: separate CAs.
			name:    "server-cert-from-client-ca",
			server:  issue(t, clientCA, "server", "", serverAuth, []string{"localhost"}, now, now.Add(day)),
			client:  alice,
			refuser: "client",
			wantErr: "certificate signed by unknown authority",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scfg, err := Server(tt.server.cert, tt.server.key, clientCAFile)
			if err != nil {
				t.Fatal(err)
			}
			ccfg, err := Client(tt.client.cert, tt.client.key, serverCAFile)
			if err != nil {
				t.Fatal(err)
			}
			ccfg.ServerName = "localhost" // as the caller's dialer does
			if tt.tweakServer != nil {
				tt.tweakServer(scfg)
			}
			if tt.tweakClient != nil {
				tt.tweakClient(ccfg)
			}
			srv, cli := handshake(t, scfg, ccfg)
			switch tt.refuser {
			case "server", "client":
				err := srv.err
				if tt.refuser == "client" {
					err = cli.err
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("%s error = %v; want %q (other side: %v)", tt.refuser, err, tt.wantErr, errors.Join(srv.err, cli.err))
				}

				return
			}
			if err := errors.Join(srv.err, cli.err); err != nil {
				t.Fatalf("handshake: %v", err)
			}
			for _, side := range []struct {
				name  string
				state tls.ConnectionState
			}{{"server", srv.state}, {"client", cli.state}} {
				if got, want := side.state.Version, uint16(tls.VersionTLS13); got != want {
					t.Errorf("%s: version = %#x; want %#x", side.name, got, want)
				}
				if got, want := side.state.CurveID, tls.SecP384r1MLKEM1024; got != want {
					t.Errorf("%s: key exchange = %v; want %v", side.name, got, want)
				}
				if err := checkMLDSA87(side.state.VerifiedChains); err != nil {
					t.Errorf("%s: verified chain: %v", side.name, err)
				}
			}
		})
	}
}

// checkMLDSA87 reports an error unless chains is one chain of a leaf and its CA, each with
// an ML-DSA-87 key and signature.
func checkMLDSA87(chains [][]*x509.Certificate) error {
	if len(chains) != 1 || len(chains[0]) != 2 {
		return fmt.Errorf("got %d chains; want one of a leaf and its CA", len(chains))
	}
	for _, c := range chains[0] {
		if c.SignatureAlgorithm != x509.MLDSA87 {
			return fmt.Errorf("%q: signature algorithm %v; want %v", c.Subject.CommonName, c.SignatureAlgorithm, x509.MLDSA87)
		}
		pub, ok := c.PublicKey.(*mldsa.PublicKey)
		if !ok || pub.Parameters() != mldsa.MLDSA87() {
			return fmt.Errorf("%q: public key %T; want ML-DSA-87", c.Subject.CommonName, c.PublicKey)
		}
	}

	return nil
}

// selfSignedCA returns a PEM CA cert for key, made without this package. It sets no path
// length, so the CA allows intermediates.
func selfSignedCA(t *testing.T, key crypto.Signer) []byte {
	t.Helper()
	now := time.Now()
	tmpl := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "client CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestLoadPinsAlgorithm(t *testing.T) {
	now := time.Now()
	clientCA := newCA(t, "client CA")
	serverCA := newCA(t, "server CA")
	caFile := writeFile(t, "client-ca.crt", clientCA.CertPEM, 0o644)
	alice := issue(t, clientCA, "alice", "user", x509.ExtKeyUsageClientAuth, nil, now, now.Add(time.Hour))

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mldsa65Key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	mldsa87Key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	ecLeafDER := foreignLeaf(t, clientCA, ecKey, "alice", "user", x509.ExtKeyUsageClientAuth, nil).Certificate[0]
	ecKeyDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecLeaf := files{
		writeFile(t, "ec.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ecLeafDER}), 0o644),
		writeFile(t, "ec.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecKeyDER}), 0o600),
	}

	ecCA := writeFile(t, "ec-ca.crt", selfSignedCA(t, ecKey), 0o644)
	mldsa65CA := writeFile(t, "65-ca.crt", selfSignedCA(t, mldsa65Key), 0o644)
	openCA := writeFile(t, "open-ca.crt", selfSignedCA(t, mldsa87Key), 0o644)
	twoCAs := writeFile(t, "two.crt", append(clientCA.CertPEM, serverCA.CertPEM...), 0o644)
	tests := []struct {
		name     string
		pair     files
		ca       string
		wantErr  string // "" for success
		wantFile string // named in the error
	}{
		{"ok", alice, caFile, "", ""},
		{"ecdsa-ca", alice, ecCA, "want ML-DSA-87", ecCA},
		{"mldsa65-ca", alice, mldsa65CA, "want ML-DSA-87", mldsa65CA},
		{"ca-allows-intermediates", alice, openCA, "CA allows intermediates", openCA},
		{"ecdsa-leaf", ecLeaf, caFile, "want ML-DSA-87", ecLeaf.cert},
		{"leaf-as-ca", alice, alice.cert, "not a CA certificate", alice.cert},
		{"two-certs-in-ca", alice, twoCAs, "want exactly one PEM certificate", twoCAs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Server(tt.pair.cert, tt.pair.key, tt.ca)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Server: %v", err)
				}

				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), tt.wantFile) {
				t.Fatalf("Server error = %v; want %q naming %s", err, tt.wantErr, tt.wantFile)
			}
		})
	}
}

func TestKeyFileMode(t *testing.T) {
	now := time.Now()
	ca := newCA(t, "client CA")
	caFile := writeFile(t, "ca.crt", ca.CertPEM, 0o644)
	certPEM, keyPEM, err := ca.Issue(pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"user"}}, nil, x509.ExtKeyUsageClientAuth, now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	certFile := writeFile(t, "alice.crt", certPEM, 0o644)

	tests := []struct {
		name string
		perm os.FileMode
		ok   bool
	}{
		{"0600", 0o600, true},
		{"0400", 0o400, true},
		{"0640", 0o640, false},
		{"0604", 0o604, false},
		{"0620", 0o620, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keyFile := writeFile(t, "alice.key", keyPEM, tt.perm)
			_, err := Client(certFile, keyFile, caFile)
			if tt.ok {
				if err != nil {
					t.Fatalf("Client with key mode %#o: %v", tt.perm, err)
				}

				return
			}
			if err == nil {
				t.Fatalf("Client with key mode %#o succeeded; want an error", tt.perm)
			}
			for _, want := range []string{keyFile, fmt.Sprintf("%#o", tt.perm), "chmod 600"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

func TestIssueExtKeyUsage(t *testing.T) {
	ca := newCA(t, "client CA")
	now := time.Now()
	tests := []struct {
		name  string
		usage x509.ExtKeyUsage
		ok    bool
	}{
		{"client-auth", x509.ExtKeyUsageClientAuth, true},
		{"server-auth", x509.ExtKeyUsageServerAuth, true},
		{"any", x509.ExtKeyUsageAny, false}, // also the zero value; Go's verifier accepts it for every use
		{"code-signing", x509.ExtKeyUsageCodeSigning, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := ca.Issue(pkix.Name{CommonName: "alice"}, nil, tt.usage, now, now.Add(time.Hour))
			if gotOK := err == nil; gotOK != tt.ok {
				t.Fatalf("Issue with EKU %v: err = %v; want ok = %v", tt.usage, err, tt.ok)
			}
		})
	}
}
