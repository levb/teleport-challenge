# Handoff 10: fixes from the Principal-level review

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`. Mode: code,
tests first. Do not stage, commit, stash, reset, or check out anything: Lev reviews the
unstaged diff. Touch only the Go files named below. The coordinator owns `docs/`,
`README.md`, `CLAUDE.md`, and `process/`, and edits them while you work.

A review of the finished submission, read as a Principal-level interviewer would, found the
items below. Lev decided each one; this brief states the decision, so do not redesign.
kozlovic writes each test first and shows it failing for the right reason, then makes the
fix. lieut-data and bradfitz review the tests afterwards, djb last.

Lev's bar, as before: simplest correct code ("worse is better", about 2 on a 1-5 scale
toward New Jersey), no wrappers, no helpers or interfaces that exist only for tests,
intention-revealing names, comments in plain words that say why, cleanup as plain
statements, table subtests, tests serial with their leak checks. New rule since the last
round (CLAUDE.md, Code): a blank line before every `return`, `break`, and `continue` that is
not the only statement in its block.

## 1. cgroup: say clearly when the mount is not the host's root cgroup

As root inside a container, `Setup` fails on its first write with a bare "device or
resource busy", and every cgroup, job, server, and CLI test fails that way. Lev: failing
there is fine, but the message must be loud and clear, and the probe must live in one
place.

- In `cgroup.Setup`, before the first write: the real root cgroup has no `cgroup.events`
  file; every other cgroup has one, so inside a cgroup namespace the mount's root has it
  too (checked on the test machine: the host's `/sys/fs/cgroup/cgroup.events` does not
  exist). If the file exists, return an error that says so in plain words, for example
  `cgroup: /sys/fs/cgroup is not the host's root cgroup (inside a container?): run on the
  host`.
- Put the check in a small function that takes the mount path, so a table test can run it
  on two `t.TempDir()`s (with and without the file). That is the whole test; no namespace
  test.
- Leave `testutil.NeedCgroupV2` alone: the tests fail there with Setup's message, by choice.

## 2. job, server: exec errors a client can cause

`rejected` in `job/job.go` lists the errnos with which `execve` refuses a binary. A Start
refused with any other errno returns Internal, and the server logs the error, which holds
the client's `argv[0]`, with `%v`: a path with a newline forges a log line. Reproduced with
ETXTBSY (a job holds the file open for writing and the user starts that path).

- Test first, in `job`: a Start of a binary that the test holds open for writing returns
  `ErrInvalid` wrapping `ETXTBSY` (a row in the existing table of refused Starts if it
  fits there).
- Add `ETXTBSY`, `EISDIR`, and `ELIBBAD` to the list. Not `EINVAL`: the clone and the
  credential steps of the same call can also fail with it, and those are the server's
  fault and must stay Internal and logged.
- Test first, in `server`: an error whose text holds a newline is logged as one line. Then
  log with `%q` in both branches of `grpcError` that log (`ErrOutputLost` and the default).
  If capturing the log needs more than a few lines, check the format another way and say
  how.

## 3. job: a failed Start gives its uid back

`Start` takes a uid before `spawn` and never returns it, so 65536 Starts of a missing
binary (about 20 s for one client) leave every later Start with `ErrNoUIDs` until the
server restarts.

- Test first: with `m.uids` set near `uidCount`, as the "no uids left" row does, several
  Starts that fail do not use up the range: a good Start after them still works, and the
  one after that returns `ErrNoUIDs`.
- Add a free list to the Manager (`freeUIDs []uint32`, under `mu`): `Start` takes from it
  first; when `spawn` fails, the uid goes back on it. Only there: a job that started and
  was then stopped by a Shutdown that raced it ran code under its uid, and that uid is
  never reused.
- Why it is safe: a failed `spawn` ran no job code under the uid (a child that failed to
  exec ran only Go's fork code and has been reaped).
- Update the comments that say a uid is never reused (the constants and the `uids` field
  in `job/manager.go`) and the test comment "The failures used up uids". Recheck what
  `TestStartDuringShutdown` counts ("the uids handed out minus the IDs returned").

## 4. cgroup: enable all three controllers at the root

`Setup` writes only `+io` to the mount's `cgroup.subtree_control`, then `+cpu +memory +io`
to the job root's. On a host whose root does not already pass cpu and memory down, the
second write fails with a bare ENOENT (checked in a nested cgroup on the test machine).

- Write `+cpu +memory +io` at the mount's root too. Writing a controller that is already
  enabled changes nothing.
- If that write fails, add the controllers the host offers (the mount's
  `cgroup.controllers`) to the error.
- If `Setup` fails after it created the job root, remove the root again; a root that was
  already there stays. Plain statements, not a deferred closure over a named error.
- Tests: extend `TestSetup` to check all three at the mount's root (on the test machine
  this cannot fail first: cpu and memory are already on; say so). Test the removal if a
  failure after the Mkdir can be caused without a hook made for the test; otherwise say
  why not.
- Update Setup's doc comment and the comment at the write.

## 5. cmd/worker: output errors, and the HTTP read size

- `logs --http` uses `io.Copy`, so it reads 32 KiB at a time and labels a failed write to
  stdout "reading output". `BenchmarkStream`'s client reads into a 256 KiB buffer and its
  comment says the CLI does the same. Replace the copy with a loop like the gRPC one in
  `grpc.go`: read into one 256 KiB buffer (a named constant, with a comment that it is the
  server's write size and what the benchmark's client uses), write what was read, label a
  read error "reading output" and a write error "writing output".
- `printStatus` ignores every write error, so `worker status` exits 0 when stdout fails.
  Build the text first and return the error of one write, as `start` and `logs` do.
- Tests first: the http case of `TestWriteError` expects "writing output"; a new status
  case fails today.

## 6. e2e: a clear failure when go is not on root's PATH

Under `-exec sudo` the test runs with the PATH sudo gives root, and `build` runs `go`. On a
host where go is in `/usr/local/go/bin` the build fails with a bare "executable file not
found". At the top of `build`, look `go` up and fail with what to do, for example
`go is not on root's PATH (sudo resets it): run with -exec "sudo env PATH=$PATH"`. Do not
use `runtime.GOROOT` (deprecated). No test for this.

## 7. job: a failed Start waits for its cgroup to empty before removing it

Added after the round began; Lev approved it. When `cmd.Start` fails after the child was
created (a missing binary, say), `spawn` reaps the child and removes the cgroup at once.
The normal path first waits for the cgroup to report itself empty. On some kernels a
process that was just reaped still counts for a moment (the kernel's own fix is "cgroup:
Wait for dying tasks to leave on rmdir", March 2026), so the `rmdir` can fail with EBUSY;
the cgroup is then left behind, and the next server start refuses to run.

- In that failure path, call the group's `Wait` before `Remove`, as the waiter does. A
  cgroup that never held a process reports empty at once. If `Wait` fails, log it and
  still try the `Remove`.
- Not reproduced on the test machine's Linux 7.0 (0 of 48,000 failed Starts), so no test
  can fail first; say so. The existing check that a failed Start leaves no cgroup stays.

## Running

Checks on the Mac, from the repo root (the linters are built in the session scratchpad):

```sh
gofmt -l .
go vet ./... && GOOS=linux go vet ./... && GOOS=linux go vet -tags e2e ./e2e/
$SP/sc-bin/staticcheck ./... && GOOS=linux $SP/sc-bin/staticcheck ./...
GOOS=linux $SP/sc-bin/nlreturn ./... ; $SP/sc-bin/nlreturn ./...   # ignore *.pb.go
go test -race ./...
```

On the test machine, as root, in your own directory, leaving nothing behind (no files,
`jobworker*` cgroups, or processes):

```sh
rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:fix-kozlovic/
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd fix-kozlovic && GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu 1,8 -timeout 900s ./cgroup/ ./job/ ./server/ ./cmd/...'
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd fix-kozlovic && GOTOOLCHAIN=go1.27.1 go test -exec sudo -tags e2e -race -count=1 ./e2e/'
```

## Report

For each item: the test, the output that shows it failing before the fix (or why it could
not fail on the test machine), and the fix in a line. Then the check and test results, and
anything you skipped or decided differently, with the reason. ASCII only.
