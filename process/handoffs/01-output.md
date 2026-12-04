# Handoff 01: `internal/output`, the job output log

Mode: code. Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`.
Do not commit, and do not create branches or worktrees; Lev reviews the working tree.

Read first: `CLAUDE.md`, then `docs/design.md` (sections 1 Output, 3 Concurrency and
Output, 4 Performance, 7 Testing). The design is decided; implement it, do not redesign it.
If something in it is wrong or cannot be built as written, stop and report instead of
working around it.

## Task

1. `go.mod`: module `github.com/levb/job-worker`, `go 1.27`, `toolchain go1.27.1`. No
   dependencies in this step.
2. `internal/output`: the per-job output log.
   - Backing store: a file created 0600 in a directory the caller passes (the server will
     pass `/var/tmp`) and unlinked at once.
   - Writer: one goroutine per log copies a pipe (`*os.File`) into the file in 32768-byte
     reads, up to a cap the caller passes. Commit protocol, `changed` channel, and the open,
     failed, and closed states exactly as in Details > Output.
   - End: at pipe EOF, or when the caller asks the log to finish (the job's cgroup is
     empty): set a read deadline 100ms ahead on the pipe; when it fires, drain the pipe
     without blocking until `EAGAIN` (through `SyscallConn`), then close. A slow file write
     must lose nothing.
   - Readers: `Reader(ctx, offset)` (name it as you see fit) returns an `io.Reader`. `Read`
     returns data, `io.EOF` after the last byte of a closed log, an exported error after
     the last saved byte of a failed log (cap hit or write error), or `ctx.Err()`. It holds
     only an offset, so there is nothing to close. Reads use `ReadAt` outside the lock.
   - `Close` releases the file; callers call it only after every reader is gone.
   - Exported API small and documented; no exported fields.
3. Tests (table subtests, all `-race`), from Testing > Output log: many readers, late
   joiners from offset 0, `ctx` cancel unblocking a waiting reader, binary round trip
   (all 256 byte values, no text assumptions), cap hit and file write error (readers get
   everything saved, then the error), no lost wake-ups (a stress test that would hang if a
   commit could slip between a reader's check and its wait), a drain while the file write
   is stalled, finish while a descendant still holds the pipe open. No `time.Sleep` for
   synchronization; deadlines in tests only as hang guards.
4. Benchmarks, `-benchmem`, reporting MB/s and allocs/op: log publish at 0, 1, 64, and 1024
   waiting readers; pipe to file at 32 and 64 KiB reads, with a pipe-to-`io.Discard`
   control. The steady-state publish path must not allocate when nobody waits.

## Rules

- Standard library only. No `x/sys`. ASCII only. gofmt, `go vet`, and `staticcheck`
  (installed at `~/go/bin/staticcheck`) clean.
- No lock held across IO, a blocking syscall, or a channel operation. Every goroutine has
  an owner and an exit path; tests check for leaks (goroutine count back to baseline).
- No comments that narrate code. A short doc comment on every exported identifier.
- Errors wrapped with `%w` and context.

## Running

- Mac: `go test -race -count=1 -timeout 120s ./...`.
- Linux (the test machine, Ubuntu 24.04, Linux 7.0, 8 vCPUs): sync and run over the shared
  ssh connection:

  ```sh
  rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:job-worker/
  ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd job-worker && GOTOOLCHAIN=go1.27.1 go test -race -count=1 -timeout 120s ./...'
  ```

  Run the benchmarks there, `-count=10`, and summarize with `benchstat` (on the Mac at
  `~/go/bin/benchstat`; copy the raw output back first).

## Acceptance

- All tests pass with `-race` on the Mac and on Linux, three times in a row
  (`-count=3`), with no flakes.
- gofmt, vet, staticcheck clean.
- Report: files changed; the test and benchmark commands with summarized output (benchstat
  table); the weakest assumption; what you would test next; anything in the design that
  should change.
