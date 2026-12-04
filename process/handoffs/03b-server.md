# Handoff 03b: `api/v1`, `internal/server`, and `cmd/worker-server`

Mode: code. Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`
(last commit `tls: post-quantum mTLS configs and dev certificates`). Do not commit, and do
not create branches or worktrees; Lev reviews the working tree. Touch only `api/v1/`,
`internal/server/`, `cmd/worker-server/`, and `go.mod`/`go.sum` (add
google.golang.org/grpc and google.golang.org/protobuf, the only allowed new dependencies).
If `pkg/job`, `internal/output`, or `internal/tlsconfig` lacks something you need, stop and
report rather than change them.

Read first: `CLAUDE.md`, then `docs/design.md`: section 1 (all), section 2 (Library, gRPC,
HTTP, CLI, Packages, Hardcoded values), section 3 (Concurrency, Security, Output), section 4
(the HTTP and gRPC numbers), sections 5 and 6, section 7 (Server, HTTP). Then the doc
comments of `pkg/job`, `internal/output`, and `internal/tlsconfig`, which this builds on.
The design is decided; implement it. If something in it is wrong or cannot be built as
written, stop and report.

## How to judge choices

Lev's bar: simple, even simplistic, with clear TODOs for what is left out. Lean "worse is
better": a rare case gets an error plus a `// TODO:`, not machinery. No wrappers (no
function that only forwards, no helper only for a test), no interfaces made for mocking,
basic types unless a type earns its keep, intention-revealing names, comments that say
why, cleanup as plain statements (never calls with side effects inside `errors.Join`'s
arguments). This is an interview challenge, not a framework: hardcode values (design
section 2's table) with the challenge's `// TODO: Add configuration system.` in
`cmd/worker-server`.

## What to build

1. `api/v1`: the proto in design section 2, with generated Go code committed and a
   `//go:generate` line that pins `protoc-gen-go` and `protoc-gen-go-grpc` versions (for
   example via `go run <module>@<version>`) and records the `protoc` version used.
2. `internal/server`, gRPC and HTTP on one `job.Manager`:
   - Identity, once per RPC (a unary and a stream interceptor) and once per HTTP request:
     read the leaf of `ConnectionState().VerifiedChains[0]`, never `PeerCertificates`
     (filippo). Non-empty CN is the user, exactly one OU, `admin` or `user`, is the role;
     anything else is `PermissionDenied` (HTTP 403).
   - One authorization helper: anyone may Start; `admin` may act on any job, `user` only on
     its own; someone else's job is `NotFound` with the same message as an unknown one.
     It reads `Status.Owner` first, so Stop on someone else's ended job is `NotFound`, not
     `FailedPrecondition`.
   - Errors map to gRPC codes only here, per design section 2's table (pkg/job's
     sentinels, ctx errors via `status.FromContextError`, anything else `Internal`).
   - `StreamOutput`: 32764-byte chunks from one reused buffer, ends with OK at EOF or
     `DataLoss`; server keepalive and `MaxConcurrentStreams` per the design.
   - HTTP: `GET /v1/jobs/{id}/output` on the second port, HTTP/1.1 only (ALPN `http/1.1`
     on the same `tlsconfig.Server` config, `h2` for gRPC), chunked body in 256 KiB writes,
     the `Job-Output` trailer (`eof` or `data-loss`), 403/404/405/503, a 256-stream
     semaphore, header timeout and per-write deadline per the design.
3. `cmd/worker-server`: loads `certs/dev/` through `tlsconfig.Server`, `job.NewManager(
   cgroup.DefaultRoot)`, serves both ports, and on SIGINT/SIGTERM runs the design's
   Shutdown order (Manager.Shutdown bounded, then gRPC `GracefulStop` falling back to
   `Stop`, HTTP `Shutdown` falling back to `Close`). Logs with the `log` package.

## Tests

Design section 7, Server and HTTP. Table subtests, `-race`, no sleeps for sync, hang
guards, leak checks. Mint certs with `tlsconfig.NewCA` and `Issue(pkix.Name{...},
dnsNames, x509.ExtKeyUsageClientAuth, notBefore, notAfter)` in `t.TempDir()`; `Issue`
refuses a leaf without exactly one of serverAuth or clientAuth, so every identity-edge
leaf (empty CN, no OU, two OUs, unknown OU) still carries clientAuth. Clients dial
`localhost:<port>` (the server cert names `localhost`; `tlsconfig.Client` leaves
`ServerName` to the dialer). Tests that start real jobs need Linux and root and skip
elsewhere; identity and authorization tables should not need either if the code allows it
without an interface made for tests.

## Running

```sh
rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:job-worker/
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd job-worker && GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu 1,8 -timeout 900s ./...'
```

If the control socket is gone, reopen it with `gcloud compute ssh agent-smith --zone
us-west1-b -- -o ControlMaster=yes -o ControlPath=$HOME/.ssh/cm-agent-smith -o
ControlPersist=12h -N -f`. Leave no `jobworker*` cgroups or processes behind.

## Acceptance

- Tests pass as root on the test machine with `-race -count=3 -cpu 1,8`; on the Mac
  `go test -race ./...` passes.
- gofmt, vet (both GOOS), and `go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...`
  clean; generated code matches a fresh `go generate`.
- Report: files and sizes; the exported API; test commands with summarized output; the
  weakest assumption; anything in the design that should change.
