# Handoff 03a, crypto review: `internal/tlsconfig` and `cmd/certgen`

Mode: review only. Do not edit anything in the repo; scratch files go in your own temp dir.
Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main`. Target:
`internal/tlsconfig/` and `cmd/certgen/` (untracked), written by the bradfitz persona from
`process/handoffs/03a-tls.md`, then `03a-tls-fixes.md` (lieut-data's API review, already
applied). Context: `CLAUDE.md`; `docs/design.md` section 1 (Security), section 3 (Security),
section 5 (Tradeoffs: the ML-DSA alone entry), section 6, section 7 (Server).

djb and filippo review this in parallel, each from their own profile; you will not see each
other's report. Lev decided the algorithms after the NSA's Dec. 2026 PQC advisory and
Valsorda's post on it: TLS 1.3 only; key exchange `SecP384r1MLKEM1024` only on both ends (no
classical fallback, no other hybrid); every key and signature ML-DSA-87, since Go 1.27 has no
composite certificates; CNSA 2.0 levels because the server is not at scale and handshake
cost does not matter. Argue with any of it on the merits; Lev wants your real view, and the
design doc's Tradeoffs entry should end up stating it fairly.

Lev's bar for code: simplest correct ("worse is better", about 2 on a 1-5 scale toward New
Jersey), an error plus a TODO for rare cases, no wrappers, no knobs or API beyond what the
server (next phase: gRPC via `credentials.NewTLS` and an HTTP/1.1 port), the CLI, certgen, and
tests need.

Focus:
- the algorithm choices and how they are pinned (`CurvePreferences`, the ML-DSA set in
  `create`), and whether pinning is the right call between peers we control;
- certificate minting: CA constraints, key usage and EKU (`Issue` now requires exactly one of
  `serverAuth`, `clientAuth`), serials, validity, key storage format (PKCS#8, seeds),
  randomness, what certgen writes and discards;
- verification: `ClientAuth`, CA pools, separate CAs, `ServerName` left to the dialer, the
  key-file mode check;
- tests: do they prove the security claims (refused peers, pinned algorithms), and what is
  missing (test vectors, a malformed or hostile cert, anything you would fuzz);
- the design doc's Security and Tradeoffs text: anything wrong or missing.

You may run the tests: `go test -race -count=1 ./internal/tlsconfig/... ./cmd/certgen/...`
(no root or Linux needed). Report: verdict (approve / approve with nits / request changes),
findings ranked by severity with file:line, the concrete failure or attack for each, the fix
you would demand, your view on the algorithm choices in two or three sentences Lev can quote,
and what you verified versus inferred. Under 900 words.
