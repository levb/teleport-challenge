# Handoff 02a, round 4: second review of `internal/cgroup`

Mode: code. Same repo and rules as `02a-cgroup.md`; do not commit; touch only
`internal/cgroup/`.

kozlovic and sysoev re-reviewed rounds 2 and 3. Both requested changes. They agree that
the reader goroutine, the wake channel, lock scope, and the kill sequence are right. Two
defects were reproduced on the test machine; the rest is cleanup.

## Defects

1. Wait parks on a frozen cgroup after a failed sweep (both reviewers; reproduced 6/6).
   The comment "the next event retries" is false: once `cgroup.events` reads
   `populated 1` and `frozen 1`, nothing flips, so no event comes. Make it fail: an
   exited leader under RLIMIT_NOFILE with one free fd makes the `/proc` read return
   EMFILE, and Wait runs to its deadline. Fix: return Signal's error from the frozen
   branch (signal already filters ESRCH and ENOENT), and correct the comment. This
   reverses round 2 item 5's "ignore per-pid errors", whose premise was wrong. No timer.
2. Remove racing Wait, Kill, or Signal fails with ENODEV (kozlovic; Wait reproduced 1 in
   6 runs of 200 rounds). kernfs returns ENODEV on a read or write through a file opened
   before the rmdir. Fix: Wait returns nil when `cgroup.events` is gone (ENOENT or
   ENODEV), since rmdir succeeds only on an empty cgroup; Kill and Signal return an error
   wrapping `fs.ErrNotExist` for both. Update the doc comments to say so.
3. A failed freeze write aborts the kill (sysoev; inferred). On any error but ENOENT, still
   write `cgroup.kill` and sweep, and join the errors.

## Cleanup

4. `write` through `syscall.Open`, `syscall.Write`, `syscall.Close`, as `readFile` reads.
   `os.OpenFile` puts every kernfs fd in the poller: 7 syscalls per write (sysoev,
   strace). Write all disks' `io.max` lines through one fd per Create and per Kill. Report
   syscalls per Create and Kill before and after (sysoev measured 94 and 98 with 9 disks).
   Keep error messages naming the path.
5. `unwatch`: delete `r.groups[g.wd]` only if it is still `g`.
6. `purge`:
   - kill a leftover even when its watch fails;
   - call `unwatch` when its Wait or Remove fails;
   - wrap each Leftovers error with the cgroup's path.
7. Inotify read buffer: 4 KiB. It is shared by every job now; 64 bytes holds 4 events.
8. Doc comment on `FD`: the returned descriptor must not be used (for example in
   `SysProcAttr.CgroupFD`) concurrently with or after Remove, since the number can be
   reused by another job's cgroup.
9. `if err := write(...); err != nil && !errors.Is(err, syscall.ENODEV)`.
10. `// TODO:` lines:
    - at the probe: it resets an operator's cap on the root's own `io.max` at every
      start;
    - at disk discovery: skip idle loop devices that have no
      `/sys/block/loopN/loop/backing_file`.

## Tests

11. Wait racing Remove on an emptying cgroup (nil, never ENODEV); Kill racing Remove;
    two waiters on one group, both re-parking after a direct `r.wakeAll()` and both
    returning nil after Kill; the frozen sweep failure from item 1 (Wait returns an error
    before its deadline). kozlovic's scratch tests (the path is in your prompt) are a
    starting point.
12. BenchmarkSignal: report the marginal cost per pid, (op at 100 - op at 10) / 90, for
    ns and allocs, not the average.

## Acceptance

As before, with one correction: `sudo` drops `GOMAXPROCS`, so run single-CPU with
`-cpu 1` (`-race -count=3 -cpu 1,8`). gofmt, vet (both GOOS), staticcheck clean; the
machine left clean. Report syscall counts, the benchmark, and the diff size.
