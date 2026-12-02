# Job Worker: Design (Level 5)

## Contents

- [Overview](#overview)
- [Jobs](#jobs)
- [Output](#output)
- [API and CLI](#api-and-cli)
- [Security](#security)
- [Concurrency](#concurrency)
- [Hardcoded values](#hardcoded-values)
- [Performance](#performance)
- [Testing](#testing)
- [Tradeoffs](#tradeoffs)
- [Out of scope](#out-of-scope)
- [Sources](#sources)

## Overview

- Shape: a library (the `job` package: a `Manager` with an in-memory job table), a gRPC
  server with an HTTP/1.1 fast path for output, and a CLI (`worker start|stop|status|logs`).
  No persistence.
- Platform: Linux with cgroup v2 and kernel 5.14+ (for `cgroup.kill`, which the kill uses),
  on the host, not in a container. Test machine: Ubuntu 24.04, Linux 7.0.
- Security: post-quantum mTLS only (TLS 1.3, ML-DSA-87 certs, ML-KEM-1024 key exchange
  hybrid with P-384). The client cert's CN is the user and its OU (`admin` or `user`) the
  role. Anyone may start jobs; `admin` may act on any job, `user` only on its own, and
  someone else's job looks like an unknown one (`NotFound`).
- Privileges: the server runs as root. Each job runs under its own unprivileged uid, so it
  cannot change its limits, leave its cgroup, signal or ptrace the server or other jobs,
  or read the server's keys.
- Jobs: each job runs in its own cgroup, with hardcoded CPU, memory, and disk IO limits from
  the start. When the main process exits, and on Stop or Shutdown, the server terminates the
  job: SIGTERM, then, if any process is left after the grace period, a kill.
- Output: stdout and stderr share one pipe, which a writer goroutine per job copies to an
  unlinked file. Each client that streams the output gets its own reader, which starts at
  byte 0 and waits for new data; a slow client slows only its own reader. Readers get EOF
  only once the job has ended, so Status is then final, and `DataLoss` after the last saved
  byte if the output passed its 1 GiB cap or a write failed. Output goes over gRPC by
  default, or over HTTP/1.1 on a second port for less CPU (see "Performance").

### Terms

These words mean only this, here and in [docs/performance.md](performance.md):

- Job: the main process (run from `argv`) and every process it starts, all in one cgroup.
- The main process exits (and `cmd.Wait` returns, without waiting for its children): the
  job's state is fixed then, with its exit code or signal.
- The job has ended: the main process has exited, the job's cgroup is empty, and its output
  has ended. Stop and the readers' EOF wait for this.
- Terminate: SIGTERM to every process in the job's cgroup, then, if any process is left
  after the grace period, a kill.
- Kill: freeze the job's cgroup, write `cgroup.kill`, and run a SIGKILL sweep.
- Stop: the API call that terminates a job and waits until the job has ended.
- Reader: one client's position in a job's output.
- The cgroup root: `jobworker/`, the parent of every job's cgroup.

## Jobs

### Library API

```go
type State int        // Running, Exited, Signaled, Stopped, Killed
type Status struct {
	Owner            string
	State            State
	ExitCode, Signal int // once the main process has exited; ExitCode -1 if signaled, Signal 0 if not
	Started, Ended   time.Time
}
var ErrNotFound, ErrEnded, ErrInvalid, ErrShutdown, ErrNoUIDs, ErrOutputLost error

func NewManager(cgroupRoot string) (*Manager, error)
func (m *Manager) Start(ctx context.Context, owner string, argv []string) (id string, err error)
func (m *Manager) Stop(ctx context.Context, id string) error
func (m *Manager) Status(id string) (Status, error)
func (m *Manager) Output(ctx context.Context, id string) (io.Reader, error)
func (m *Manager) Shutdown(ctx context.Context) error
```

- Job IDs are `crypto/rand.Text()`, so they cannot be guessed.
- `argv[0]` is the absolute path. `Start` checks its `ctx` before the setup. The job is not
  an `exec.CommandContext`, which would send SIGKILL to the main process when the Start RPC
  returns. A failed Start leaves no job and no cgroup behind.
- `Status` never blocks, so it takes no `ctx`.
- The `Output` reader lives as long as its `ctx`. `Read` returns data, `io.EOF` (once the
  job has ended, so `Status` is final), `ErrOutputLost` (cap hit or write failed), or
  `ctx.Err()`. The reader holds only an offset, so there is nothing to close.
- The library records owners; the server authorizes.

### Setup

`NewManager` prepares the cgroup tree at server startup:

1. Enable `+cpu +memory +io` in `/sys/fs/cgroup/cgroup.subtree_control` (the host's top
   cgroup). Ubuntu 24.04 enables only cpu, memory, and pids, so there this adds io; this is
   a host-wide setting.
2. Create `/sys/fs/cgroup/jobworker/` with `+cpu +memory +io`.
3. Probe every disk in `/sys/block/*/dev` (whole disks, loop devices included) by writing an
   unlimited `io.max` line for it to the cgroup root itself. A disk that rejects it is
   logged and skipped. `NewManager` fails if none takes it, so no job runs without a disk IO
   limit.

If the cgroup root has child cgroups from an earlier run (a crash, or a cgroup that Stop or
Shutdown could not empty), startup fails and names them: their jobs may still run under uids
that new jobs would reuse.

Startup also fails, and says why, if `/sys/fs/cgroup` is not the host's root cgroup, as
inside a container: the server needs the real root to enable the controllers. (Only the
real root cgroup has no `cgroup.events` file; that is the check.)

### Start

No shell and no `PATH` lookup. The job gets an empty env, cwd `/`, a new session (no
controlling terminal), stdin `/dev/null`, stdout and stderr the output pipe, and no other
inherited fds. `Start`:

1. Creates `jobworker/<id>/`, which also adds its `cgroup.events` to the Manager's inotify
   fd.
2. Writes the limits: `cpu.max`; `memory.max` with no swap, and `memory.oom.group`, so an
   OOM (out-of-memory) kill takes every process in the job, not one; and an `io.max` line
   for each disk that took one at startup (a disk gone since is skipped).
3. Runs the child with `SysProcAttr{Setsid, UseCgroupFD, CgroupFD, Credential{Uid, Gid,
   Groups: []}}`. The kernel clones it straight into its cgroup (`CLONE_INTO_CGROUP`), so it
   and every descendant are confined from the start.
4. Closes the server's copy of the pipe's write end.

### States and Stop

The state is fixed when the main process exits:

- `RUNNING`: the main process has not exited.
- `EXITED`: the main process exited on its own (any exit code) while no termination was in
  progress.
- `SIGNALED`: a signal the server did not send ended the main process (a crash, an OOM
  kill).
- `STOPPED`: Stop or Shutdown had begun to terminate the job, and the main process did not
  die of the kill's SIGKILL (it exited, even with code 0, or another signal ended it).
- `KILLED`: the grace period ran out, and the server's SIGKILL ended the main process.

Status always has the start time, and the end time once the main process has exited.

- When the main process exits, the job's waiter goroutine (which runs `cmd.Wait`) terminates
  whatever is left in the cgroup, waits for the cgroup to empty and for the output writer to
  exit, and removes the cgroup. The job has then ended.
- Stop, Shutdown, and the waiter terminate a job. A timer owned by the job fires the kill;
  nobody blocks on it.
- Stop returns once the job has ended or its `ctx` ends. A cancelled `ctx` ends only the
  wait, never the termination. A second Stop waits too. Stop fails (`ErrEnded`) once the
  main process's exit is recorded, even while the waiter's cleanup still runs.
- If the cgroup cannot be emptied, Stop and Shutdown return the error, and the cgroup stays
  for the next server start to refuse.

### Signal sweep and kill

- Signal sweep, one helper for SIGTERM and SIGKILL: read `cgroup.procs`, pin each pid with
  `pidfd_open` (a pidfd is a file descriptor for one process), skip it unless
  `/proc/<pid>/cgroup` still names our cgroup, and signal it with `pidfd_send_signal`.
- A pid reused in between is never signalled: either the check fails or the pidfd points at
  the dead process. This is what systemd does for `KillMode=control-group`.
- The sweep goes through `golang.org/x/sys/unix`, not `os.FindProcess`, which falls back to
  a plain pid when it cannot open a pidfd.

The kill:

1. Freeze the cgroup (`cgroup.freeze`).
2. Write `cgroup.kill` and run a SIGKILL sweep.

The waiter runs the whole kill again each time `cgroup.events` reports the cgroup frozen,
until it is empty.

- Why freeze: `cgroup.kill` alone skips a process whose main thread has exited while another
  thread runs (verified on Linux 7.0), and such a process can fork between the sweep's read
  of `cgroup.procs` and its own death, leaving children no event would ever report. A frozen
  process cannot fork, and a child caught mid-fork freezes on its way back to user space,
  after which the cgroup reports frozen again, so the set stops changing.
- Processes forked after the SIGTERM sweep miss it and get the kill.
- If the freeze fails, the `cgroup.kill` write and the sweep still run.
- A frozen cgroup sends no more events, so a sweep that fails there (out of fds) ends the
  wait with the error instead of parking it.

### Cgroup events

- One inotify fd (kernel file-change notification) for all jobs; inotify allows 128
  instances per uid, shared with the rest of the host. A watch on each job's `cgroup.events`
  is added before any process is in the cgroup.
- One dispatcher goroutine wakes the job's waiter with a channel close. The waiter re-reads
  the state each time, so an already-empty cgroup is not missed.
- A removed cgroup counts as empty (rmdir succeeds only then): waiting on, signalling, or
  killing it succeeds, so a Stop racing the waiter's removal does not fail. Shutdown ends a
  wait by closing the `cgroup.Root`.
- When the cgroup is empty, every process of the job has closed its copy of the pipe, so all
  it wrote is in the pipe. The waiter sets the pipe's read deadline to now (`Finish`), waits
  for the writer to exit, and removes the cgroup. `Manager.Output`'s readers hold back
  `io.EOF` until then.

### Shutdown

Shutdown refuses new Starts, terminates every job, and waits for the per-job goroutines
(bounded by its `ctx`), so every reader reaches the end of its output. Then come gRPC
`GracefulStop` and HTTP `Shutdown`, falling back to `Stop` and `Close` for clients that
stopped reading. It removes the cgroup root once no job cgroup is left in it.

## Output

### Writer and readers

- A writer goroutine per job copies the pipe to a file, up to a per-job cap. It never waits
  on a reader.
- Each client that streams a job's output gets its own reader, a position in the file
  starting at byte 0. It sends what the writer has saved so far, reusing one buffer, then
  waits until the writer saves more or the client goes away. A slow client slows only its
  own reader, never the writer or other clients. `worker logs` prints what it receives to
  stdout, unchanged.

The file lives in `/var/tmp` (often disk, where `/tmp` is often tmpfs). It is created 0600
and unlinked at once, so the kernel frees it even if the server crashes later (see
`O_TMPFILE` in "Out of scope"). Output files are never closed: readers may come at any time
until the server exits, which frees them (see "Out of scope").

### Stream states

`output.Stream` has three states, held in one error field: open (nil), failed (`ErrLost`:
the cap was hit or a write failed; discard input, keep draining), and closed (`io.EOF`).
Under `stream.mu` it holds the committed `size`, that error, and `changed`, a channel that
exists only while a reader waits.

- Writer: read the pipe, write the file (no lock); then lock, add to `size`, take `changed`
  and set it to nil, unlock, and close the taken channel if any. One close wakes all waiting
  readers; with no waiters a commit costs a lock and an add. Past the cap or on a write
  error: commit what was written, set failed, wake readers, keep draining.
- Close: at pipe EOF, or at the read deadline after a final non-blocking drain (so a writer
  stuck in a slow file write loses nothing), close the pipe, set closed, wake readers, exit.
  The drain stops at `EAGAIN` or after one pipe capacity (`F_GETPIPE_SZ`, read then), so a
  process outside the cgroup that keeps writing cannot hold the `output.Stream` open.
- Reader: under the lock, read `size`, state, and error. With data past its offset, unlock
  and `ReadAt`. Otherwise return the error if failed, `io.EOF` if closed, or else take (or
  create) `changed`, unlock, and wait on it or `ctx`.
- No lost wake-ups: a reader checks `size` and takes `changed` under the lock the writer
  uses to advance `size` and detach `changed`.

### End of output

- The output ends when the pipe reaches EOF or the job's cgroup empties, whichever comes
  first. EOF alone is not trusted: a job could hand its stdout to a process outside its
  cgroup.
- Readers get the last byte and then EOF, but only once the job has ended (when Stop would
  return), so the status they ask for next is final. A job that closes its output early
  keeps its readers waiting until the job has ended. If the cap was hit or a write failed,
  readers get every saved byte and then `DataLoss`.

## API and CLI

### gRPC

```proto
syntax = "proto3";
package jobworker.v1;
option go_package = "github.com/levb/job-worker/api/v1;jobworkerv1";
import "google/protobuf/timestamp.proto";

service JobWorker {
  rpc Start(StartRequest) returns (StartResponse);
  rpc Stop(StopRequest) returns (StopResponse);
  rpc Status(StatusRequest) returns (StatusResponse);
  rpc StreamOutput(StreamOutputRequest) returns (stream OutputChunk);
}

message StartRequest { repeated string argv = 1; } // argv[0]: absolute path
message StartResponse { string job_id = 1; }
message StopRequest { string job_id = 1; }
message StopResponse {}
message StatusRequest { string job_id = 1; }
message StreamOutputRequest { string job_id = 1; }
message OutputChunk { bytes data = 1; }

enum JobState {
  JOB_STATE_UNSPECIFIED = 0;
  JOB_STATE_RUNNING = 1;
  JOB_STATE_EXITED = 2;
  JOB_STATE_SIGNALED = 3;
  JOB_STATE_STOPPED = 4;
  JOB_STATE_KILLED = 5;
}

message StatusResponse {
  JobState state = 1;
  oneof termination { // unset while running
    int32 exit_code = 2;
    int32 signal = 3;
  }
  google.protobuf.Timestamp started_at = 4;
  google.protobuf.Timestamp ended_at = 5;
  string owner = 6;
}
```

| Code | When |
|---|---|
| `InvalidArgument` | empty argv, relative path, NUL byte, a binary the job's uid cannot exec, argv too long |
| `NotFound` | unknown or malformed ID, or someone else's job (same message) |
| `PermissionDenied` | bad identity in the client cert, or the cert expired (also ends a stream in flight) |
| `FailedPrecondition` | Stop after the main process has exited (checked after ownership) |
| `DeadlineExceeded` | Stop: the job has not ended within 30s; its termination goes on |
| `ResourceExhausted` | job uid range used up |
| `Unavailable` | the server is shutting down |
| `Internal` | cgroup or output file setup failed; Stop: the job's cgroup could not be emptied |
| `DataLoss` | ends a stream whose output hit the cap or failed to save |

Output (`StreamOutput`, the default): a chunk of 32764 bytes of data plus a 1-byte tag and a
3-byte length encode to exactly 32768, the top of grpc-go's 32 KiB buffer-pool tier; a test
asserts it. The send buffer is reused: grpc-go's codec has copied the bytes when `Send`
returns, and the server installs no stats handlers or tracing, which could hold them longer.
Server keepalive drops dead clients.

### HTTP

- Output (`worker logs --http`): `GET /v1/jobs/{id}/output` on a second port, HTTP/1.1 over
  the same mTLS, with the same authorization, returns 200 with the bytes in a chunked body
  and the end in a `Job-Output` trailer (`eof` or `data-loss`); a body cut before its last
  chunk reads as truncated.
- A request with a body, on any path, is 400 before routing, and its connection closes at
  once: net/http reads an unread body after the handler with no deadline, and notices a
  client leave only once the body is read.
- A bad identity is 403; an unknown, malformed, or someone else's job 404; another method
  405; and a full stream limit 503.
- Keep-alives are off: one request per connection.

### CLI

```sh
go run ./cmd/certgen                                  # once: dev CAs and certs in certs/dev/
sudo worker-server                                    # root; localhost:8443 and :8444
worker start -- /usr/bin/find / -name "*.go"          # prints only the job ID, as alice
worker --user admin status <id>                       # as admin; bob gets NotFound
worker logs <id>                                      # from the start until the job ends
worker logs --http <id>                               # the same, over the HTTP port
worker stop <id>
```

- One global flag, `--user` (default `alice`), picks the identity: the CLI presents
  `certs/dev/<user>.crt` and `.key` and trusts `certs/dev/server-ca.crt`. The addresses and
  the cert directory are hardcoded (see "Hardcoded values").
- Errors go to stderr with a non-zero exit. A stream ending in `DataLoss` exits non-zero
  after printing what was saved. A `logs` that outlives the client cert ends there (see
  "Authorization") and exits 1. A revoked cert would do the same once the server enforced
  revocation (see "Out of scope").

### Packages

One level, each folder a package: `job` (the library), `output`, `cgroup`, `tlsconfig`,
`server` (gRPC and HTTP), `testutil` (test helpers), and `e2e` (the built binaries' test);
`api/v1` has the proto and the committed generated code. Binaries: `cmd/worker-server`,
`cmd/worker`, and `cmd/certgen`; the CLI imports only `api/v1` and `tlsconfig`, so it builds
on any OS. No `internal/`: it would only stop other modules importing these, which protects
nothing here.

## Security

### Post-quantum TLS

Both the key exchange and the signatures are post-quantum, motivated by the NSA's Dec. 2026
PQC advisory [1]. Teleport's own update after the advisory [7] plans this as an option, "to
enforce the use of post-quantum algorithms and disable classical fallbacks where possible
for customers who wish to take a strict approach"; here it is the only mode.

- Key exchange: `SecP384r1MLKEM1024` only, on both ends, with no classical fallback. It is
  one of the RFC 10024 hybrids [6], which the advisory, as quoted in [2], points to for a
  hybrid key exchange: ML-KEM-1024 (a post-quantum key encapsulation mechanism, KEM) with
  ECDH on P-384, so a break of either half alone is not enough. For the other groups, see
  "Tradeoffs".
- Signatures: every certificate and key is ML-DSA-87 (FIPS 204), a post-quantum signature
  scheme. certgen mints only those. Both ends refuse to load anything else (the CA file must
  hold exactly one ML-DSA-87 CA cert, one that allows no intermediates), so a wrong or
  classical CA file fails closed. Both also refuse a peer whose verified leaf is not
  ML-DSA-87, on resumption too (`VerifyConnection`), since a CA key can sign a leaf for any
  key. Go 1.27's `crypto/x509` and `crypto/tls` support ML-DSA, but `crypto/tls` has no
  setting for the signature algorithms a peer may use, so the leaf check is ours.
- The record cipher is Go's choice, normally AES-128-GCM: TLS 1.3 suites cannot be
  configured. So "largest" means margin in the post-quantum primitives, not a 256-bit level
  end to end. The algorithm choices sit together in `tlsconfig`.
- Why the largest parameter sets: we control both ends, both in Go, with a private PKI, so
  nothing waits on the WebPKI or other clients. The server is not at scale, with a few
  long-lived connections, so handshake cost is no concern. By the key and signature sizes
  (not measured), a handshake carries about 27 KB of keys and signatures, against about
  0.5 KB with ECDSA P-256 and X25519. At scale, ML-DSA-44 (what Go's docs recommend for most
  uses) and `X25519MLKEM768` (the widely deployed group, see "Tradeoffs") would be the
  trade to measure.
- Resumption keeps all of this: a resumed TLS 1.3 session runs the same post-quantum key
  exchange and restores the verified chain that authorization reads.

### Certificates

- TLS is Go's `crypto/tls`, pure Go: no cgo, OpenSSL, or kernel TLS. TLS 1.3 only, so Go
  fixes the suites (AES-128-GCM, AES-256-GCM, ChaCha20-Poly1305).
- Leaf certs expire in 30 days and carry only the `serverAuth` or `clientAuth` EKU (extended
  key usage), which Go enforces. The server cert names `localhost`.
- Server: `RequireAndVerifyClientCert` against the client CA. Client: verifies the server
  cert and name against the server CA. The CAs are separate, so a client cert cannot pose as
  the server.
- No keys in the repo. `cmd/certgen` creates both CAs, signs the server, `admin`, `alice`,
  and `bob` certs, and discards the CA keys. It writes `certs/dev/` as 0700 with 0600 keys.
  The server and CLI refuse a key file with any group or other permission bits.
- Both ports use the same `tls.Config`. ALPN (the TLS extension that picks the application
  protocol, `h2` or `http/1.1`) keeps them apart: grpc-go sets ALPN `h2` on the gRPC port
  and refuses a client that does not negotiate it; net/http sets `http/1.1` on the HTTP
  port, which refuses a client offering only `h2`. So a gRPC client cannot use the HTTP
  port, nor an HTTP client the gRPC port. The CLI's HTTP client offers no ALPN, which gets
  HTTP/1.1.

### Authorization

- Identity: a non-empty CN in the client cert is the user, and exactly one OU (`admin` or
  `user`) is the role; anything else is `PermissionDenied`. Anyone may start jobs. `admin`
  may status, stream, and stop any job, `user` only its own. The server reads `Status.Owner`
  before acting, so someone else's job looks like an unknown one (`NotFound`), whatever its
  state.
- Identity is read at each RPC or request from the verified chain: an interceptor extracts
  it from the verified peer cert, and the HTTP handler from `r.TLS`; one helper checks role
  and owner, once per RPC or request. A leaf past its `NotAfter` is refused there too, so a
  long-lived connection does not outlive its cert.
- Each stream also runs under a deadline at the leaf's `NotAfter`, so it ends at expiry:
  `PermissionDenied` on gRPC, a body without its trailer on HTTP. The exception is a gRPC
  stream whose client stopped reading: `Send` blocks and ignores the deadline (see "Out of
  scope"). Unary calls get no such
  deadline: a Stop cut off at expiry would report a failure for a job that is terminated
  anyway.

### Job uids

The server runs as root. Each job runs as its own unprivileged uid and gid from a reserved
range, with no supplementary groups, so it cannot change its cgroup limits, signal or ptrace
the server or other jobs, or read the server's keys. A uid that a job ran under is never
reused while the server runs; a failed Start gives its uid back, since no job code ran under
it. The range sits above `/etc/passwd` accounts and the usual `/etc/subuid` ranges. When it
runs out, Start fails rather than wrap.

## Concurrency

| Goroutine | Owner | Blocks on | Exits when |
|---|---|---|---|
| waiter, per job | Manager | `cmd.Wait`, its cgroup's events, the writer | cgroup emptied and removed, or its wait fails (dispatcher stopped, kill failed); never if the main process cannot die because it is stuck in the kernel (e.g. on a hung disk or network mount), so `cmd.Wait` never returns (see "Out of scope") |
| writer, per job | waiter joins it | pipe read | `output.Stream` closed |
| kill timer, per termination | job | `time.AfterFunc` | it fires, or the cgroup empties first |
| cgroup event dispatcher, one | Manager | inotify read | Shutdown closes the `cgroup.Root`, or a read fails |
| Shutdown helper, one | `Manager.Shutdown` | the waiters | every waiter exits; can outlive a timed-out Shutdown (see "Out of scope") |
| stream handler, per RPC | gRPC | `changed`, then the job's end (Output's EOF gate), `ctx`, `Send` | job ended and output sent, `ctx` cancel, gRPC `Stop` |
| HTTP handler, per request | `net/http` | `changed`, then the job's end (Output's EOF gate), `ctx`, `Write` | job ended and output sent, `ctx` cancel, write deadline, `Close` |

Locks, never nested: `Manager.mu` (job table, `closing`, uids), `job.mu` (status, kill
timer, `killed`), `stream.mu` (size, error, `changed`), and in `cgroup`, `Root.mu` (watch
table) and `notifier.mu` (a job's wakeup channel). None is held across IO, a blocking
syscall, or a channel operation.

- Start checks `closing` and registers the job's goroutines under `Manager.mu`, does the
  setup outside it, then checks `closing` again. If Shutdown began meanwhile, Start
  terminates the job and returns `ErrShutdown` without inserting it, so no caller gets its
  ID.
- Termination runs once per job: the kill timer, armed under `job.mu`, marks it begun, so
  Stop and the waiter's call are idempotent. STOPPED or KILLED comes from the main process's
  wait status plus a `killed` flag the kill timer sets under `job.mu` before killing, not
  from timing.
- `Server.Shutdown` waits until every gRPC handler has returned, even after its `ctx` ends
  (grpc-go's `GracefulStop` always waits). If the graceful stop runs out of time, `Stop`
  closes every connection; that cancels each handler's `ctx` and fails its next `Send`, so
  the handlers return promptly. The one exception is a Start stuck in exec, for example on a
  hung mount (see "Out of scope"). HTTP handlers are not waited for once `Close` has closed
  their connections.

## Hardcoded values

| Value | Setting |
|---|---|
| CPU | `cpu.max 50000 100000` (half a CPU) |
| Memory | `memory.max 512 MiB`, `memory.swap.max 0`, `memory.oom.group 1` |
| Disk IO | `io.max rbps=wbps=50 MiB/s` on every disk |
| Output cap | 1 GiB per job |
| Kill grace (SIGTERM to kill) | 5s |
| Job uids | `0x70000000` + n, n < 65536, no wrap |
| Chunk | gRPC 32764 bytes, HTTP 262144 bytes; pipe reads 65536 bytes |
| Certs | `certs/dev/`, relative to the working directory, for certgen, server, and CLI |
| gRPC | `localhost:8443`; `MaxConcurrentStreams` 128 per connection; keepalive ping after 60s, timeout 20s; handshake 10s |
| HTTP | `localhost:8444`; at most 256 output requests at once, across all clients (the 257th gets 503); handshake and header timeout 10s; 60s per write |
| Stop | the server waits at most 30s for the job to end |
| Shutdown | jobs: `Manager.Shutdown` bounded at 10s; then 5s for both ports before gRPC `Stop` and HTTP `Close` |
| CLI deadlines | 5s for start and status, 15s for stop; logs: none, but 10s for the HTTP dial, handshake, and response headers |

## Performance

The method, the full results, and how to rerun the benchmarks are in
[docs/performance.md](performance.md). The choices the measurements back, with a headline
number each:

- gRPC chunks of 32764 bytes: 703 MB/s at 2898 cpu-ms/GiB for 1 stream (`-cpu 2`), against
  407 at 5176 for 32768-byte chunks, which grpc-go takes from its 1 MiB pool and zeroes on
  every use.
- The HTTP/1.1 output port: 1.5x (1 stream) to 2.1x (8 streams) the throughput of gRPC at 2
  CPUs, 2.4x at 8, for a third to two thirds the CPU. Its 256 KiB writes: 1058 MB/s for 1
  stream (`-cpu 2`), against 896 with 64 KiB writes.
- 64 KiB pipe reads: 11% to 15% faster than 32 KiB, depending on the producer's write size
  (4 KiB to 1 MiB).
- cgroupfs writes: creating a job's cgroup takes 47 syscalls with 9 disks; `os.OpenFile`
  would add four per file (counted once; see docs/performance.md).
- One channel close per commit to wake readers: a commit with nobody waiting costs 16 ns and
  allocates nothing.

### Next, at scale

- 1 MiB gRPC chunks: +22% MB/s and -15% CPU for 1 stream, +5% and -4% for 8 (`-cpu 2`; +20%
  and -27%, +14% and -10% at `-cpu 8`), and a tenth of the allocations, but about 16x the
  memory per stalled stream (expected). Revisit when grpc-go stops zeroing pooled buffers
  (grpc-go#9617), or with a cap on streams that bounds that memory.
- Splice the pipe into the file (expected: one copy fewer for the writer), only if the
  writer shows up in profiles; sending over TLS costs far more per byte.
- An atomic `size` so readers that are behind skip `stream.mu` (measured once, on
  2026-12-02, with a change that is not in the repo): under 3% with 8 readers, so no.

## Testing

All with `-race`. Linux tests skip cleanly without root and cgroup v2 (as root inside a
container they fail, by choice, with the startup error that says why), run as root on the
test machine, and use their own cgroup root. TLS tests mint their certs, including an
expired one, in `t.TempDir()`; Stop tests shorten the grace period. Tests run serially by
choice: each that starts goroutines ends by checking that the goroutine count returns to
where it started, which names the leaking test only when no other test runs alongside it.
Running them in parallel measured 5 s faster per pass, at the price of that check.

- `output.Stream`: many readers, late joiners, `ctx` cancel, binary round trip, cap and
  write error (`DataLoss` after the last saved byte, and nothing saved after it even if the
  disk recovers), a pipe read error, no bytes visible before their commit, no lost wake-ups,
  a drain while the file write is stalled, a drain against a pipe that never empties, and
  Finish racing the pipe's close.
- Start validation table: each `InvalidArgument` case, and that a failure leaves nothing
  behind.
- State table: running, stopping, each state after the main process exits, a job that
  ignores SIGTERM (`KILLED`), an OOM (`SIGNALED`), Stop on an ended job.
- Jobs:
  - limits applied (`O_DIRECT` writes run at the `io.max` rate, a busy loop is throttled)
  - descendant kill including `setsid`, a process whose main thread exited, and one of those
    forking in a loop
  - descendants that handle SIGTERM exit cleanly within the grace period
  - a job cannot raise its limits, leave its cgroup (`EACCES` on `cgroup.procs`), or open
    `/dev/tty`
  - one job cannot send SIGKILL to another
  - an OOM kill in a child ends the whole job `SIGNALED`
  - output a leftover writes in the grace period is kept
  - readers see the end of the output only once Status is final
  - a cancelled Stop or a timed-out Shutdown still ends in the kill
  - Stop and Shutdown report a cgroup not emptied (not one emptied but not removed)
  - Start during Shutdown
  - Shutdown with live streams
- TLS (`tlsconfig`):
  - refused: a cert from another CA or from a same-named CA with another key, a chain under
    a leaf or past the path length, an expired cert, the wrong EKU, no client cert, TLS 1.2,
    every other key exchange, a leaf that is not ML-DSA-87 on either side, a missing or
    wrong server name, and a server cert from the client CA
  - only an ML-DSA-87 CA and leaf load, and no key open to group or others
- Server:
  - authorization table per RPC, role, and owner, with unknown and not-yours giving
    identical responses
  - identity edge cases (empty CN, no OU, two OUs, unknown OU, an unverified or expired
    leaf) refused on every path
  - on both ports, TLS 1.3, our key exchange, and the port's ALPN, and no client cert
    refused
  - streaming end to end over each, a stream ending when the client cert expires, a
    disconnect ending the stream
  - Shutdown with stalled and with live streams
  - the encoded chunk size
  - allocations of both output handlers (gRPC and HTTP) not growing with the output
- Stop over gRPC on a job that ignores SIGTERM returns `DeadlineExceeded` at the server's
  cap, and the job is still killed.
- HTTP: the trailer for `eof` and `data-loss`, 405, the stream limit, that h2 and gRPC
  clients are refused and an HTTP/1.1 client on the gRPC port too, a client that stops
  reading dropped at the write deadline with a truncated body while one that keeps reading
  is served whole, and that a request with a body that never ends, routed or not, gets 400
  and a closed connection.
- CLI: every command against an in-process server, both output paths from two CLIs at once,
  Ctrl-C ending `logs` but not the job, a failed write to stdout exiting 1 with the job
  running on, `bob` getting the same `NotFound` as for an unknown job, usage errors, the TLS
  refusals the CLI decides, a redirect not followed, and data loss and an incomplete body
  exiting non-zero.
- End to end (`-tags e2e`, not part of `./...`): build the binaries with `-race`, run
  certgen and the real server, drive the CLI binary through every command, stream one job to
  three CLIs (one interrupted), then send the server SIGTERM with a job running and a CLI
  streaming it: the server exits 0, the stream ends complete, and the cgroup is gone.
- Checked only by reading (each noted in the code): the binaries' signal handling and
  shutdown bounds, and an inotify queue overflow.

## Tradeoffs

- File-backed output vs in-memory: the server's heap grows with streams, not with output;
  output sits in reclaimable page cache, up to the per-job cap. Costs a syscall per read and
  write, and output writes count against the server, not the job's `io.max` (see "Out of
  scope").
- Pipe plus copy vs the file as the job's stdout: one extra copy, but the job cannot rewrite
  its own output, and new data needs no inotify.
- `CLONE_INTO_CGROUP` vs a re-exec shim that joins the cgroup: needs a newer kernel and Go,
  but no window where the job runs unconfined, and less code.
- Main-process exit vs empty cgroup as the point that fixes the job's state: predictable
  status; descendants get SIGTERM and the grace period, not an open-ended wait.
- HTTP/1.1 output port vs gRPC only: a second port, listener, and set of TLS tests, for more
  throughput at less CPU (see "Performance"). Vs raw TLS: 1% to 6% slower, with framing,
  status, and end-of-stream from the stdlib instead of a protocol of our own.
- Cgroup sweep vs process-group signals: a process can leave its process group (`setsid`, as
  daemons do), and a process group ID can be reused once the group is empty. A job cannot
  leave its cgroup, because moving needs a write to root-owned `cgroup.procs` and the job's
  uid is unprivileged; only a setuid-root binary could break that (see `no_new_privs`). Jobs
  still get their own session, only to detach them from the server's terminal.
- `SecP384r1MLKEM1024` vs `X25519MLKEM768`, or ML-KEM-1024 alone:
  - For `X25519MLKEM768`: RFC 10024 marks it Recommended and calls it "widely deployed" [6];
    ours is not Recommended, and "is intended for high-security environments that require
    FIPS-approved mechanisms with an increased security margin". Filippo Valsorda's post on
    the advisory advises `X25519MLKEM768` for TLS [2].
  - For ML-KEM-1024 alone: the CNSA 2.0 profile for TLS 1.3 requires it, and
    `TLS_AES_256_GCM_SHA384` [5]. Go fixes the TLS 1.3 suites, so we cannot meet that
    profile, and we claim no CNSA or FIPS compliance.
  - Our call: a hybrid, so a flaw in ML-KEM or its code alone breaks nothing, with the
    largest ML-KEM parameter set; Go has one such group, so the curve is not a separate
    choice. It is also the one hybrid whose classical half is not a 256-bit curve: the
    advisory, as quoted in [2], lists "elliptic curves other than P-384 or P-521 for ECDH or
    ECDSA" among the algorithms to check for, and [2] reads that as doubt about 256-bit
    curves. Wide deployment buys nothing when both ends are ours. By the key share sizes,
    the larger group adds about 1 KB to a handshake.
- ML-DSA alone vs a classical signature, or both:
  - Against ML-DSA alone: Daniel J. Bernstein, "Exploiting ML-DSA bugs" [3]. The paper shows
    a small change to ML-DSA software that "interoperates with authentic ML-DSA, passes
    typical tests, and is exploitable in 1 second on 1 laptop core", and concludes (section
    9.5): "Using solo ML-DSA rather than Ed25519+ML-DSA would damage security, so don't do
    that". By its model (section 9.2), moving from Ed25519 to ML-DSA within the next 5
    years would also damage security; it gives no recommendation between Ed25519 and the
    pair.
  - For ML-DSA alone: Filippo Valsorda advises "get your private PKI to ML-DSA (or RSA
    3072/P-384 if you really can't do it)" [2] and calls composite signatures "a net
    negative": "Composite keys leak all over the API and application/configuration layer",
    and "The complexity cost is vastly higher than hybrid key exchange" [4]. The CNSA 2.0
    profile for TLS 1.3 (an Internet-Draft, so work in progress) accepts only ML-DSA-87 [5],
    and the advisory, as quoted in [2], names EdDSA among the algorithms not approved in
    CNSA.
  - Our call: ML-DSA-87 alone. The case against applies to us (the CA signature is the
    whole authorization scheme), and nothing signed today can be forged later (the
    signatures cover live handshakes and 30-day certs), which would favor a classical
    signature for now. But the advisory, as read in [2], puts 256-bit curves, Ed25519
    included, in doubt today, and [2] offers RSA 3072 or P-384 for a private PKI only "if
    you really can't do it"; with Go 1.27 we can. Go has no composite certificates, so
    "both" would be verifier code of our own; and `crypto/mldsa`, which we use as shipped,
    runs the ACVP and Wycheproof vectors.

## Out of scope

Future work, roughly grouped. Items that are simply deferred, with a clear fix, are also a
`// TODO:` in the code; open questions, design choices, and ideas for scale are noted there
without the label.

- Persistence, restart recovery, job listing, GC: each job keeps its output file until the
  server exits. After a crash the operator kills and removes the old job cgroups by hand;
  the server could instead kill them and remove each once empty.
- HA: jobs are children of one server and their records live in its memory, so a server
  restart loses them. HA needs job records and output in shared storage, and several workers
  behind a scheduler that marks a lost worker's jobs failed.
- systemd: the clean setup on a systemd host is a unit with `Delegate=cpu memory io`, with
  job cgroups under the unit's own: systemd stays the only writer of the tree above and
  enables the controllers. Not done here because it ties every run to a unit file and adds
  code for the server to move itself into a leaf cgroup (v2 allows no processes in a cgroup
  whose controllers are delegated to its children), while `sudo worker-server` is one
  command.
- `io.max` per disk:
  - cgroup v2 has no limit across disks, so a job spreading IO over several disks gets that
    many times the limit; dividing the rate among the disks a job can write, or confining
    each job to one disk, would fix it.
  - Idle loop devices (no backing file) are limited too, which costs a write each per job.
  - The startup probe resets any cap an operator set on the cgroup root itself.
  - A disk attached while the server runs is unlimited for every job that can reach it (it
    must be mounted with paths the job's uid can use) until restart; listening for block
    device uevents would fix it.
  - Buffered writes land in the page cache at memory speed and are throttled only at
    writeback, so a job can write a burst (bounded by its dirty pages within `memory.max`)
    faster than the cap, and reads served from the page cache are not limited; the cap holds
    on average and for direct IO.
- Faster kills of rare or malicious jobs: lift `cpu.max` and `io.max` after the freeze
  (a `// TODO:` in `cgroup.Kill`). A process dies only once its direct writes already
  queued under `io.max` have gone through. Ordinary jobs queue little, but a job that
  submits one buffer many times (from many threads, or through async IO) can queue without
  bound, so its Stop, and Shutdown, wait for that queue to drain at 50 MiB/s; other jobs
  are unaffected. An earlier version did this, with the IO gain measured only under a
  test cap far below the default. Thousands of processes under `cpu.max` also die slower
  without the lift.
- Configuration and per-job limits in the API, cert rotation, an OOM reason in Status, caps
  on connections (a `// TODO:` in `server.New`) and on jobs and streams per user
  (`MaxConcurrentStreams` is per connection), and a timeout for gRPC streams whose client
  stopped reading.
- A gRPC stream whose client stopped reading outlives its cert's expiry, since a blocked
  `Send` ignores the stream's deadline (a `// TODO:` in `server.New`).
- No revocation: certs are short-lived (30 days) instead. Adding it means checking a
  revocation list at the handshake and at each RPC, and cancelling the streams open for a
  revoked cert, as the expiry deadline does now; unlike expiry, that needs the server to
  track its open streams per cert.
- The CLI on Windows: it builds, but refuses every key file, since Go reports Windows file
  modes as 0666; checking the file's ACL instead would fix it.
- A refused client cert often reaches the CLI as "connection reset" rather than the TLS
  alert: in TLS 1.3 the client's first request is already on the wire when the server checks
  the cert and closes, so the reset can overtake the alert. A lingering close on the server
  (half-close, then drain briefly) might deliver it, but that close happens inside grpc-go
  and `net/http`, so it needs our own handshake on the listeners.
- A `start` interrupted after the server acted loses the job's ID. Fix: the client picks the
  ID (a random one, sent in `StartRequest`, a duplicate refused), so it knows the ID before
  the call and a retried Start cannot create a second job.
- One Manager per host, by convention only: every Manager hands out the same job uids and
  may remove its cgroup root at Shutdown, so two at once would interfere. A second
  `worker-server` fails on its fixed ports; an embedder gets no such guard. A lock on the
  cgroup root would guard only that root; one per host needs a host-wide lock, which the
  tests would have to work around (they run Managers on separate roots, from packages
  tested in parallel).
- A main process stuck in the kernel (e.g. on a hung disk or network mount) never exits, so
  the job never ends: its waiter goroutine, and the goroutine `Manager.Shutdown` starts to
  wait for the waiters, outlive Shutdown. Waiting on a pidfd that Shutdown can close,
  instead of `cmd.Wait`, would end them.
- The output file: create it with `O_TMPFILE` (unlinked from birth), so a crash between
  create and unlink cannot leave it behind. Job output writes count against the server's IO,
  not the job's `io.max`; writing from inside the job's cgroup would fix that.
- A benchmark of the heap held per stalled stream, which would settle the gRPC chunk size
  (see "Other paths" in [docs/performance.md](performance.md)).
- Start does not see its `ctx` once the job's setup has begun, so an exec stuck on a hung
  mount holds its RPC and `Server.Shutdown`; exec on a goroutine the Manager owns instead.

### Isolation (ideas; the challenge does not ask for it)

Each job has its own uid (no supplementary groups), which the stop and authorization
requirements need, and its own session, which only detaches it from the server's terminal.
Beyond that, jobs are not isolated from each other or the host. Ideas, roughly in order of
value:

- Namespaces: a private `/tmp` (mount namespace; job uids restart with the server, so a new
  job can inherit an old job's files there), PID (jobs see each other's processes and argv
  in `/proc`), network, and IPC; chroot; user namespaces inside jobs.
- `no_new_privs`, so setuid binaries cannot run with their owner's privileges (Go has no
  `SysProcAttr` field for it).
- `pids.max`, so a job cannot fork until the host runs out of pids.
- umask 077 for jobs: today they inherit the server's (usually 022), so their files in the
  shared `/tmp` are readable by other jobs.
- `oom_score_adj` reset to 0 for jobs: they inherit the server's, and at -1000 the OOM
  killer skips them, even with `memory.oom.group`.
- stdin, env, and cwd from the request.
- A rootless server: under systemd cgroup delegation jobs share the server's uid and could
  raise their own limits, so it would also need Docker-style isolation (namespaces, a
  read-only cgroupfs, dropped capabilities).

## Sources

1. NSA, press release announcing the advisory, Dec. 2026:
   https://www.nsa.gov/Press-Room/Press-Releases-Statements/Press-Release-View/Article/4662430/nsa-advises-immediate-transition-to-post-quantum-cryptography-to-protect-nation/
2. Filippo Valsorda, "What to Make of the NSA Advisory", 2 Dec 2026:
   https://words.filippo.io/nsa-advisory/
3. Daniel J. Bernstein, "Exploiting ML-DSA bugs", 1 June 2026:
   https://cr.yp.to/papers/mldsa-20260601.pdf
4. Filippo Valsorda, "Re: Composite ML-DSA", IETF TLS working group mailing list, 15 Apr
   2026: https://mailarchive.ietf.org/arch/msg/tls/oh3jmmkHzHdp1hk4R4M9QjkmvBk/
5. A. Becker and M. Jenkins, "Commercial National Security Algorithm (CNSA) Suite 2.0
   Profile for TLS 1.3", Internet-Draft draft-becker-cnsa2-tls-profile-06, 30 Oct 2026
   (work in progress): https://www.ietf.org/archive/id/draft-becker-cnsa2-tls-profile-06.html
6. K. Kwiatkowski, P. Kampanakis, B. E. Westerbaan, and D. Stebila, "Post-Quantum
   Traditional (PQ/T) Hybrid Key Agreement Mechanisms for TLS 1.3", RFC 10024, Aug. 2026:
   https://www.rfc-editor.org/rfc/rfc10024
7. Teleport, "Update on Post-Quantum Cryptography Support in Teleport", 3 Dec 2026:
   https://goteleport.com/blog/post-quantum-cryptography-support/
