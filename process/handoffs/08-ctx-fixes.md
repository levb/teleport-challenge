# Handoff 08: fixes from the context and timeout review

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, `main`. Do not commit. kozlovic
reviewed every context and timeout end to end; Lev: "fix kozlovic ctx items as you find
fit". Tests first (CLAUDE.md test roles): kozlovic writes the two tests, red; bradfitz
then changes the code and the docs. Lev's bar as always: "worse is better", about 2 on a
1-5 scale toward New Jersey.

## 1. HTTP: a refused request with a body holds its connection forever

After the handler returns, net/http's `finishRequest` reads up to 256 KiB of the unread
body with no read deadline (`ReadTimeout` is 0; keep-alives off does not skip it).
kozlovic reproduced it on net/http 1.27.1: the 400 (body), 403 (identity, checked
before the body), and the mux's 404 for any other path all leave the connection open; a
client with a valid cert can hold connections indefinitely. It contradicts the comment
that no connection outlives its request.

- Test (kozlovic, `internal/server`): for an unrouted path and for a 400, with a
  Content-Length body and with a chunked one that never ends, the client reads EOF on the
  connection promptly after the response (bounded wait, not a sleep).
- Code (bradfitz): wrap the mux in a small front handler that, for a request with a body
  (`r.ContentLength != 0`), sets an immediate read deadline
  (`http.NewResponseController(w).SetReadDeadline(time.Now())`) and replies 400 before
  routing; the identity check and the existing body check in `serveOutput` move or go as
  that makes simplest. Not `ReadTimeout`, which bounds the whole request. One comment
  saying why.

## 2. A server-side cap on Stop

A client that calls Stop with no deadline, on a job whose cgroup cannot be emptied,
holds a server goroutine until shutdown; "unary RPCs are short" is false for Stop.

- Test (kozlovic): with a shortened cap (a handler field, like `writeTimeout`), Stop on a
  job that ignores SIGTERM and whose kill is slow... or simplest: a Stop whose wait
  outlives the cap returns DeadlineExceeded at about the cap while the job is still
  terminated afterwards. Pick the simplest reliable setup.
- Code (bradfitz): `handler.Stop` runs under `context.WithTimeout(ctx, h.stopTimeout)`,
  30 s in production (above the CLI's 15 s); a row in design section 2's Hardcoded values
  table; fix the "unary RPCs are short" comment.

## 3. Server.Shutdown's doc is wrong for gRPC

`GracefulStop` always waits for its handlers, so after `Stop` the wait on gRPC still
covers every handler. All return when their ctx ends except `Start` inside exec, which a
hung mount could block. bradfitz: fix the doc comment; add the stuck exec to `Start`'s
TODO. No code change. Settle the wording from grpc-go v1.85.0's source first:
kozlovic says GracefulStop always waits for handlers (so `Stop` then `<-grpcDone` still
waits for them); djb says `Stop` alone does not wait without `WaitForHandlers`. Both may
hold; the comment must say exactly what our Shutdown waits for.

## 4. The CLI keeps intercepting Ctrl-C until run returns

A write to a stalled stdout does not see ctx, so a second Ctrl-C does nothing. bradfitz:
in `cmd/worker` main, `context.AfterFunc(ctx, stopSignalIntercept)`, so the first signal
cancels and a second kills, as the server does. A comment that says so.

## 5. Docs in sync

- `pkg/job/job.go` (the waiter's `cgroup.Wait(context.Background())` comment): a
  dispatcher read error also ends the wait, not only Shutdown.
- `docs/design.md` section 3 Concurrency table: add Shutdown's helper goroutine
  (waits for the waiters; can outlive a timed-out Shutdown, a TODO), the waiter never
  exiting if `cmd.Wait` sticks (D state, the existing TODO), and that stream and HTTP
  handlers block at the Output EOF gate until the job ends or their ctx ends.

## Running and acceptance

kozlovic on `~/kozlovic-08/`, bradfitz on `~/bradfitz-08/` (each removed afterwards; no
`jobworker*` cgroups left): `GOTOOLCHAIN=go1.27.1 go test -exec sudo -race -count=3 -cpu
1,8 -timeout 900s ./...` and, bradfitz last, `-tags e2e ./e2e/` and `./demo.sh`. On the
Mac: `go test -race ./...`, gofmt, vet (darwin, linux, windows for cmd/worker),
staticcheck v0.8.2 (built for the Mac; also `GOOS=linux`).
