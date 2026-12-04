# Handoff 03b, round 2: review fixes for the server

Mode: code. Same repo and rules as `03b-server.md`; do not commit. Touch `api/v1/`,
`internal/server/`, `cmd/worker-server/`, and one sentence of `internal/tlsconfig`'s package
doc (item 12). The coordinator owns `docs/design.md`.

kozlovic requested changes; lieut-data and filippo approved with nits. Reviews:
`03b-server-review.md`. Merged and ranked; keep Lev's bar from `03b-server.md`.

## Must

1. A GET with a request body never notices the client leaving (kozlovic, reproduced):
   net/http cancels `r.Context()` on disconnect only after reading the body to EOF, so a
   handler parked on a silent job holds its stream slot forever; 256 such requests lock
   everyone out. Refuse a body before anything else: `r.ContentLength != 0` (-1 for
   chunked) is 400. Add a TestHTTPRefusals row.
2. Nothing tests what the real ports negotiate (filippo): stripping `CurvePreferences` and
   `MinVersion` in `New` passes every test. Add a positive check per port (HTTP:
   `resp.TLS` version TLS 1.3, curve `SecP384r1MLKEM1024`, ALPN `http/1.1`; gRPC: the same
   via `grpc.Peer` and `credentials.TLSInfo`, ALPN `h2`), and a refusal row per port for a
   client offering only X25519.

## Should

3. TODOs the design promises in code (all three): at `httpStreams` (one global pool, so
   one user can take all 256: per-user caps), at the `grpc.NewServer` options (no
   connection cap; `MaxConcurrentStreams` is per connection; a client that stops reading
   blocks `Send` until shutdown: a stream timeout), and at `Start` (no per-user job cap).
4. `grpc.ConnectionTimeout` equal to the HTTP header timeout, renamed `handshakeTimeout`
   (filippo): grpc-go's default gives an unauthenticated peer 120 s per connection.
5. `identify` refuses a leaf past its `NotAfter` (filippo): a long-lived gRPC connection
   otherwise outlives its cert. Also refuse an empty `VerifiedChains[0]` rather than
   index it (an interceptor panic takes the server down).
6. The DataLoss status message is fixed text ("output lost"), the cause logged (lieut-data):
   today it carries a `/var/tmp` path and errno to the client. Assert the message in
   TestGRPCError.
7. On the HTTP path, log a read error that is not the request's ctx ending, and fix the
   comment there (kozlovic, lieut-data).
8. Identity before the method check (lieut-data): permission before anything observable.
   Keep the manual method check (a `GET` mux pattern would also route HEAD).
9. The `OutputChunk` buffer reuse: put the guard where someone would break it, a comment
   at the `grpc.NewServer` options: no stats handler, since StreamOutput reuses its buffer
   after `Send` (kozlovic).
10. Shutdown's doc: `Stop` and `Close` do not wait for handlers to unwind; say so (or use
    `grpc.WaitForHandlers(true)` for the gRPC half, your call).

## Tests

11. `call` in TestAuthorization uses the parent's `t` inside subtests; pass the subtest's.
    Cut, as duplicates of `internal/tlsconfig` or `TestIdentify`: TestTLSRefused's
    wrong-CA, server-CA-signed, expired, and not-yet-valid rows (keep no-client-cert and the
    ALPN cases); TestBadIdentity down to one bad subject per path; TestStatusResponse's
    unknown-state row. Keep TestDataLoss, the only end-to-end proof of the `data-loss`
    trailer, but skip it under `testing.Short()` so iterating stays fast.

## Small

12. `internal/tlsconfig`'s package doc says callers set NextProtos; grpc-go and net/http do
    it. Fix that sentence.

## Benchmark (CLAUDE.md requires one for the HTTP side channel)

13. Design section 4 reports gRPC vs HTTP streaming numbers from a research harness that is
    not in the repo; the HTTP port is a performance choice, so CLAUDE.md wants its benchmark
    here. Add `BenchmarkStream` in `internal/server`: one job's output streamed over real
    mTLS loopback, gRPC and HTTP subbenchmarks at 1 and 8 streams, reporting MB/s and
    allocs/op (and CPU per GiB if simple, as `internal/output`'s BenchmarkPipe does). It may
    need root on Linux like the other job tests. Report its numbers next to section 4's.

## Acceptance

As in `03b-server.md`. Report the diff size, the benchmark numbers, and anything skipped
and why.
