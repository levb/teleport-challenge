# Handoff 03a, round 2: review fixes for `internal/tlsconfig` and `cmd/certgen`

Mode: code. Same repo and rules as `03a-tls.md`; do not commit; touch only
`internal/tlsconfig/` and `cmd/certgen/`. The coordinator owns `docs/design.md`.

Since round 1, Lev moved the algorithms to the CNSA 2.0 levels, and the coordinator made
the change in place: `keyExchange` is `tls.SecP384r1MLKEM1024` (ML-KEM-1024 with P-384),
keys and signatures are ML-DSA-87, the tests pin both, and a new row refuses a client
offering only `X25519MLKEM768`. Read the current files before editing.

lieut-data approved with nits (API shape and scope). The crypto review (djb, filippo)
comes after this round.

1. Drop `addr` from `Client`: `Client(certFile, keyFile, serverCAFile string)`. net/http
   and grpc-go fill `ServerName` from the dialed address when it is empty, and a bare
   `tls.Client` with an empty `ServerName` fails closed; the CLI also has two addresses.
   Delete the `SplitHostPort` branch, `TestClientAddr`, and the `addr` const; the test
   handshake sets `ServerName = "localhost"`. Keep the wrong-name row. Say in `Client`'s
   doc that the caller's dialer sets the server name.
2. Drop the hand-rolled serial (`rand.Int`, `math/big`): `x509.CreateCertificate` makes a
   random positive RFC 5280 serial when `SerialNumber` is nil. Update `Issue`'s doc.
3. `Issue` refuses a template without exactly one extended key usage: Go treats a missing
   EKU as any, so a leaf with none passes client verification. The design says leaves
   carry only `serverAuth` or `clientAuth`. Add a test row.
4. Inline `keyParams`: call `mldsa.MLDSA87()` at its one use, and point the "algorithm
   choices" comment at it.
5. Optional: certgen's test re-implements the handshake harness and checks CA keys twice
   (the exact file list already rules out a CA key file); trim if it shortens the test
   without losing a check.

Acceptance as in `03a-tls.md`: `-race -count=3`, gofmt, vet (darwin, linux, windows),
staticcheck clean. Report the diff size and anything skipped and why.
