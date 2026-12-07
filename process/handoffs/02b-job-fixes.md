# Handoff 02b, round 2: review fixes for `pkg/job`

Mode: code. Same repo and rules as `02b-job.md`; do not commit; touch only `pkg/job/`. The
coordinator updates `docs/design.md` to match your four decisions (Stop waits on `done`,
the waiter's failed re-kill, Start racing Shutdown, ExitCode -1); do not edit it.

kozlovic approved with nits and lieut-data requested small changes. Neither found a
race, deadlock, leak, or correctness defect, and both agreed with all four of your
decisions. Keep Lev's bar from `02b-job.md`.

## Code

1. Shutdown's doc says it waits until every cgroup is empty and removed, but it returns
   nil when a waiter left a cgroup (kozlovic 2). After the wait, join the jobs'
   `cleanupErr`s into Shutdown's error (race-free: `done` closes before the WaitGroup's
   Done).
2. A failed `root.Remove` after the cgroup emptied makes Stop report failure for a job
   that did stop (lieut-data 3). Log the Remove error only; `cleanupErr` is for a cgroup
   that did not empty.
3. Comments that are wrong:
   - job.go:414: g.Wait also fails on a failed read of `cgroup.events` (EMFILE,
     ENOMEM), not only a failed kill; nothing is frozen then and the kill timer stays
     armed (kozlovic 3).
   - job.go:376: "fields above mu never change", but `cleanupErr` sits above it; move
     `done` and `cleanupErr` below `mu` or reword (kozlovic 4).
   - Start's doc: `ctx` is checked once, before setup (both).
   - `Status.ExitCode`: -1 if a signal killed the main process or its status is unknown
     (lieut-data 4).
   - Manager doc: the two locks are never nested; say that instead of an order.
   - The TODO at :428: a job Start terminated because Shutdown began keeps its output
     fd open until the process exits (kozlovic 6).
4. job.go uses `golang.org/x/sys/unix` only for names `syscall` already has; use
   `syscall` and drop the import (lieut-data 6).

## Tests

5. The `rejected` errnos: add a row for each one the table does not produce (ENOEXEC: a
   0755 non-ELF file; ENAMETOOLONG: a 256-byte name; E2BIG: one argument of 1<<17 + 1
   bytes; ELOOP: a symlink loop), or drop the errno from the list.
6. Timing: an assertion that the job is still RUNNING during the grace period must not
   depend on a 500 ms grace under `-race -cpu 1` (lieut-data 5); use 2 s there. Tests
   that assert nothing during the grace period can use a short one (kozlovic 7).
7. Delete `TestNewManagerRefuses`: it repeats internal/cgroup's TestCheckRoot and
   TestSetupLeftovers, since NewManager passes the error through.
8. Nits: the "tree" helper prints "ready" like the others instead of a pid the test
   discards; TestStartRefused's cancelled ctx becomes a table field; say in
   TestStartDuringShutdown's comment how often it reaches Start's second `closing`
   branch (lieut-data saw 4 of 4 starters per run at `-cpu 1`).

## Acceptance

As in `02b-job.md`: `-race -count=3 -cpu 1,8` on the test machine, gofmt, vet (both GOOS),
staticcheck clean, nothing left behind. Report the diff size and anything you skipped
and why.
