// Package server serves a job.Manager over gRPC, and the output of its jobs over HTTP/1.1
// too, both over mutual TLS. The client certificate is the caller's identity. Any client
// may start jobs; an admin may act on any job, and a user only on its own.
package server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"time"
)

// identity is who a client is, from its certificate.
type identity struct {
	user  string // the certificate's CN
	admin bool   // the role: true if the OU is "admin", false if it is "user"
}

// identify returns the identity in the verified client certificate of cs, and when that
// certificate expires. The CN, which must not be empty, is the user. The role is the
// certificate's only OU, which must be "admin" or "user". It reads the leaf of the
// verified chain, which says what it relies on: that leaf is also PeerCertificates[0],
// but the rest of PeerCertificates is whatever the client sent, unverified. It
// refuses a leaf that has expired since the handshake, since a gRPC connection can live
// longer than the certificate it was opened with.
func identify(cs *tls.ConnectionState) (who identity, notAfter time.Time, err error) {
	if cs == nil || len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 {
		return identity{}, time.Time{}, errors.New("no verified client certificate")
	}
	// TODO: certgen never makes a CA that expires before its leaves, but another CA
	// could. Then use the earliest NotAfter in the chain, here and for stream deadlines.
	leaf := cs.VerifiedChains[0][0]
	cn, ous := leaf.Subject.CommonName, leaf.Subject.OrganizationalUnit
	switch {
	case time.Now().After(leaf.NotAfter):
		return identity{}, time.Time{}, fmt.Errorf("client certificate expired at %v", leaf.NotAfter)
	case cn == "":
		return identity{}, time.Time{}, errors.New("client certificate has no CN")
	case len(ous) != 1:
		return identity{}, time.Time{}, fmt.Errorf("client certificate has %d OUs; want one, admin or user", len(ous))
	case ous[0] != "admin" && ous[0] != "user":
		return identity{}, time.Time{}, fmt.Errorf("client certificate has OU %q; want admin or user", ous[0])
	}

	return identity{user: cn, admin: ous[0] == "admin"}, leaf.NotAfter, nil
}

// mayAccess reports whether who may act on a job of owner: an admin on any job, a user
// only on its own.
func (who identity) mayAccess(owner string) bool {
	return who.admin || who.user == owner
}
