# job-worker

Lev Brouk's submission for Teleport's systems challenge (Job Worker, Level 5), for the Staff
Backend Engineer - Performance role. Reviewers are Teleport engineers who run the race
detector and hunt for races, deadlocks, leaks, and sloppy security. The code must be
polished: correct first, minimal in scope, and visibly efficient in the mechanisms it has to
build.

Everything in this repo is submitted, including this file and `process/`, so the reviewers
can see how the work was done. Reference material: `docs/challenge.md` (the spec, a verbatim
copy of `challenges/systems/challenge-1.md` in github.com/gravitational/careers),
`docs/design.md` (the design doc; the plan the code follows), `process/CONTEXT.md`
(background and grading), `process/HANDOFF.md` (the original plan, since superseded).
Scratch files go in the session scratchpad, never in this repo. Nothing secret goes in the
repo: no credentials, tokens, account IDs, or personal email. Dev TLS material is generated
by `cmd/certgen` into `certs/dev/` and never committed.

## Scope

- Level 5 requirements exactly: library, gRPC server with mTLS and simple authorization, CLI;
  start, stop (including all descendants), status, streamed output from the start, multiple
  concurrent readers, no polling, binary-safe; CPU, memory, and disk IO limits via cgroup v2.
- Nothing else: no persistence, job listing, config system, caching, HA, namespaces. Every
  cut corner gets a `// TODO:` with the plan; reviewers want those. `TODO:` marks only work
  that is clear and simply deferred; open questions, design choices, and scale ideas are
  plain comments. The "Tradeoffs" and
  "Out of scope" sections of `docs/design.md` list them; keep code and doc in sync.
- Standard library only for cgroups, output streaming, and authorization; syscall bindings
  from golang.org/x/sys are fine (grpc depends on it, and the `syscall` package points new
  code there). Allowed third-party: google.golang.org/grpc and protobuf. CLI uses `flag`.
  Ask Lev before adding any other dependency.
- No shell scripts, no external binaries at runtime, no containers to run jobs.
  (`process/export-session.sh` is session tooling and `demo.sh` a walkthrough for
  people; neither is part of the product.)

## Performance bar

- Every performance choice must keep the code as simple or simpler, and must be backed by a
  benchmark in the repo. Anything else becomes a TODO with the expected gain.
- No busy-waiting, no polling, no per-reader goroutines on the producer side, no lock held
  across IO, blocking syscalls, or channel sends.
- Know the allocation profile of the hot paths (pipe read to buffer, buffer to gRPC stream)
  and keep it flat; report allocs/op and throughput in benchmarks.
- The design doc gets a short Performance section: what was measured, the numbers, and what
  would come next at scale.

## Code

- Go CodeReviewComments style; gofmt, go vet, staticcheck clean.
- A blank line before every `return`, `break`, and `continue` that is not the only
  statement in its block (the `nlreturn` linter's rule). Generated code is exempt.
- Short doc comment on every exported identifier. No comments narrating code.
- Errors: wrap with `%w` and context inside the library; map to gRPC status codes only at the
  server boundary. No panics outside true invariants.
- No mutable global state. Every goroutine has an owner and an exit path. Contexts and
  deadlines on every network call.
- Tests: table subtests, happy and failure paths for authorization, streaming, cgroups, and
  TLS. Always `-race`. Tests needing root or cgroup v2 skip cleanly elsewhere. Top-level
  tests that check for leaked goroutines (a process-wide count) never run in parallel:
  serial is deliberate, so a leak names its test. Subtests of one such test may.
- Reproducible build: `toolchain` pinned in go.mod, go.sum committed, generated protobuf
  committed, generator versions recorded next to the `//go:generate` line.
- ASCII only in code, docs, and commit messages: no em dashes, no curly quotes.

## Running tests (Linux)

The test machine is a Linux VM: Ubuntu 24.04, Linux 7.0, cgroup v2, 8 CPUs, no swap. The
Mac checkout is the source of truth (Lev reviews there); it is mirrored to the VM with rsync
and the tests run there, as root, since the cgroup and job tests need it:

```sh
go test -exec sudo -race -count=1 -timeout 300s ./...
```

Unit tests that need no Linux features also run on the Mac with `go test -race ./...`; the
Linux-only ones skip cleanly there.

## Design doc

`docs/design.md` states decisions, briefly. The Overview alone must give a reviewer the whole
picture. Do not restate the challenge's requirements, and keep rejected alternatives out of
the implementation sections: they belong in Tradeoffs or Out of scope. Leave out what the
code makes obvious.

## Git

- Never commit, push, create a GitHub repo, or open a PR unless Lev asks in that turn.
- The submission is the finished repo, not a PR-by-PR review. History is a few logical
  commits (design, output, cgroup, job, tls, server, CLI). Lev reviews the working tree
  before anything is committed.
- `.claude/settings.json` is hidden by Lev's global gitignore; add it with `git add -f`.

## Process log

A Stop hook (`.claude/settings.json`) runs `process/export-session.sh` after every turn and
writes the prompts Lev typed in that session to `process/prompts/<date>-<session>.md`. Only
the prompts are exported, not the full transcript.

## Personas

User-level agents in `~/.claude/agents/`, copied into `process/agents/`: kozlovic, djb,
lieut-data, hardy-francis, sysoev, bradfitz, filippo. Each takes a brief stating the mode
(code or review), the repo or worktree path, and the task. See `process/HANDOFF.md` for who
reviews what; anything cryptographic (TLS, certificates, keys) is reviewed by djb and
filippo together.

Tests: kozlovic and filippo write them, before the code whenever possible; lieut-data and
bradfitz review them for style and simplicity. Benchmarks: kozlovic and hardy-francis.
djb is the final reviewer of all tests and benchmarks: edge coverage, depth, systems,
performance, and crypto.

Mutation pass, the last phase before the submission is final: test the tests by injecting
bugs into the product code (on a throwaway copy, never this tree) and checking that a test
fails for each. hardy-francis runs it; djb reviews the survivors, each getting a test, a
`// TODO:`, or a note that the mutant changes nothing observable.
