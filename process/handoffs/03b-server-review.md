# Handoff 03b, review: `api/v1`, `internal/server`, `cmd/worker-server`

Mode: review only. Do not edit anything in the repo; scratch files go in your own temp dir.
Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`. Target:
`api/v1/`, `internal/server/`, `cmd/worker-server/` (untracked) and the `go.mod`/`go.sum`
diff, written by the bradfitz persona from `process/handoffs/03b-server.md` (read it).
Context: `CLAUDE.md`; `docs/design.md` sections 1, 2 (gRPC, HTTP, CLI, Hardcoded values),
3 (Concurrency, Security, Output), 4, 7. It builds on `pkg/job`, `internal/output`, and
`internal/tlsconfig` (committed; read their doc comments).

kozlovic, lieut-data, and filippo review this in parallel, each from their own profile.
Lev's bar: simplest correct code ("worse is better", about 2 on a 1-5 scale toward New
Jersey): an error plus a TODO for rare cases, no wrappers, no interfaces made for tests,
intention-revealing names, comments that say why, hardcoded values. Lev is short on
attention: rank ruthlessly, and say plainly what you would cut.

Known points to weigh in on (from the coder's report):
- Test time: the server tests take about 22 s per run under `-race`; `TestDataLoss` streams
  the full 1 GiB output cap over HTTP (9 to 20 s, 1 GiB in /var/tmp). Proposed fix: a test
  override of the cap, as tests already shorten `pkg/job`'s `killGrace`. Anything else slow?
- `StreamOutput` reuses one `OutputChunk` buffer; this relies on grpc-go having encoded the
  message when `Send` returns (true without a stats handler).
- HTTP: only the `Job-Output` trailer marks a complete body; keep-alives are off; 405 is
  checked before identity; the design's "503 on shutdown" cannot happen.
- The shutdown order lives in `Server.Shutdown`; `cmd/worker-server` bounds
  `Manager.Shutdown` at 10 s.
- Generator pinning uses `go install pkg@version` in `//go:generate`; go.mod `tool`
  directives would be cleaner but add a third module.

Focus by reviewer:
- kozlovic: goroutine ownership and exits (interceptors, stream handlers, HTTP handlers,
  the semaphore, Serve/Shutdown), lock and buffer discipline, leaks, `-race`.
- lieut-data: the API (`New`, `Serve`, `Shutdown`), status-code mapping and messages
  (NotFound identical for unknown and not-yours), HTTP status codes and trailer, test
  tables, size (server.go 408 lines, server_test.go 946), what to cut.
- filippo: identity from `VerifiedChains[0][0]`, the TLS configs on both ports (ALPN, h2
  vs http/1.1, `credentials.NewTLS`), what a hostile client cert or connection could do,
  and the TLS refusal tests.

You may run the tests: as root on the Linux test machine per `03b-server.md` "Running"
(rsync to your own directory, `~/review-<name>/`, and leave nothing behind), or the
non-root ones on the Mac. Report: verdict, findings ranked by severity with file:line, the
concrete failure for each, the fix, and what you verified versus inferred. Under 700 words.
