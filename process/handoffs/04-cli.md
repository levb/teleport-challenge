# Handoff 04: `cmd/worker`, the CLI

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main` (last commit
`all: OOM kills the whole job, streams end at cert expiry, limits tested`). Do not commit,
and do not create branches or worktrees; Lev reviews the working tree. Touch only
`cmd/worker/`. The coordinator owns `docs/design.md` and `README.md`. If `api/v1`,
`internal/tlsconfig`, or `internal/server` lacks something you need, stop and report.

Read first: `CLAUDE.md` (including the test roles under Personas), then `docs/design.md`
section 1, section 2 (gRPC, HTTP, CLI, Packages, Hardcoded values: "CLI deadlines"), section
3 (Security), section 7 (CLI end to end). Then the doc comments of `api/v1`,
`internal/tlsconfig`, and `internal/server`, and `internal/server/server_test.go`'s
`newClient`, which already dials both ports the way the CLI must.

## Order (tests first)

1. kozlovic and filippo write the tests (mode: code, test files only), in parallel, red:
   they compile against the `run` signature below and fail until the CLI exists.
2. bradfitz writes `cmd/worker` to make them pass (mode: code). Do not weaken a test; if one
   is wrong, say why in the report and fix it only if it is plainly a test bug. The report
   also reviews the tests for style and simplicity (bradfitz's test-review role).
3. Reviews: lieut-data (CLI UX, flags, exit codes, test style), filippo and djb together on
   the client TLS setup, djb last as the final reviewer of the tests. One fix round.

## The contract the tests and the code share

- `func run(ctx context.Context, args []string, stdout, stderr io.Writer) int` in package
  `main`; `args` excludes the program name; it returns the exit code. `main` is
  `signal.NotifyContext` on SIGINT and SIGTERM, then `os.Exit(run(ctx, os.Args[1:],
  os.Stdout, os.Stderr))`. No `os.Exit`, `log.Fatal`, or global flag set inside `run`: a
  `flag.NewFlagSet` per call, writing usage to `stderr`.
- Commands, as design section 2 shows: `start -- <argv...>` prints only the job ID and a
  newline; `stop <id>`; `status <id>`; `logs [--http] <id>`. Global flags before the
  command: `--addr`, `--http-addr`, `--ca`, `--cert`, `--key`, defaulting to
  `localhost:8443`, `localhost:8444`, `certs/dev/server-ca.crt`, `certs/dev/alice.crt`,
  `certs/dev/alice.key`.
- Exit codes: 0 success; 2 usage errors (unknown command, missing or extra arguments, bad
  flags), as `flag` does; 1 for everything else, with one line on `stderr` naming the
  gRPC code or HTTP status and the server's message. Nothing else on `stderr` on success.
- `status` prints a few `key: value` lines (state, exit code or signal when ended, owner,
  started, ended when ended, times in RFC 3339 UTC); the test authors pin the exact text.
- `logs` writes the job's bytes to `stdout` raw and unbuffered beyond one chunk (binary-safe:
  the bytes out equal the bytes the job wrote), from the start until the job ends, and
  exits 0 on a clean end. It exits 1 after printing what was saved when the gRPC stream ends
  `DataLoss`, when the HTTP trailer says `data-loss`, or when the HTTP body ends with no
  `Job-Output` trailer at all (an incomplete body). Cancelling `ctx` (Ctrl-C) ends `logs`
  only; the job keeps running. The test authors pick its exit code (1 or 130) and pin it.
- Deadlines: 5 s for start and status, 15 s for stop, none for logs (design's table), set
  inside `run` on `ctx`.
- TLS: `tlsconfig.Client(cert, key, ca)`; the dial address supplies `ServerName`. The HTTP
  transport offers ALPN `http/1.1` only and no HTTP/2, as `newClient` does.

## Tests (step 1)

Linux and root for anything that runs jobs, skipping cleanly elsewhere; table subtests,
`-race`, hang guards, no sleeps for sync. Start a real `internal/server` in-process on
`localhost:0` ports, on a `job.Manager` over a test cgroup root (see how
`internal/server`'s tests do it), with certs minted by `tlsconfig.NewCA` and `Issue` in
`t.TempDir()`, and call `run` with those paths and addresses. No binaries are built.

Shared helper, owned by kozlovic in `cmd/worker/helpers_test.go`, which filippo may call
but not edit (agree on anything more through the coordinator):

```go
type testServer struct {
	grpcAddr, httpAddr string
	dir                string      // server-ca.crt, and <user>.crt/.key for alice, bob, admin
	serverCA, clientCA *tlsconfig.CA // to mint more certs
}
func newTestServer(t *testing.T) *testServer
// cli runs run(ctx, args) as user with the server's addresses and user's cert and key.
func (s *testServer) cli(t *testing.T, ctx context.Context, user string, args ...string) (stdout, stderr []byte, code int)
```

- kozlovic, `cmd/worker/cli_test.go`: each command's happy path and output text; usage
  errors (exit 2); `start` with a relative path (InvalidArgument, exit 1); `logs` over gRPC
  and `--http` from two concurrent CLIs, byte-identical and binary-safe; `logs` on a job
  still running that ends later; `logs` cancelled by `ctx` exits as pinned and the job is
  still `RUNNING`; `stop` then `status` shows `STOPPED`; `bob` gets the same `NotFound`
  line for alice's job as for an unknown ID, on every command and both ports; `admin` sees
  alice's job. The DataLoss and missing-trailer exit codes, if they can be reached without
  new machinery (the output cap is 1 GiB; a TODO is fine for what cannot).
- filippo, `cmd/worker/tls_test.go`: the CLI refuses a server whose cert is signed by the
  client CA, and one signed by a CA that is not `--ca`; a `--ca` that is not an ML-DSA-87
  CA cert, and a key file with group or other permission bits, fail before dialing with a
  clear message; the server refuses a CLI cert from an unknown CA on both ports (exit 1,
  PermissionDenied or a handshake error, not a hang). Rows only where the CLI's own code
  decides; what `internal/tlsconfig` and `internal/server` already test is not repeated.

## Code (step 2)

Lev's bar: simple, even simplistic, with clear TODOs for what is left out ("worse is
better", about 2 on a 1-5 scale toward New Jersey): an error plus a `// TODO:` for rare
cases, no wrappers, no interfaces made for tests, basic types, intention-revealing names,
comments that say why. Flags with `flag` only. One file if it reads well. It builds on any
OS (`GOOS=windows go vet` clean); the Windows key-mode TODO is already in the design.

## Running

```sh
rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:<name>-cli/
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd <name>-cli && GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu 1,8 -timeout 900s ./cmd/worker/...'
```

Each agent uses its own directory (`~/kozlovic-cli/`, `~/filippo-cli/`, `~/bradfitz-cli/`)
and removes it afterwards, leaving no `jobworker*` cgroups, files, or processes. If the
control socket is gone, reopen it with `gcloud compute ssh agent-smith --zone us-west1-b
-- -o ControlMaster=yes -o ControlPath=$HOME/.ssh/cm-agent-smith -o ControlPersist=12h -N
-f`. Build staticcheck for the Mac and run it with `GOOS=linux` for the Linux pass.

## Acceptance

Tests pass as root on the test machine with `-race -count=3 -cpu 1,8`; `go test -race ./...`
passes on the Mac (Linux-only tests skip); gofmt, vet (darwin, linux, windows), and
staticcheck v0.8.2 clean; ASCII only. Report: files and sizes, test commands with
summarized output, the open points you decided and how, and the weakest assumption.

## Added: end-to-end test and demo (Lev)

- kozlovic, `e2e/e2e_test.go` (package `e2e`, `//go:build e2e && linux`, so `go test ./...`
  never runs it): build `./cmd/...` into a temp dir, run `certgen` there, start the real
  `worker-server` as root from that dir (it reads `certs/dev/` relative to its cwd and
  listens on the fixed `localhost:8443` and `:8444`, and uses the real
  `/sys/fs/cgroup/jobworker`; skip with a clear message if a port is taken or that cgroup
  exists), then drive the `worker` binary as a user would: start a job, `logs` and
  `logs --http` from two CLIs at once (byte-identical), status, stop, status STOPPED, bob
  gets NotFound for alice's job, admin sees it, exit codes. Then SIGTERM the server: it
  exits 0 and leaves no `jobworker` cgroup. How root is obtained (the test binary under
  `-exec sudo` building as `SUDO_USER`, or a non-root test starting the server through
  `sudo -n`) is your call; the run command goes in the file's doc comment.
- The coordinator writes `demo.sh` at the root and documents both in `README.md`.
