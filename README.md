# job-worker

Lev Brouk's submission for Teleport's systems challenge, the Job Worker at Level 5
([`docs/challenge.md`](docs/challenge.md)): a Go library, server, and CLI that run
arbitrary Linux processes as jobs, with resource limits, streamed output, and mTLS.

## Design in brief

The full design is [`docs/design.md`](docs/design.md); its Overview gives the whole picture
in one screen. In short:

- **Jobs.** `job` keeps an in-memory table of jobs. Each job is a process, and
  everything it starts, cloned straight into its own cgroup v2 (`CLONE_INTO_CGROUP`) with
  hardcoded CPU, memory (no swap), and disk IO limits, and run under a uid of its own with
  no supplementary groups, so it cannot raise its limits, leave its cgroup, or touch other
  jobs or the server.
- **Stop** sends SIGTERM to every process in the cgroup, then, after a grace period,
  freezes the cgroup and kills it, sweeping with pidfds so a reused pid is never
  signalled. "Including descendants" is the cgroup, not a process group.

  <img src="docs/img/stop.svg" width="640" alt="Stop: SIGTERM to the whole cgroup, then freeze and kill after the grace period">
- **Output.** stdout and stderr share one pipe, copied into an unlinked 0600 file. Any
  number of readers stream it from the first byte; a commit wakes all waiting readers with
  one channel close, so there is no polling and no per-reader goroutine on the writer side.

  <img src="docs/img/output.svg" width="640" alt="Output, left to right: job, pipe, writer, file, and three readers with their own offsets; then a job nobody reads and an ended one">
- **API.** gRPC for start, stop, status, and streaming output, plus an HTTP/1.1 chunked
  endpoint for output on a second port: it streams at a third to two thirds the CPU of
  gRPC (see "Performance" in the design).
- **Security.** mTLS only, TLS 1.3, post-quantum with the largest parameter sets: ML-DSA-87
  certificates and ML-KEM-1024 key exchange (hybrid with P-384), no classical fallback,
  motivated by the NSA's Dec. 2026 PQC advisory (see "Sources" in the design). We control
  both ends and are not at scale, so the bigger handshake (about 27 KB of keys and
  signatures against 0.5 KB) is no concern. Separate server and client CAs. The client cert
  is the identity: CN is the user, OU is the role (`admin` sees every job, `user` only its
  own).
- **Left out, on purpose:** persistence, configuration, namespaces, and more, listed in
  the design's "Tradeoffs" and "Out of scope" sections; those simply deferred, with a clear
  fix, are also a `// TODO:` in the code.

## What is where

| Path | What |
|---|---|
| `docs/challenge.md` | The challenge text, verbatim |
| `docs/design.md` | The design doc: decisions, interfaces, concurrency, performance, what is out of scope |
| `docs/img/` | The two animations in "Design in brief" |
| `docs/performance.md` | The benchmark results that back the design's performance choices, and how to rerun them |
| `output` | A job's output: pipe to unlinked file, many readers, broadcast wakeup |
| `cgroup` | cgroup v2: setup, per-job limits, pidfd signal sweep, kill, wait |
| `job` | The library: `Manager` with Start, Stop, Status, Output, Shutdown |
| `tlsconfig` | mTLS configs for both ends, key-file checks, CA and cert minting |
| `cmd/certgen` | Writes the dev CAs and certs to `certs/dev/` (not committed) |
| `api/v1`, `server`, `cmd/worker-server` | The gRPC and HTTP server |
| `cmd/worker` | The CLI |
| `testutil` | Test helpers shared by the packages' tests |
| `e2e` | An end-to-end test of the real binaries (build tag `e2e`) |
| `demo.sh` | A walkthrough of the demo below, for people |
| `.github/workflows/ci.yml` | CI on GitHub's Ubuntu runner: gofmt, vet, staticcheck, the tests as a user and as root, and the end-to-end test |
| `CLAUDE.md`, `process/` | How this was built: see below |

Read in the order the commits went in: design, output, cgroup, job, tls, server, CLI. Each
package's doc comment says what it guarantees; the tests are the examples.

## Build, test, and run

Requirements: Go 1.27 (the `toolchain` line in `go.mod` fetches it), Linux 5.14+ with
cgroup v2 and the cpu, memory, and io controllers, and root on the host for the server and
the cgroup and job tests. Not in a container: the server needs the real root cgroup, and
as root in a container it, and those tests, fail with an error that says so. The CLI and
`tlsconfig` build on any OS.

```sh
go test -race ./...                                    # not root: Linux-only tests skip
go test -exec sudo -race -count=1 -timeout 300s ./...  # on Linux, as root: everything
go test -exec sudo -tags e2e -race -count=1 ./e2e/     # the real binaries, end to end
```

The end-to-end test builds `./cmd/...`, runs certgen and the real `worker-server` on
`localhost:8443` and `:8444` with the real `/sys/fs/cgroup/jobworker`, drives the `worker`
binary through every command, and shuts the server down with SIGTERM while a job runs and
a CLI streams it, whose stream must end complete. It skips if a port is taken or that
cgroup exists; `go test ./...` never runs it. If `go` is not on the PATH that sudo gives
root, it fails saying so: run it with `-exec "sudo env PATH=$PATH"`.

`./demo.sh` runs the demo below on Linux, printing each command first: it builds into
`bin/`, makes the dev certs if missing, starts the server through `sudo`, walks through
the CLI as alice, bob, and admin, then stops the server. By hand:

```sh
go run ./cmd/certgen                                  # once: dev CAs and certs, certs/dev/
go build -o bin/ ./cmd/...
sudo bin/worker-server                                # root; localhost:8443 and :8444
bin/worker start -- /usr/bin/find / -name "*.go"      # prints the job ID, as alice
bin/worker logs <id>                                  # output from the start, follows
bin/worker logs --http <id>                           # the same, over the HTTP port
bin/worker status <id>
bin/worker stop <id>
bin/worker --user bob status <id>                     # NotFound
```

The server refuses to start while job cgroups from a previous run remain; it names them
and says how to remove them. On a clean exit it stops every job and removes
`/sys/fs/cgroup/jobworker`.
The CLI exits 0 on success, 2 on a usage error, 130 when interrupted, and 1 otherwise,
with one line on stderr naming the gRPC code or HTTP status. Inspecting the certs needs
OpenSSL 3.5 or later, which knows ML-DSA (`openssl x509 -in certs/dev/server.crt -text`).

## How it was built

With AI agents, and in the open: the repo includes the process, so reviewers can see how
the work was done. `CLAUDE.md` is the instruction file the coordinating agent works from.
`process/` holds the background (`CONTEXT.md`), the original plan (`HANDOFF.md`, since
superseded), the reviewer and coder personas (`agents/`), the brief for every phase and
review round (`handoffs/`), and every prompt Lev typed (`prompts/`). Each phase was coded
by one persona, reviewed by others, fixed once, then reviewed by Lev before its commit.
