# Handoff 03a: `internal/tlsconfig` and `cmd/certgen`

Mode: code. Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`
(last commit `job: Manager for starting, stopping, and streaming jobs`). Do not commit, and
do not create branches or worktrees; Lev reviews the working tree. Touch only
`internal/tlsconfig/`, `cmd/certgen/`, and a new `.gitignore`.

Read first: `CLAUDE.md`, then `docs/design.md` section 1 (Security), section 2 (CLI,
Packages, Hardcoded values), section 3 (Security), and section 7 (Testing, Server). The
design is decided; implement it. If something in it is wrong or cannot be built as
written, stop and report. The next phase, `internal/server` and the CLI, builds on this
package: the server and CLI load their configs from it, and the server's tests mint their
certs with it (including an expired one) in `t.TempDir()`.

## How to judge choices

Lev's bar: simple, even simplistic, with clear TODOs for what is left out. Lean "worse is
better": a rare case gets an error plus a `// TODO:`, not machinery. No wrappers (no
function that only forwards to another, no helper that exists only for a test), basic types
unless a type earns its keep, intention-revealing names, comments that say why. This is an
interview challenge, not a public library: keep the exported API to what the server, the
CLI, certgen, and tests need.

## Task

1. `internal/tlsconfig`, standard library only; it must build on any OS, since the CLI
   imports it.
   - Server config: TLS 1.3 minimum, the server cert and key, `ClientAuth:
     RequireAndVerifyClientCert` against the client CA.
   - Client config: TLS 1.3 minimum, the client cert and key, `RootCAs` the server CA, and
     `ServerName` from the address.
   - Both: `CurvePreferences` is `X25519MLKEM768` only, no classical fallback (added after
     the NSA's PQC advisory and Filippo Valsorda's post on it: drop 256-bit ECC key
     exchange; we control both ends).
   - Callers set `NextProtos` (gRPC `h2`, the HTTP port `http/1.1`); say so in the doc.
   - Loading a key file refuses any group or other permission bits; the error names the
     file, its mode, and the fix (`chmod 600`).
   - Minting, for `cmd/certgen` and tests: a CA, and a leaf signed by a CA with a CN, one
     OU, the `serverAuth` or `clientAuth` EKU, DNS names, and a validity window (tests need
     an expired leaf). ML-DSA-65 keys and signatures (`crypto/mldsa`, FIPS 204), which Go
     1.27's `crypto/x509` and TLS 1.3 support; the parameter set in one constant, so
     ML-DSA-87 (CNSA 2.0) is a one-line change. Random 128-bit serials. PEM with the
     standard library.
2. `cmd/certgen`, `flag` only:
   - Creates the server CA and the client CA; signs the server cert (`localhost`,
     `serverAuth`) and the client certs `admin` (OU `admin`), `alice` and `bob` (OU
     `user`), all `clientAuth`, 30 days.
   - Writes `certs/dev/` (a `-dir` flag) as 0700 with 0600 keys: `server-ca.crt`,
     `client-ca.crt`, `server.crt`/`.key`, `admin.crt`/`.key`, `alice.crt`/`.key`,
     `bob.crt`/`.key`. Discards the CA keys. Refuses an existing directory unless `-force`.
   - Add `certs/` to a new `.gitignore`.
3. Tests, table subtests, `-race`:
   - A real mTLS handshake over loopback succeeds with good certs; assert the negotiated
     version, the curve (`X25519MLKEM768`), and that the peer certs are ML-DSA-65.
   - It fails for: a client cert from the wrong CA, an expired client cert, no client cert,
     a client cert signed by the server CA, a server cert for the wrong name, a client cert
     with only `serverAuth`, a client limited to TLS 1.2, and a client limited to classical
     key exchange (X25519 only).
   - Key file modes: 0600 accepted; 0640, 0604, 0644 refused.
   - certgen writes the expected files and modes, no CA key anywhere, and its certs
     complete a handshake.

## Rules

As in `CLAUDE.md`: standard library only; ASCII only; gofmt, `go vet` (both GOOS), and `go
run honnef.co/go/tools/cmd/staticcheck@v0.8.2` clean; a short doc comment on every exported
identifier; errors wrapped with `%w` and context; no package-level mutable state.

## Running

Nothing here needs Linux or root: `go test -race -count=3 ./internal/tlsconfig/...
./cmd/certgen/...` on the Mac. Run it once on the test machine too:

```sh
rsync -az --delete --exclude .git -e "ssh -S $HOME/.ssh/cm-agent-smith" ./ agent-smith:job-worker/
ssh -S $HOME/.ssh/cm-agent-smith agent-smith 'cd job-worker && GOTOOLCHAIN=go1.27.1 go test -race -count=3 ./internal/tlsconfig/... ./cmd/certgen/...'
```

If the control socket is gone, reopen it with `gcloud compute ssh agent-smith --zone
us-west1-b -- -o ControlMaster=yes -o ControlPath=$HOME/.ssh/cm-agent-smith -o
ControlPersist=12h -N -f`.

## Acceptance

- Tests pass with `-race -count=3` on both machines; gofmt, vet, and staticcheck clean.
- Report: files and sizes; the exported API; test commands with summarized output; the
  weakest assumption; anything in the design that should change.
