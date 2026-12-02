# HANDOFF: Teleport job-worker challenge, Level 5 (2026-12-02)

> Update, 2026-12-02: plan changed. The work is done in full and submitted as a whole, with
> the notes, `CLAUDE.md`, persona agents, and Lev's prompts (`process/prompts/`) included in
> the repo. The file paths below refer to the old notes folder (now `docs/` and `process/`;
> the ambiguities list is not included, since `docs/design.md` settles every item), and the
> PR-by-PR stops and "nothing about tooling in the repo" rule no longer apply. The
> engineering bar and the persona reviews still do.

Repo: `~/src/github.com/levb/job-worker` (git initialized, empty, no commits). Notes (this
folder): `~/src/github.com/levb/job-worker-notes/`. Read first, in order: `CONTEXT.md`,
`challenge-1.md`, `levb-design.md`, `levb-ambiguities.md`, then the repo's `CLAUDE.md`.

`CLAUDE.md` is excluded locally via `.git/info/exclude` and must never be committed. Nothing
about the tooling or this handoff goes into the submitted repo.

## Goal

A finished, polished Level 5 submission, staged locally as a stack of PR branches, ready
before Teleport opens the Slack channel. Then Lev opens the design PR, adjusts to feedback,
and opens the implementation PRs one at a time.

## Status

- Design: skeleton in `levb-design.md` (Oct 8). Decisions already made there: cgroup v2,
  `CLONE_INTO_CGROUP` via `SysProcAttr.UseCgroupFD`, SIGTERM then `cgroup.kill`, one
  append-only output log per job with per-reader offsets and a close-and-replace broadcast
  channel, TLS 1.3 mTLS with separate server and client CAs, identity from the client cert,
  roles `admin` and `user`, NotFound for other users' jobs.
- Open questions: `levb-ambiguities.md` (35 items, each with a default).
- Code: none.

## Steps

### 1. Design doc (branch `pr1-design`, file `docs/design.md`)

- Turn the skeleton into a review-ready doc in Lev's plain voice: approach, scope (in and
  out), library API, proto, CLI examples, security (TLS setup, identity, authorization),
  output streaming, process lifecycle (start, stop including descendants, completion,
  cleanup), tradeoffs, testing plan, and a short Performance section (what will be
  measured, and what would come next at scale).
- Resolve each ambiguity with its default unless it is on the Slack list below; mark those
  as assumptions to confirm.
- Write `slack-questions.md` in this notes folder: 4-6 questions for day one. Candidates:
  AI tooling stance (see CONTEXT.md for the framing); committing pre-generated dev certs; the
  kernel, distro, and Go version they test on, and whether the server may run as root;
  whether namespaces are expected at Level 5; stacked PRs and reviewer handles; which block
  device `io.max` should target.
- STOP for Lev's review.

### 2. Spikes, on the two risky parts (throwaway branches `spike-output`, `spike-cgroup`)

- Output log: concurrent append and many readers, late joiners from offset 0, context
  cancel unblocks a waiting reader, EOF only after job end and drain, a blocked reader burns
  no CPU, binary data round-trips. Benchmark 1, 10, 100 readers: throughput and allocs/op.
- cgroup lifecycle in Docker (see CLAUDE.md): create the job cgroup, start the child inside
  it, apply limits, kill all including a grandchild that called `setsid` and still holds the
  stdout pipe, observe `populated 0`, remove the cgroup, clean up leftovers at startup.
- Report findings that change the design. STOP for Lev.

### 3. Implementation PRs (stacked branches)

| Branch | Content | Acceptance |
|---|---|---|
| `pr2-output` | `pkg/output`: append-only log, readers, broadcast wakeup | race-clean stress tests, benchmarks with numbers in the PR text |
| `pr3-job` | `pkg/cgroup` and `pkg/job`: Manager with Start, Stop, Status, Output, Shutdown | Docker tests for limits, descendant kill, completion, cleanup; skips cleanly on Mac |
| `pr4-server` | `api/v1` proto and generated code, `internal/tlsconfig`, `internal/server`, `cmd/worker-server` | TLS tests (wrong CA, no client cert, expired, wrong role), authz table tests, streaming end to end |
| `pr5-cli` | `cmd/worker`, `cmd/certgen`, committed dev certs, README with build and run | end-to-end run in Docker: start, logs -f from two clients, stop, status |

Each PR gets a description in Lev's voice: what, why, how it was tested, numbers where
relevant, and the TODOs it leaves. Draft it as `prN.md` in this notes folder, not in the
repo. STOP after each PR for Lev's review.

## Reviews (before Lev sees each PR)

Run these personas in review mode on the PR diff, in parallel, and fold their findings in or
list why not:

| PR | Reviewers |
|---|---|
| pr1-design | djb (security and process lifecycle), lieut-data (scope), hardy-francis (performance section and streaming design) |
| pr2-output | kozlovic, hardy-francis, sysoev |
| pr3-job | kozlovic, djb, hardy-francis |
| pr4-server | kozlovic, djb, lieut-data, hardy-francis |
| pr5-cli | lieut-data, bradfitz |

The bar is polish for a performance hire: tight hot paths, measured, with no extra layers.
Where hardy-francis or sysoev push for complexity (sharding, custom allocators, caches), the
answer is a TODO with the expected gain, unless a benchmark in the repo shows a real win and
the code stays simple.

## Rules

- Never commit, push, create the GitHub repo, or post anything without Lev's explicit ask.
- Every line must be something Lev can explain in the walkthrough. Prefer the obvious
  correct mechanism over a clever one.
- ASCII only. No em dashes.
