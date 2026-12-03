package server

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"testing"
	"time"

	"github.com/levb/job-worker/tlsconfig"
)

// newCA returns a CA valid for the next day.
func newCA(t testing.TB, cn string) *tlsconfig.CA {
	t.Helper()
	ca, err := tlsconfig.NewCA(cn, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	return ca
}

// issue returns a client leaf for subject signed by ca, valid for the hour up to notAfter.
func issue(t testing.TB, ca *tlsconfig.CA, subject pkix.Name, notAfter time.Time) *x509.Certificate {
	t.Helper()
	certPEM, _, err := ca.Issue(subject, nil, x509.ExtKeyUsageClientAuth, notAfter.Add(-time.Hour), notAfter)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	return leaf
}

func TestIdentify(t *testing.T) {
	ca := newCA(t, "client CA")
	for _, tt := range []struct {
		name    string
		subject pkix.Name
		want    identity
		wantErr bool
	}{
		{"user", pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"user"}}, identity{user: "alice"}, false},
		{"admin", pkix.Name{CommonName: "root", OrganizationalUnit: []string{"admin"}}, identity{user: "root", admin: true}, false},
		{"empty-CN", pkix.Name{OrganizationalUnit: []string{"admin"}}, identity{}, true},
		{"no-OU", pkix.Name{CommonName: "alice"}, identity{}, true},
		{"two-OUs", pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"user", "admin"}}, identity{}, true},
		{"two-same-OUs", pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"user", "user"}}, identity{}, true},
		{"unknown-OU", pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"root"}}, identity{}, true},
		{"OU-case", pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"Admin"}}, identity{}, true},
		{"empty-OU", pkix.Name{CommonName: "alice", OrganizationalUnit: []string{""}}, identity{}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			leaf := issue(t, ca, tt.subject, time.Now().Add(time.Hour))
			got, notAfter, err := identify(&tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}})
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("identify = %+v, %v; want %+v, error %t", got, err, tt.want, tt.wantErr)
			}
			if err == nil && !notAfter.Equal(leaf.NotAfter) {
				t.Errorf("identify expiry = %v; want %v", notAfter, leaf.NotAfter)
			}
		})
	}
}

// TestIdentifyRefused checks that identify refuses a certificate the client sent that was
// not verified (it reads only the verified chain), and a leaf that has expired since the
// handshake.
func TestIdentifyRefused(t *testing.T) {
	ca := newCA(t, "client CA")
	admin := pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"admin"}}
	leaf := issue(t, ca, admin, time.Now().Add(time.Hour))
	expired := issue(t, ca, admin, time.Now().Add(-time.Minute))
	for _, tt := range []struct {
		name string
		cs   *tls.ConnectionState
	}{
		{"no-connection-state", nil},
		{"no-client-cert", &tls.ConnectionState{}},
		{"empty-chain", &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{}}}},
		{"unverified", &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}},
		{"expired", &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{expired}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, _, err := identify(tt.cs); err == nil {
				t.Errorf("identify = %+v, nil; want an error", got)
			}
		})
	}
}

func TestMayAccess(t *testing.T) {
	for _, tt := range []struct {
		name  string
		who   identity
		owner string
		want  bool
	}{
		{"user-own", identity{user: "alice"}, "alice", true},
		{"user-other", identity{user: "bob"}, "alice", false},
		{"admin-own", identity{user: "admin", admin: true}, "admin", true},
		{"admin-other", identity{user: "admin", admin: true}, "alice", true},
		{"user-named-admin", identity{user: "admin"}, "alice", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.who.mayAccess(tt.owner); got != tt.want {
				t.Errorf("%+v.mayAccess(%q) = %t; want %t", tt.who, tt.owner, got, tt.want)
			}
		})
	}
}
