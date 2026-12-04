# Handoff 09: mutation pass (test the tests)

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, `main` at `5f87da4`, code
complete. Mode: review. Never edit, stage, or commit anything in this working tree: Lev is
reviewing it. Every mutant lives in a throwaway copy (on agent-smith, `~/mutation/`, or in
your scratch dir), and the copy is removed at the end.

## Goal

Before the submission is final, prove the tests catch bugs: inject one plausible bug at a
time into the product code (never the tests), run the tests that should catch it, and
record whether any test fails. A mutant that survives is a gap: either a missing test, a
TODO, or a change that is not observable (an equivalent mutant).

hardy-francis runs it and measures; djb then triages the survivors (who decides: a test,
a TODO, or "equivalent, and why").

## What to mutate (at least the listed, about 60-80 mutants in all)

The packages are at the top level: `output`, `cgroup`, `job`, `tlsconfig`, `server`,
`cmd/worker`, `cmd/worker-server`, `cmd/certgen`.

- output: commit order (size before data), the broadcast wakeup (notify skipped, notify
  before the state change), the cap check (off by one), DataLoss after the last saved byte,
  Finish/drain (deadline not set, sync.Once removed), reader ctx checks.
- cgroup: each limit value or write skipped (cpu.max, memory.max, swap 0, oom.group,
  io.max), Kill steps (no freeze, no cgroup.kill, no sweep, no re-kill on frozen), the
  pidfd membership check, Wait's frozen branch, Remove's map/watch order, Setup's checks
  (leftovers, cgroup.kill, +io), "gone" treated as an error.
- job: Start validation (relative path, NUL, exec bit), uid allocation (reuse, no wrap),
  the waiter order (status before Finish, cgroup Wait, Remove), terminate (no SIGTERM,
  kill timer not stopped, grace wrong), Stop on ended jobs, Shutdown (closing not set,
  ctx ignored), the Output EOF gate.
- tlsconfig: TLS version, CurvePreferences, ClientAuth, checkKey (type and parameter
  set), checkPeer missing, loadCA checks (IsCA, one cert), key file mode check (stat the
  path instead of the fd), Issue's EKU and CA flags.
- server: identity (CN empty, OU count, OU values, NotAfter, PeerCertificates instead of
  VerifiedChains), authorization (admin bypass, owner compare, NotFound vs other codes),
  error mapping, cert-expiry deadline and its cause, chunk size, buffer reuse, HTTP
  (trailer values, status codes, the body refusal, the stream semaphore, write deadline),
  the Stop cap, Shutdown order.
- cmd/worker: exit codes (0/1/2/130), sanitizing, redirect refusal, missing-trailer and
  data-loss handling, deadlines per command, --user path, Ctrl-C handling.
- cmd/worker-server and certgen: shutdown order and bounds, key file modes, CA key
  discarded, backdate, -force.

For each mutant: the file:line, the change in one line, the test command, and the result
(killed by which test, or survived). Use `-race`, as root on agent-smith
(`GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=1 ...`), the package's tests plus
`-tags e2e ./e2e/` for the commands (one e2e run at a time: ports 8443/8444). A mutant that
only hangs to the test timeout counts as killed, but note it (a hang is a poor failure).

## Report

1. A table of all mutants: package, file:line, change, result, test that killed it.
2. The survivors, each with a one-line reason it survived.
3. Measured: total mutants, kill rate per package, time spent.
Leave no copies, `jobworker*` cgroups, or processes behind.
