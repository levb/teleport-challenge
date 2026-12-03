// Package tlsconfig builds the mutual TLS configs of the server and the CLI, and mints the
// certificates they use, for cmd/certgen and tests.
//
// Both ends are post-quantum: ML-DSA-87 certificates and handshake signatures, and
// SecP384r1MLKEM1024 key exchange, over TLS 1.3 only. NextProtos (the ALPN list) is left
// unset: grpc-go's credentials add "h2", and net/http's server adds "http/1.1".
package tlsconfig

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// We use the largest ML-KEM and ML-DSA parameter sets, since handshake cost does not matter
// here. They are chosen in keyExchange (ML-KEM) and in create and checkKey (ML-DSA).

// keyExchange is the only key exchange either end accepts. It is a hybrid of ML-KEM-1024
// (post-quantum) and ECDH on P-384 (classical), so an attacker must break both. It is the
// only Go group that pairs ML-KEM-1024 with an elliptic curve. There is no classical-only
// fallback, since we control both ends.
const keyExchange = tls.SecP384r1MLKEM1024

// Server returns a config that presents the cert in certFile and keyFile and requires a
// client cert signed by the CA in clientCAFile.
func Server(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	cfg, pool, err := load(certFile, keyFile, clientCAFile)
	if err != nil {
		return nil, err
	}
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.ClientCAs = pool

	return cfg, nil
}

// Client returns a config that presents the cert in certFile and keyFile and accepts only a
// server cert signed by the CA in serverCAFile. It leaves ServerName empty: net/http and
// grpc-go set it from the address they dial. A handshake with no ServerName fails.
func Client(certFile, keyFile, serverCAFile string) (*tls.Config, error) {
	cfg, pool, err := load(certFile, keyFile, serverCAFile)
	if err != nil {
		return nil, err
	}
	cfg.RootCAs = pool

	return cfg, nil
}

// load returns the config settings both ends share, and a pool holding the CA that the
// peer's cert must chain to. It refuses our key or the CA's key unless it is ML-DSA-87,
// refuses a CA that allows intermediates, and returns a config that refuses a peer whose
// leaf key is not ML-DSA-87. Every cert in a chain we accept is then the CA or the leaf, so
// ML-DSA-87 is enforced on all of them, not only on what we mint.
func load(certFile, keyFile, caFile string) (*tls.Config, *x509.CertPool, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := readKey(keyFile)
	if err != nil {
		return nil, nil, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("loading %s and %s: %w", certFile, keyFile, err)
	}
	if err := checkKey(cert.Leaf.PublicKey); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", certFile, err)
	}
	ca, err := loadCA(caFile)
	if err != nil {
		return nil, nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)

	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{keyExchange},
		Certificates:     []tls.Certificate{cert},
		VerifyConnection: checkPeer,
	}, pool, nil
}

// checkPeer refuses a peer whose verified leaf key is not ML-DSA-87. loadCA checks the CA's
// own key, but the CA can still sign a leaf for any kind of key. crypto/tls calls checkPeer
// on every handshake: after verifying the chain on a full one, and on a resumed one after
// checking the chain from the session ticket against the current time and the trusted CA.
func checkPeer(cs tls.ConnectionState) error {
	if len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 {
		return errors.New("peer certificate: no verified chain")
	}
	if err := checkKey(cs.VerifiedChains[0][0].PublicKey); err != nil {
		return fmt.Errorf("peer certificate: %w", err)
	}

	return nil
}

// loadCA returns the certificate in name, which must hold exactly one: a CA with an
// ML-DSA-87 key that allows no intermediates (path length 0). checkPeer checks only the
// leaf, so an intermediate with another kind of key would otherwise go unchecked.
func loadCA(name string) (*x509.Certificate, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, fmt.Errorf("%s: want exactly one PEM certificate", name)
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if !ca.IsCA {
		return nil, fmt.Errorf("%s: not a CA certificate", name)
	}
	if err := checkKey(ca.PublicKey); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if !ca.MaxPathLenZero {
		return nil, fmt.Errorf("%s: CA allows intermediates; want path length 0", name)
	}

	return ca, nil
}

// checkKey reports an error unless pub is an ML-DSA-87 public key.
func checkKey(pub crypto.PublicKey) error {
	k, ok := pub.(*mldsa.PublicKey)
	if !ok {
		return fmt.Errorf("public key is %T; want ML-DSA-87", pub)
	}
	if k.Parameters() != mldsa.MLDSA87() {
		return fmt.Errorf("public key is %v; want ML-DSA-87", k.Parameters())
	}

	return nil
}

// readKey reads a private key file, refusing one with any group or other permission bits.
// It checks the mode of the file it has open, not of the path, so the file cannot be
// swapped between the check and the read.
func readKey(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// TODO: Windows reports mode 0666 for any writable file, so this refuses every key
	// there. A Windows CLI would check the file's ACL instead.
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("key file %s has mode %#o, open to group or others; run chmod 600 %s", name, perm, name)
	}

	return io.ReadAll(f)
}

// CA is a certificate authority that signs leaf certs. Its key exists only in memory.
type CA struct {
	// CertPEM is the CA's certificate, PEM-encoded.
	CertPEM []byte

	cert *x509.Certificate
	key  *mldsa.PrivateKey
}

// NewCA returns a new self-signed CA named cn, valid from notBefore to notAfter, that can
// sign only leaf certs.
func NewCA(cn string, notBefore, notAfter time.Time) (*CA, error) {
	cert, key, err := create(&x509.Certificate{
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("creating CA %q: %w", cn, err)
	}

	return &CA{CertPEM: encodeCert(cert), cert: cert, key: key}, nil
}

// Issue returns a new key and a leaf cert for it signed by ca, both PEM-encoded. The cert
// carries subject (its CN and OUs are the identity), dnsNames, and the validity window.
// usage must be x509.ExtKeyUsageServerAuth or x509.ExtKeyUsageClientAuth, and is the cert's
// only extended key usage. Every other field is fixed.
func (ca *CA) Issue(subject pkix.Name, dnsNames []string, usage x509.ExtKeyUsage, notBefore, notAfter time.Time) (certPEM, keyPEM []byte, err error) {
	if usage != x509.ExtKeyUsageServerAuth && usage != x509.ExtKeyUsageClientAuth {
		return nil, nil, fmt.Errorf("issuing %q: extended key usage %v; want serverAuth or clientAuth", subject.CommonName, usage)
	}
	cert, key, err := create(&x509.Certificate{
		Subject:               subject,
		DNSNames:              dnsNames,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		BasicConstraintsValid: true,
	}, ca.cert, ca.key)
	if err != nil {
		return nil, nil, fmt.Errorf("issuing %q: %w", subject.CommonName, err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("issuing %q: %w", subject.CommonName, err)
	}

	return encodeCert(cert), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// create makes a new ML-DSA-87 key and a cert for it from template, with a random serial
// number, signed by parentKey, or self-signed if parent is nil.
func create(template, parent *x509.Certificate, parentKey *mldsa.PrivateKey) (*x509.Certificate, *mldsa.PrivateKey, error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return nil, nil, err
	}
	if parent == nil {
		parent, parentKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key.PublicKey(), parentKey)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}

	return cert, key, nil
}

func encodeCert(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}
