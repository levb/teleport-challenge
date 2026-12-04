# Handoff 02a, round 2: review fixes for `internal/cgroup`

Mode: code. Same repo and rules as `02a-cgroup.md`. Do not commit; touch only
`internal/cgroup/`. `docs/design.md` is already updated for everything below: read
section 1 (Dispatch), section 2 (Library: `Config` now has a `Logger`), section 3
(Concurrency, Dispatch), and section 4's "Kill (measured)" line again. Do not edit it.

Reviews: kozlovic, sysoev, and lieut-data all requested changes. The kill state machine
(freeze, `cgroup.kill`, pidfd sweep, re-kill while frozen) is correct and empties every
hostile tree they tried. The problems are around it. Lev's decisions are marked.

## API changes (Lev approved)

1. One inotify fd per `Root` (kozlovic 1, sysoev 1). Per-job instances hit the 128-per-uid
   limit at about 118 live jobs, shared with systemd and udev on the host, and that breaks
   Shutdown.
   - `Setup` opens one inotify fd (`IN_NONBLOCK|IN_CLOEXEC`, in Go's poller). `Create`
     adds a watch on the new cgroup's `cgroup.events` before any process exists.
   - One reader goroutine owned by `Root`, started by `Setup`, exits when `Root.Close`
     closes the fd. It dispatches each event by watch descriptor to its group and wakes
     waiters with one channel close (the same lazy, close-and-replace pattern as
     `internal/output`), never blocking on a group.
   - `Group.Wait(ctx) error` replaces `Watch`, `Watch.Wait`, and `Watch.Close`: loop
     taking the group's wake channel, reading `cgroup.events`, re-killing if frozen,
     and waiting on the channel, `ctx`, or the root closing. Returns nil once empty,
     `ctx.Err()`, or an error once the root is closed.
   - Remove's `rmdir` drops the watch; the reader must cope with `IN_IGNORED` and with
     events for groups it no longer knows.
2. Lift the limits after the freeze (sysoev 2; Lev approved). Kill becomes: freeze, write
   `cpu.max max` and `io.max` `MAJ:MIN rbps=max wbps=max` per disk, `cgroup.kill`, sweep.
   A job doing direct IO under `io.max` took 9.2 s to die (D state on throttled bios)
   versus 1.5 s lifted. Comment the measured numbers at the code.
3. Skipped disks: `Setup` returns what `pkg/job` needs to log them and to fail when no
   disk took `io.max` (design: `NewManager` fails then). Return the `MAJ:MIN`s, or one
   joined error that names them, not errors that name a deleted probe path.

## Fixes

4. Raw `pidfd_open` (434) and `pidfd_send_signal` (424) through `syscall.Syscall`, with
   named constants and the fd closed on every path (all three reviewers). `os.FindProcess`
   silently falls back to a plain pid when `pidfd_open` fails (EMFILE, ENFILE), which
   reopens the reuse window under fd pressure. Read `/proc/<pid>/cgroup` without
   per-pid allocations where you can.
5. Wait re-sweeps only when `cgroup.events` reports `frozen 1`, parsed from the bytes
   already read; no extra read of `cgroup.freeze` (sysoev 5: half the sweeps, same
   result). Per-pid sweep errors inside Wait are ignored, since the next event retries;
   a failed `cgroup.kill` write is still returned (kozlovic 4, sysoev 7).
6. Setup leftovers (sysoev 3): freeze, lift, and kill every leftover first, then wait for
   all of them under one overall deadline. One that will not empty is left in place and
   reported (names are random, nothing collides), not a failed startup.
7. Probe (sysoev 4): write the unlimited line `MAJ:MIN rbps=max wbps=max` to the root's own
   `io.max`; no probe cgroup, no `probeName`. `Create` skips a disk that answers `ENODEV`
   (detached since Setup) instead of failing every Start; `// TODO:` for disks added
   after Setup.
8. Root guard (lieut-data 1, 6): the root's base name must start with `jobworker`, and
   the check is a pure function tested without IO. `Create`'s name check gets a sentinel
   tested with `errors.Is`.
9. `Remove` (kozlovic 3): `rmdir` first, close the directory fd on success, so a failed
   Remove can be retried and `FD()` stays valid until then. Document the real contract:
   `FD` must not be called concurrently with or after `Remove`; the rest is safe for
   concurrent use. Document that `Kill` and `Signal` on a removed cgroup return an error
   wrapping `fs.ErrNotExist`, and test it.
10. Writes to cgroupfs and sysfs use `os.OpenFile(path, os.O_WRONLY, 0)`, not
    `os.WriteFile` (nothing is ever created there).
11. TODOs in code for: N disks give N times the limit; no `pids.max`; writing `+io` at the
    host root (systemd `Delegate=`, see design section 6); the leftover deadline.

## Tests

12. "cgroup.kill plus one sweep leaves survivors" (and "cgroup.kill skips an exited
    leader"): `t.Skipf` with the reason and `runtime.NumCPU()` when the race or the
    kernel behavior does not reproduce, at any CPU count. Never a failure (Lev: skip).
13. Create failure paths, table rows: invalid name (sentinel, nothing created); existing
    name (wraps `fs.ErrExist`, the existing cgroup untouched); a limit write that fails
    (nothing left behind).
14. New Kill rows: a SIGSTOPped tree, a tracer with its ptrace-stopped tracee, a parent
    blocked in vfork, and a stopped exited-leader forker; and a direct-IO job under
    `io.max` (dies within a bound that would fail without the lift).
15. Delete what duplicates or belongs to `pkg/job`: TestRemove (fold its EBUSY check into
    a Kill row), TestWait "killed", TestProbeDisks's partition case, TestIOMax and TestOOM
    (limits are enforced end to end in `pkg/job`'s tests; keep TestLimits reading the
    files back).
16. No busy-wait in helpers: `checkNoLeaks` sleeps 10 ms per check; the parked check
    requires the waiting goroutine to be in `(*Group).Wait`; result channels are
    buffered so a failed test cannot strand a goroutine.
17. A sweep benchmark reporting ns/op and allocs/op per pid (sysoev measured 12 allocs and
    about 17 us per pid with `os.FindProcess`).
18. Nits: the forker counts only successful forks; subtest names from `strconv.Quote` or a
    name field; a 64-byte inotify read buffer is enough; no narrating comments.

## Acceptance

As in `02a-cgroup.md`: as root on the test machine, `-race -count=3` and `GOMAXPROCS=1`,
no flakes; gofmt, vet (both GOOS), staticcheck clean; the machine left clean. Report the
API, test and benchmark results, the weakest assumption, and anything in the design that
should change.
