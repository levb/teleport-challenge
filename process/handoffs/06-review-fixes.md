# Handoff 06: three fixes from the simplify review

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main` (uncommitted:
the 05 simplify round and `internal/testutil`). Do not commit. Lev approved these three;
tests first (CLAUDE.md test roles): kozlovic and filippo write the tests, red; djb then
changes the code; filippo reviews the crypto change with djb.

Lev's bar as always: "worse is better", about 2 on a 1-5 scale toward New Jersey.

## 1. EOF only after the job's status is final (kozlovic tests, djb code)

At pipe EOF the output writer commits `io.EOF` at once, while the waiter records the
job's status (`captureStatus`) later. So a reader can see the end of the output while
`Status` still says `RUNNING`: `worker logs <id>; worker status <id>` can print RUNNING,
and `demo.sh` does that. Tests paper over it: `cmd/worker` TestCommands polls status, and
pkg/job's `waitEnd` reaches into `j.done`.

- Test (kozlovic, `pkg/job`): after a reader of a job that exits on its own reads to EOF,
  `Status` is already final (not Running), on every try; loop enough runs (e.g. 200 short
  jobs, or `-count`) to make the race show today. Then drop the poll in cmd/worker
  TestCommands and the `waitEnd` calls that only waited for that.
- Code (djb): the writer commits EOF only after the waiter has recorded the status; the
  waiter already calls `Finish` after `captureStatus`, so at pipe EOF the writer can wait
  for `Finish` before committing `io.EOF` (about 5 lines in `internal/output` and maybe
  `pkg/job`). Keep `Finish`'s existing duties (bounded drain of a pipe held open). Update
  design section 1 (Output: "whichever comes first") and the Output contract in the
  package docs.

## 2. Pin the peer's leaf algorithm (filippo tests, djb code, both review)

`load` checks that our own leaf and the CA are ML-DSA-87, but nothing checks the peer's
leaf: a peer could present an ECDSA leaf signed by our ML-DSA CA (only someone holding a
CA key could mint one; certgen discards them).

- Tests (filippo, `internal/tlsconfig`): a handshake row where the client presents an
  ECDSA (or ML-DSA-44/65) leaf signed by the client CA, and one where the server presents
  such a leaf signed by the server CA; each must be refused by the other side. Also the
  row filippo proposed: a client offering every key exchange Go implements except
  `SecP384r1MLKEM1024` must be refused; it closes the P-384 fallback gap and may replace
  client-classical and client-weaker-hybrid if it kills the same mutants (check).
- Code (djb, if the rows are red): one `VerifyConnection` in `load` that checks the
  peer's verified leaf with `checkKey`; drop any check it makes redundant. filippo and
  djb review together; Lev takes filippo's view on conflicts.

## 3. Signal and Kill on a removed cgroup return nil (kozlovic tests, djb code)

`Signal` and `Kill` return an error wrapping `fs.ErrNotExist` on a removed cgroup, and
every caller filters it (`pkg/job/job.go` twice, `Wait`). Make them return nil, as `Wait`
does for "removed counts as empty".

- Test (kozlovic, `internal/cgroup`): TestRemoveRaces wants nil from Signal and Kill after
  Remove (drop its `gone` column).
- Code (djb): delete `removed()` and the caller filters; update the doc comments.

## Order and running

kozlovic and filippo in parallel (disjoint files); report the red runs. Then djb makes
them green. Each on its own VM dir (`~/<name>-06/`), removed afterwards:
`GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu 1,8 -timeout 900s ./...`,
plus `-tags e2e ./e2e/` (one at a time: ports 8443/8444) and `./demo.sh` (djb, last).
On the Mac: `go test -race ./...`, gofmt, vet (darwin, linux, windows for cmd/worker),
staticcheck v0.8.2 (built for the Mac; also `GOOS=linux`).
