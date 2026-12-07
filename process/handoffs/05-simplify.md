# Handoff 05: simplify, with a focus on redundant tests

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, `main` at `2e80354`, code complete.
Do not commit. Lev ran `/simplify` over the whole codebase; four review-only passes
(reuse: kozlovic; simplification: lieut-data; efficiency, measured: hardy-francis;
altitude: djb) found the product code lean and the waste in tests, built stage by stage.
This round applies the agreed cuts. Two coders in parallel on disjoint files (test roles
per CLAUDE.md): kozlovic everything below except section C, filippo section C only.

Rules: a cut must not remove the only check that would catch a plausible bug (the mutation
pass follows; when in doubt keep the row and say so). Keep test names and the table shape;
no new test machinery beyond `internal/testutil`. Lev's bar as always: "worse is better",
about 2 on a 1-5 scale toward New Jersey.

## A. kozlovic: `internal/testutil`, one leaf package of test helpers

Copied four or five times today: `waitFor`, the root/cgroup-v2/controllers skip gate, the
goroutine-leak check, `pattern()`, `publicFile`, `cpuTime`, and three purges of different
strength (pkg/job's misses the exited-leader case that `cgroup` TestKillRaces shows exists
and can hang; server and CLI tests do not purge at all, so a failed test leaves
`jobworker-test-*` cgroups with live jobs). Make `internal/testutil` importing only the
standard library and `x/sys/unix` (never cgroup, job, tlsconfig: their in-package tests
must be able to import it), with `WaitFor`, `CheckNoLeaks`, `NeedCgroupV2`, `Purge(tb,
root)` (cgroup's `purgeTest`, the strongest), `Pattern`, `PublicFile`, `CPUTime`, each a
short doc comment. Use it from every package's tests and benchmarks; delete the copies.
Server and CLI test setup purge their root at cleanup. `testManager`/`newTestServer` and
the cert helpers stay per package (sharing them would make testutil import job and
tlsconfig).

## B. kozlovic: no spin

`internal/output` `checkNoLeaks` and `waitParked` spin on `runtime.Gosched` for up to 20 s,
burning a CPU against the code under test at `-cpu 1`. Use `testutil.WaitFor`'s 10 ms
sleep like every other package.

## C. filippo: TLS tests at one layer

`internal/tlsconfig` owns handshake refusals and file pins; the server owns what it
negotiates per port and the ALPN cross-port refusals; the CLI owns its ServerName,
sanitizing, and that a bad file stops it.

- `tlsconfig_test.go` TestHandshake: cut server-tls12 (same `load` as client-tls12),
  server-classical (same as client-classical), client-classical (subsumed by
  client-weaker-hybrid), client-cert-from-server-ca (same branch as from-other-ca).
  TestKeyFileMode: cut 0644, keep 0620.
- `cmd/worker/tls_test.go`: TestCLIRefusesFiles down to one row (key-group-readable) and
  one command; delete `selfSignedCA` and imports only it used. `tlsCommands`: drop the
  gRPC `logs` (same connection and creds as `status`). TestCLIRefusesServer: drop
  signed-by-client-ca, keep signed-by-other-ca, other-name, hostile-name.

## D. kozlovic: redundant tests elsewhere

- `cmd/worker/cli_test.go`: TestNotFound down to one row (bob's `status` on alice's job
  reads as an unknown one; the CLI only formats it; server TestAuthorization owns the
  rule). Cut TestServerRefusesUnknownCA (tlsconfig TestHandshake owns it; its control row
  is covered by TestCommands).
- `e2e/e2e_test.go`: keep one bob row (status), drop the rest of the bob block and the
  exit-2 check (TestUsage owns it). It keeps what needs real binaries: certgen defaults,
  default addresses and paths, real SIGINT, server SIGTERM, cgroup removal.
- `internal/server/server_test.go`:
  - TestAuthorization: have the table compare the message against unknown instead of the
    loop; cut the gRPC malformed-ID row and the duplicate admin-stop-ended row; cut the
    InvalidArgument block (TestGRPCError, TestCommands) and the status re-assertion
    (TestStatusResponse).
  - TestTLS: cut the X25519-only row (the negotiated CurveID check pins it).
  - TestStream: one reader per port (output TestReaders owns many readers and late
    joiners); keep the framing and trailer checks.
- `internal/output/stream_test.go`: cut TestFinish (its rows are TestDrain's and
  TestFinishRacesPipeClose's; "finish twice" cannot catch a missing sync.Once); TestReaders
  drop "one reader", "many readers" at 256 KiB, not 1 MiB; TestLost drop "write error at
  once"; TestBinaryRoundTrip sizes 1 and 65537 only.
- `pkg/job`: TestStartInvalid drop "empty path", "bare name" (same IsAbs check), "not
  executable" and "directory" (the job-uid EACCES row is the one that counts); TestNotFound
  one ID; TestDescendants drop "session leader grandchild" (cgroup TestKill's "setsid
  grandchild").
- `internal/cgroup/cgroup_test.go`: TestWait keep "frozen", drop "frozen with a stopped
  process" and "ptrace-stopped tracee" (TestKill's rows, same frozen-to-Kill branch);
  TestKill drop "several processes"; TestCheckRoot drop user.slice and init.scope.

## E. kozlovic: real waits

- `pkg/job`: the kill grace in TestStates, TestStopping, TestShutdownTimeout from 2 s to
  1 s (hardy-francis measured 500 ms green in isolation; 1 s is the cautious floor under
  `./...` load at `-cpu 1`).
- `internal/server`: TestHTTPWriteDeadline's writeTimeout 1 s to 100 ms, TestShutdownStalled's
  ctx 1 s to 200 ms (measured green).

## F. kozlovic: product nit

`pkg/job/manager.go:273`: delete the comment that narrates the next line.

## Not in this round

- TestDataLoss stays as is (9.7 s of race instrumentation on the 1 GiB path; Lev accepted
  ~20 s for the server package).
- `Group` keeps its copies of the Root's disks and dispatcherDone, and jobs their
  killGrace: Lev chose explicit copied dependencies over back-pointers.
- Held for Lev (behaviour changes): readers getting EOF before the job's status is fixed;
  pinning the peer's leaf algorithm, not only our own; Signal and Kill returning nil on a
  removed cgroup; Server.Shutdown owning the Manager's shutdown.

## Running and acceptance

Each coder on its own VM dir (`~/kozlovic-simplify/`, `~/filippo-simplify/`), removed
afterwards, nothing left behind:
`GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu 1,8 -timeout 900s ./...` and
`-tags e2e ./e2e/` (kozlovic; ports 8443/8444, so not concurrently with another e2e run),
`go test -race ./...` on the Mac, gofmt, vet (darwin, linux, windows for cmd/worker and
its imports), staticcheck v0.8.2 (built for the Mac, run with `GOOS=linux` too). Report
lines removed, test time per package before and after (one pass, `-cpu 8`), and every
cut you declined and why.
