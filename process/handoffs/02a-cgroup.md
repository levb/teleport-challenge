# Handoff 02a: `internal/cgroup`

Mode: code. Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`
(last commit `output: job output stream`). Do not commit, and do not create branches or
worktrees; Lev reviews the working tree. Touch only `internal/cgroup/` (and `go.mod` only if
the toolchain needs it; no dependencies).

Read first: `CLAUDE.md`, then `docs/design.md`: section 1 (Dispatch), section 2 (Hardcoded
values), section 3 (Concurrency, Security, Dispatch), section 6 (Out of scope), section 7
(Testing, Jobs). The design is decided; implement it. If something in it is wrong or cannot
be built as written, stop and report. `pkg/job` (the next step, not yours) will use this
package; keep the API to what it needs.

## What the package does

The job manager's view of cgroup v2, Linux only (`//go:build linux` on every file):

1. Setup, at server start, for a given root path (the server passes
   `/sys/fs/cgroup/jobworker`; tests pass their own):
   - Enable `+io` in `/sys/fs/cgroup/cgroup.subtree_control` if missing (Ubuntu 24.04
     enables only cpu, memory, and pids). Do not touch other controllers.
   - Create the root with `+cpu +memory +io` in its `cgroup.subtree_control`.
   - Remove leftovers from a crash: kill each child cgroup, wait until it is empty
     (bounded), and remove it. Job cgroups are flat (a job's uid cannot create children).
   - Find the disks: every `/sys/block/*/dev` (`MAJ:MIN`; whole disks, loop devices
     included; partitions are rejected with `ENODEV`). Decide once, at setup, which disks
     take `io.max`, for example by writing it in a probe cgroup, so the result is
     immutable afterwards and needs no lock. The library does not log; give the caller the
     list of skipped disks so the server can log it once.
2. Per job:
   - Create `<root>/<name>` and write the limits: `cpu.max 50000 100000`, `memory.max`
     512 MiB, `memory.swap.max 0`, and an `io.max` line `rbps=52428800 wbps=52428800` per
     disk. The values are constants here, with a `// TODO:` for per-job limits.
   - An open directory fd for `SysProcAttr{UseCgroupFD: true, CgroupFD: fd}`
     (`CLONE_INTO_CGROUP`). The job package launches the process; your tests launch their
     own processes the same way.
   - Signal sweep, one helper for any signal: read `cgroup.procs`, pin each pid with a
     pidfd (`os.FindProcess`, which uses a pidfd on Linux), skip it unless
     `/proc/<pid>/cgroup` still names this cgroup, and signal through the pidfd. A reused pid
     is never signalled: either the check fails or the pidfd points at the dead process.
   - Kill: write `cgroup.kill`, then a SIGKILL sweep. `cgroup.kill` alone skips a process
     whose main thread has exited while another thread runs (verified on Linux 7.0), so the
     sweep is required, and it is repeated on each `cgroup.events` change until the cgroup
     is empty.
   - Wait until empty: arm an inotify watch on `cgroup.events` (`IN_MODIFY`) before reading
     `populated`, so an already-empty cgroup is not missed. Put the inotify fd in Go's poller
     (`syscall.InotifyInit1(IN_NONBLOCK|IN_CLOEXEC)`, then `os.NewFile`), so a blocked wait
     parks without a thread and closing the fd unblocks it: Shutdown must be able to end a
     wait this way. No polling, no sleeps. The kill above needs a hook on each change; the
     shape is yours (for example the wait takes a function to run on each change).
   - Remove: `rmdir`, once empty.
3. Errors wrapped with `%w` and the path; nothing panics.

The job package will own the goroutines and timers (waiter, kill timer). This package has
no goroutines of its own unless one is unavoidable; if it has one, it must have an owner
and an exit path.

## Facts verified on the test machine (agent-smith, Linux 7.0)

- `+io` can be enabled at the root; `io.max` is accepted on sda and loop0-7 and rejected
  on the partition 8:1 with `ENODEV`.
- With a 50 MiB/s `io.max`, `dd oflag=direct` ran at 53.4 MB/s.
- inotify fires on `cgroup.events` after `cgroup.kill` and after a cgroup empties by
  itself; `rmdir` right after `populated 0` succeeds; closing the inotify fd unblocks a
  blocked read.
- A process whose thread-group leader has exited while another thread runs survives
  `cgroup.kill`; `os.FindProcess` plus `Signal(SIGKILL)` kills it. A reproducer in C is in
  `~/src/github.com/levb/job-worker-notes/research/spike/c/leader.c`, and the spike that
  found it in `.../spike/main.go`. For the tests, reproduce it without cgo, for example by
  re-executing the test binary as a helper that locks its main goroutine to the main
  thread and calls `syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)` there after starting
  another goroutine that keeps running.
- An OOM kill shows `oom_kill 1` in `memory.events` and the process dies of SIGKILL.

## Tests

Linux, root, cgroup v2; skip cleanly (with the reason) anywhere else. Each test uses its
own root under `/sys/fs/cgroup/` (for example `jobworker-test-<random>`), removed at
cleanup, and kills everything it starts. Table subtests where there is more than one case,
all `-race`, no `time.Sleep` for synchronization, a hang guard on every wait, and a
goroutine leak check.

- Setup: creates the root with the controllers; removes leftover children, including one
  with a live process in it; reports partitions or other rejected disks as skipped.
- Limits: the files hold the expected values; a process started into the cgroup
  (`UseCgroupFD`) is in it; `io.max` holds a direct write to roughly the limit (allow
  generous slack, and skip this one when no disk took `io.max`); `memory.max` OOM-kills a
  process that allocates past it.
- Sweep: SIGTERM reaches every process in the cgroup, including a child that called
  `setsid`; nothing outside the cgroup is signalled; a pid that left the cgroup is skipped.
- Kill: empties a cgroup with several processes, with a `setsid` grandchild, and with the
  exited-leader helper (which `cgroup.kill` alone does not kill: assert that too).
- Wait: returns at once for an empty cgroup; returns when the last process exits on its
  own; returns when killed; returns when the watch is closed from another goroutine.
- Remove: succeeds once empty.

Helpers for the tests should re-execute the test binary (`os.Args[0]` with an env var
selecting the role) rather than depend on shell scripts; `/bin/sleep` and `dd` from the
system are acceptable where a real binary is simpler.

## Rules

As in `CLAUDE.md`: standard library only (`syscall`, no `x/sys`); ASCII only; gofmt,
`go vet`, and `go run honnef.co/go/tools/cmd/staticcheck@v0.8.2` clean (for Linux:
`GOOS=linux go vet ./...` on the Mac, and staticcheck on the test machine; the Mac build
excludes this package); a short doc comment on every exported identifier, no comments that
narrate code; errors wrapped with `%w`; no package-level mutable state. Fewer wrappers:
no function that only forwards to another.

## Running

On the test machine (Ubuntu 24.04, Linux 7.0, 8 vCPUs, passwordless sudo, cgroup v2 with
`+io` already enabled at the root from earlier experiments):

```sh
rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:job-worker/
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd job-worker && GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -timeout 300s ./internal/cgroup/...'
```

Leave nothing behind on the machine: no test cgroups, no processes.

## Acceptance

- Tests pass as root with `-race -count=3`, and once more with `GOMAXPROCS=1` (later found
  to be dropped by `sudo`; round 4 switched to `-cpu 1`); on the Mac
  the package is excluded and `go test ./...` still passes.
- gofmt, vet (both GOOS), and staticcheck clean.
- `ls /sys/fs/cgroup | grep jobworker` is empty on the machine afterwards.
- Report: files changed; the exported API; the test commands with summarized output; the
  weakest assumption; what you would test next; anything in the design that should change.
