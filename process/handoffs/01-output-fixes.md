# Handoff 01, round 2: review fixes for `internal/output`

Mode: code. Same repo, same rules as `01-output.md`. Do not commit. Touch only
`internal/output/`. `docs/design.md` has been updated for the items below (read Details >
Output and the Performance section again); do not edit it.

Reviews: sysoev, hardy-francis, and djb all requested changes; none found a defect in the
hot path. Fix all of the following in one pass.

## Required

1. Bound the drain (all three reviewers).
   - At the start of the drain, read the pipe's capacity with `F_GETPIPE_SZ` through
     `rc.Control` (`syscall.F_GETPIPE_SZ`, Linux only; read it then, not in `New`, since
     the job can resize its pipe). Put it in `pipe_linux.go`, with a `//go:build !linux`
     fallback of 65536 so the Mac tests build.
   - Read at most that many bytes, then stop, close the pipe, and close the log with
     `io.EOF` for readers. Not `ErrLost`: whatever the job wrote was in the pipe when the
     deadline fired, a pipe holds at most its capacity, and it is FIFO, so the job's output
     is complete; anything left was written after the job ended, by a process outside it.
     (djb asked for `ErrLost` here; sysoev for EOF. EOF is the coordinator's call, for
     that reason, pending Lev's review.)
   - Tests, deterministic, no external binaries:
     - sysoev's refeed writer: a `dst` that saves `p` and writes it back into the pipe, so
       the pipe never empties. Cap 4 MiB, grace 0. Must end with EOF and exactly the
       bytes written before `Finish` plus at most one pipe capacity. Fails today.
     - Fill the pipe to exactly its capacity (from the same helper, not hardcoded; Darwin
       sizes pipes dynamically) behind a stalled file write: the drain takes more than one
       read, ends at the bound, and saves every byte.
2. Reject a pipe in blocking mode (djb). `(*os.File).Fd()` switches the fd to blocking,
   after which neither the deadline nor the drain works. In `newLog`, check `O_NONBLOCK`
   with `F_GETFL` through `SyscallConn().Control` and refuse the pipe if it is clear. Test
   with `r.Fd()` called before `New`.
3. `readSize = 65536` (hardy-francis, Lev agreed): one read drains a full default pipe.
4. Drop the reader offset (djb). The library only ever reads from 0 (`Manager.Output` has
   no offset), so `NewReader(ctx)` with no offset makes negative and overflowing offsets
   impossible. Remove the offset test cases; keep late joiners.

## Benchmarks (hardy-francis)

5. `BenchmarkRead`: a file of at least 256 MiB (several times the L3), named in the
   comment, read at strided or random offsets, plus a `b.RunParallel` variant with 8
   readers. Read in 32764-byte pieces (the gRPC chunk), not `readSize`.
6. `BenchmarkPublish`: time the commits in batches, not with `time.Now`/`time.Since`
   around each one (that pair is about 73 ns on the test box, more than half of the
   1-waiter row); report `commit-ns/op` on every row including 0 waiters; drop `SetBytes`
   (no bytes move). Note in the comment that a waiter calls `armed.Done()` just before it
   parks, so the commit cost reads slightly low.
7. `BenchmarkPipe`: report cpu-ms/GiB from `getrusage` (say that it includes the
   in-process producer; the discard rows are the control); add producer chunk sizes of
   4 KiB, 64 KiB, and 1 MiB; document `-benchtime=16384x` so a run writes exactly the 1 GiB
   cap.

## Tests (djb, sysoev)

8. Every reader in every test gets a hang-guard context, so a lost wake-up fails at the
   guard with a message, not at the package timeout.
9. A test that `Finish` racing the writer's own pipe close is safe: a loop of concurrent
   `w.Close()` and `Finish()`, data intact, under `-race`.
10. A test that a reader never returns bytes past the committed size: hold the stall
    writer after its `Write` and before the commit.
11. `TestContextCancel`: the "deadline while waiting" case must actually park first (use
    `waitParked` and an explicit cancel), or be renamed.
12. Comments: `TestNoLostWakeups` reliably catches the mutant only under `-race` (say so);
    the pipe-read-error test reaches `end` directly because a real pipe read error is hard
    to provoke (say so).

## Nits

13. The `ReadAt` error message reports the offset after it was advanced; format it before.
14. `make(chan struct{})` runs under `l.mu`: say in a comment why (a second lock round trip
    to hoist it costs more than the 112 B allocation).
15. TODO with the number at the writer's buffer: 64 KiB held per job even when idle (1000
    idle jobs, about 62 MiB); the plan is to wait for readability through `SyscallConn`
    without a buffer and take one from a pool.

## Tooling

`~/go/bin/staticcheck` cannot load Go 1.27 export data; keep using
`go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...`.

## Acceptance

As in `01-output.md`: `-race -count=3` on the Mac and on Linux, no flakes; gofmt, vet, and
staticcheck clean. Rerun the benchmarks on Linux (`-count=10`, the Pipe benchmark at
`-benchtime=16384x`) and report the benchstat tables, including the 4 KiB producer row and
the cold, parallel read numbers.
