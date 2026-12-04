# Handoff 03c: fixes from the red-team list

Mode: code. Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`
(last commit `server: gRPC and HTTP output over post-quantum mTLS`). Do not commit, and do
not create branches or worktrees. The coordinator owns `docs/design.md`.

A principal engineer, given only the challenge, listed 20 gotchas a reviewer would hunt
for. 16 are handled; these three are not. Two coders work in parallel on disjoint files:
djb takes items 1 and 2 (`internal/cgroup/`, `pkg/job/`), bradfitz takes item 3
(`internal/server/`). Touch nothing else; if you need to, stop and report.

Lev's bar, as before: simplest correct code ("worse is better", about 2 on a 1-5 scale
toward New Jersey), no wrappers, no helpers only for tests, no interfaces made for tests,
intention-revealing names, comments that say why, cleanup as plain statements.

## 1. djb: a test that the limits are enforced

Design section 7 promises "limits applied (`dd oflag=direct` runs at the `io.max` rate)";
no test checks that a limit actually binds. Add one test in `pkg/job` (a table if it
reads naturally) that starts real jobs and checks:

- Disk IO: the job writes with `O_DIRECT` to a file on a real disk (not tmpfs; `/var/tmp`
  on the test machine), enough that the 50 MiB/s cap takes well over a second. Assert a
  lower bound on the elapsed time only (for example at least 70% of size/rate), so the
  test cannot flake on a fast or a busy machine. No `dd`: the job is the test binary
  re-executed through the existing `helper` roles, as the other job tests do.
- CPU: a busy loop for a bounded time; assert `cpu.stat` `nr_throttled` > 0 for the job's
  cgroup before it ends (or its usage under ~half a CPU of wall time, whichever is simpler
  and robust under `-cpu 1,8`).
- Memory is already covered by the OOM row.

Skip cleanly if `O_DIRECT` is refused on the chosen filesystem. Keep it quick: a few
seconds at most.

## 2. djb: `memory.oom.group`

`Create` writes `memory.max` but not `memory.oom.group`, so an OOM kills one process of
the job and the rest keep running; the design says an OOM ends the job. Write
`memory.oom.group` = `1` in `Create` with the other limits, and make the OOM test show it:
a job whose main process forks a child that allocates past the cap, while the main process
just waits, ends `SIGNALED` with both gone. Check the cgroup tests still pass.

## 3. bradfitz: streams end when the client cert expires

`identify` refuses a leaf past `NotAfter` at each RPC and request, but a stream that
started a minute before expiry runs on after it. In the stream interceptor and the HTTP
handler (and the unary one, for symmetry, if it costs nothing), run the call under
`context.WithDeadline(ctx, leaf.NotAfter)`, so a stream in flight ends exactly at expiry.
No timers per connection: grpc-go hides the connection, and an idle connection past expiry
is harmless since every new call is refused.

- gRPC: the stream ends with `PermissionDenied` and a fixed message such as "certificate
  expired", not `DeadlineExceeded`. Make sure the mapping tells this deadline from a
  client's own (`context.Cause` with `WithDeadlineCause` is one way).
- HTTP: the body ends without the `Job-Output` trailer, which the client reads as
  incomplete. Log it.
- `identify` returning the leaf's `NotAfter` alongside the identity is fine, or whatever
  reads simplest.
- Test: a client cert that expires a couple of seconds after the stream starts, on a job
  that keeps writing; the gRPC stream ends `PermissionDenied`, the HTTP body ends without
  the trailer, both within a bound of the expiry. Certs come from `tlsconfig.NewCA` and
  `Issue` with a short `notAfter`, as the other server tests do.

## Running

Each coder rsyncs to its own directory on the test machine, `~/fix-<name>/`, and runs its
packages there; leave nothing behind (no files, `jobworker*` cgroups, or processes):

```sh
rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:fix-<name>/
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd fix-<name> && GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu 1,8 -timeout 900s ./<your packages>/...'
```

If the control socket is gone, reopen it with `gcloud compute ssh agent-smith --zone
us-west1-b -- -o ControlMaster=yes -o ControlPath=$HOME/.ssh/cm-agent-smith -o
ControlPersist=12h -N -f`.

## Acceptance

Tests pass as root on the test machine with `-race -count=3 -cpu 1,8`; on the Mac
`go test -race ./...` passes for your packages; gofmt, vet (linux and darwin), and
`go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...` clean. Report the diff, the test
times, any open points you decided and how, and anything skipped and why.
