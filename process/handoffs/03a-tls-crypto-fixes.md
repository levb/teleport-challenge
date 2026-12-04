# Handoff 03a, round 3: crypto review fixes for `internal/tlsconfig` and `cmd/certgen`

Mode: code. Same repo and rules as `03a-tls.md`; do not commit; touch only
`internal/tlsconfig/` and `cmd/certgen/`. The coordinator owns `docs/design.md`.

djb and filippo reviewed the crypto (brief: `03a-tls-crypto-review.md`); both requested
changes. Where they conflicted, Lev took filippo's view: ML-DSA-87 stays (djb argued for
Ed25519), and the composite-signature TODO goes (filippo argues composites should not be
built). Everything below is agreed or uncontested.

## Code

1. Pin the algorithm when loading, not only when minting (filippo 1, djb 4). Today an
   all-ECDSA PKI, or a leaf cert passed as the CA file, loads and handshakes. In `load`,
   require the CA file to be exactly one CERTIFICATE block with `IsCA` set and an
   `*mldsa.PublicKey` of the ML-DSA-87 parameter set, and the same set for the loaded
   cert's key. Fail closed with an error naming the file. Test rows: an ECDSA CA, an ECDSA
   leaf, a leaf used as the CA file, a CA file with two certs.
2. `Issue` builds the certificate instead of copying and validating a caller's template
   (both): today `UnknownExtKeyUsage` smuggles `serverAuth` in, and `ExtraExtensions` can
   add basicConstraints CA:true. Take only what varies: the subject (`pkix.Name`, for CN and
   OUs; the server phase needs empty CN, no OU, and two OUs), DNS names, one
   `x509.ExtKeyUsage` (`serverAuth` or `clientAuth`, else an error), and the validity window.
   Everything else is constant. Shrink `TestIssueExtKeyUsage` to match.
3. Delete the composite-signature TODO at `create`.
4. certgen backdates `NotBefore` by one hour (both), so a peer whose clock is a little
   behind is not refused. Same for `NewCA`'s callers in certgen.

## Tests

5. Check the algorithm on the whole verified chain: `checkMLDSA87` on
   `ConnectionState().VerifiedChains[0]` (leaf and CA), not `PeerCertificates` (leaf only).
6. Each refusal row asserts which side refused (`srv.err` for the server refusing), so a
   client-side error cannot make a server row pass.
7. Server-side tweaks and rows (djb 5): our client refuses a TLS 1.2 server and a server
   offering only classical key exchange; our client refuses a `localhost` serverAuth cert
   issued by the client CA (the design's "a client cert cannot pose as the server").
8. A row that reaches signature verification (djb 2): today "other CA" fails on issuer
   name lookup and never calls `mldsa.Verify`. Add a twin CA with the same subject as the
   client CA and a different key, and assert on the verification error, not "unknown
   authority".
9. A row proving `NewCA`'s CA can sign only leaves (filippo 4): a cert issued under a leaf
   is refused.

## Skipped (worse is better)

`-force` writing into a temp directory and renaming (a crash already fails closed), and
disabling session tickets (filippo verified resumption keeps the PQ key exchange and the
verified chains).

## Acceptance

As in `03a-tls.md`: `-race -count=3` on both machines, gofmt, vet (darwin, linux, windows),
staticcheck clean. Report the diff size and anything skipped and why.
