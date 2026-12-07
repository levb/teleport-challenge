# Handoff 02b: `pkg/job`

Mode: code. Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`
(last commit `cgroup: job cgroups with limits, kill, and wait`). Do not commit, and do not
create branches or worktrees; Lev reviews the working tree. Touch only `pkg/job/`. If
`internal/cgroup` or `internal/output` lacks something you need, stop and report rather
than change them.

Read first: `CLAUDE.md`; `docs/design.md` sections 1 (all), 2 (Library, Packages,
Hardcoded values), 3 (Concurrency, Security, Dispatch, Output), 6 (Out of scope), 7
(Testing: Start validation, State table, Jobs); then the doc comments of
`internal/cgroup/cgroup.go` and `internal/output/stream.go`, which this package is built
on. The design is decided; implement it. If something in it is wrong or cannot be built as
written, stop and report.

## How to judge choices

Lev's bar: simple, even simplistic, with clear TODOs for what is left out. Lean "worse is
better": for a rare case, return an error (and log it) plus a `// TODO:` with the plan,
rather than recovery machinery. Correct and secure first, but no production hardening the
challenge does not ask for. Also:

- Fewer wrappers: no function that only forwards to another, and no helper whose only
  reason to exist is a test (parameterize the real function instead).
- Intention-revealing names; comments that say why, not what.
- Dependencies passed explicitly. A child object gets copies of the read-only things it
  needs at construction, not a pointer back to its parent; operations that change a
  registry (the job table) are methods of the registry.

## What the package does

The API is in design section 2 (`Manager`, `Config`, `Status`, `State`, the errors).
Linux only (`//go:build linux`); the CLI does not import it.

- `NewManager`: defaults for zero `Config` fields (`CgroupRoot`
  `/sys/fs/cgroup/jobworker`, `Grace` 5 s, `Logger` `slog.Default()`); `cgroup.Setup`, log
  the skipped disks; it fails when Setup fails (no disk takes `io.max`, leftovers from a
  crash, an old kernel).
- `Start`: validate (`ErrInvalid`: empty argv, relative `argv[0]`, empty owner), refuse
  after Shutdown began (`ErrShutdown`), take a uid (`0x70000000 + n`, n < 65536, no wrap,
  `ErrNoUIDs`), `Create` the cgroup named by the job ID, `output.Capture`, and start the
  child as design section 3 (Dispatch, Start) says: `SysProcAttr{Setsid, UseCgroupFD,
  CgroupFD: g.FD(), Credential{Uid, Gid, Groups: []}}`, empty env, cwd `/`, stdin
  `/dev/null`, stdout and stderr the pipe. Close the pipe's write end after trying to
  start, whatever happened. A failed Start leaves no job, no cgroup, and no goroutine.
- The waiter goroutine, one per job: `cmd.Wait`, fix the state (design section 1, Status:
  the wait status plus the `killed` flag decide STOPPED or KILLED), terminate what is left,
  `g.Wait`, `stream.Finish`, wait for `stream.Done()`, `root.Remove(g)`.
- Terminate (Stop, Shutdown, and the waiter): runs once per job (`terminating` flag under
  `job.mu`); `g.Signal(SIGTERM)`, then a `time.AfterFunc(Grace)` that sets `killed` under
  `job.mu` and calls `g.Kill()`, stopped once the cgroup is empty.
- `Stop` waits until the cgroup is empty or its `ctx` ends; a cancelled `ctx` ends only the
  wait. Stop on an ended job: `ErrEnded`. `Status` never blocks. `Output` returns
  `stream.NewReader(ctx)`; `ErrOutputLost` is `output.ErrLost`.
- `Shutdown`: refuse new Starts, terminate every job, wait for the waiters (bounded by
  `ctx`), then `root.Close()`. Start's race with Shutdown is in design section 3
  (Concurrency): check `closing` twice, kill the job if Shutdown began meanwhile.

## The cgroup and output contracts you build on

- `g.Wait(ctx)` returns nil once the cgroup is empty or removed. It re-runs `Kill` each
  time the cgroup reports itself frozen; if that fails it returns the error, because a
  frozen cgroup sends no further event. Decide what the waiter does then (log it and keep
  the job's cgroup, or retry), pick the simplest correct option, and say why.
- `Kill`, `Signal`, and `Remove` on a removed cgroup return an error wrapping
  `fs.ErrNotExist`: the job is done, not an error for Stop.
- `g.FD()` must not be used concurrently with or after `root.Remove(g)`.
- `output.Capture`'s write end must be closed after the start attempt, or the writer never
  exits. `Stream.Close` only after every reader is gone; the design keeps each job's output
  until the server exits, so you may never call it (say so in a TODO).

## Tests

Linux, root, cgroup v2; skip cleanly elsewhere. Each test uses its own `Config.CgroupRoot`
(`/sys/fs/cgroup/jobworker-test-<random>`, which `cgroup.Setup` accepts) and a short
`Grace`. Table subtests where there is more than one case, `-race`, no `time.Sleep` for
synchronization, a hang guard on every wait, a goroutine leak check, and nothing left
behind (cgroups, processes). Cover design section 7's Start validation table, State table,
and Jobs list; `internal/cgroup` already covers hostile process trees, so here test them
through the Manager only where the Manager adds behavior (Stop, the states, the grace
period). Helpers re-execute the test binary or use `/bin/sleep`, `/bin/true`, and `dd`; no
shell scripts.

## Running

As in `02a-cgroup.md`, but run single-CPU with `-cpu 1`, not `GOMAXPROCS=1`, which `sudo`
drops:

```sh
rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:job-worker/
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd job-worker && GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu 1,8 -timeout 600s ./...'
```

If the control socket is gone, reopen it with `gcloud compute ssh agent-smith --zone
us-west1-b -- -o ControlMaster=yes -o ControlPath=$HOME/.ssh/cm-agent-smith -o
ControlPersist=12h -N -f`.

## Acceptance

- Tests pass as root with `-race -count=3 -cpu 1,8`; on the Mac `go test ./...` still
  passes.
- gofmt, vet (both GOOS), and `go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...`
  clean.
- No `jobworker*` cgroups and no stray processes on the machine afterwards.
- Report: files and sizes; the exported API as built; test commands with summarized
  output; the choice for a failed frozen re-kill; the weakest assumption; anything in the
  design that should change.
