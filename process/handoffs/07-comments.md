# Handoff 07: make every comment clear to a reviewer reading cold

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, `main`. Mode: code, comments only.
Do not commit. Do not change code, names, or behavior: every hunk must touch only
comment lines (and the line wrapping of comments).

## Why

Lev found comments he could not follow, for example:

```go
// The message holds text from the server, or from its certificate, so that a
// hostile server could otherwise send terminal escapes or forge more lines.
```

now:

```go
// The message can contain text chosen by the server (or written in its certificate).
// Replace unprintable characters, so a malicious server cannot send terminal control
// codes or add fake lines to our output.
```

The readers are Teleport engineers reviewing the submission (docs/challenge.md, "Areas of
focus" and "Trade-offs"): strong Go engineers, not necessarily experts in cgroups,
pidfds, or post-quantum TLS, reading quickly. The challenge values TODOs that show "your
thinking" and "a clear path to a solution", and penalizes unstructured code. Where a Go
convention fights clarity for that reader, clarity wins (a doc comment still starts with
the name it documents; that costs nothing).

## The bar

- Plain words, short sentences, one idea per sentence. Say what the code does and why,
  in that order. Prefer "so that X" over "which X could otherwise Y".
- No cryptic references: no review rounds, persona names, "item 5", "see above", bare
  section numbers without a name ("design, section 6 (Out of scope)" is fine), or
  acronyms and kernel terms a Go engineer would not know without a short gloss the first
  time in a file (e.g. "pidfd (a file descriptor for a process, so a reused pid is never
  signalled)").
- Cut comments that narrate the next line. Keep every comment that says why, what could
  go wrong, or what is left out.
- TODOs: keep every one; each says what is missing and the plan, in one or two plain
  sentences.
- Shorter is better when nothing is lost. Do not add comments to code that is clear.
- ASCII only; wrap at the file's existing width (about 92 columns).

## Split (in parallel, disjoint files)

- lieut-data: `internal/output`, `internal/cgroup`, `pkg/job`, `internal/testutil`
  (code and tests).
- bradfitz: `internal/tlsconfig`, `internal/server`, `cmd/certgen`, `cmd/worker`,
  `cmd/worker-server`, `e2e`, `demo.sh`, `api/v1/generate.go`. Skip the generated
  `*.pb.go`; touch `api/v1/jobworker.proto` comments only if one is unclear, then run
  `go generate ./api/v1` and check the generated diff is comments only.

## Acceptance

`git diff` touches only comments (say how you checked); gofmt, `go vet` (darwin, linux),
and `go test -race ./...` on the Mac pass; ASCII only. Report the files touched, about
how many comments were rewritten or cut, and up to five before/after examples of the
biggest improvements.
