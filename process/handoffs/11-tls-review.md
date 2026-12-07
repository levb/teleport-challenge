# Handoff 11: review of the TLS choices after the source check

Repo: `/Users/levbrouk/src/github.com/levb/job-worker`, working tree on `main` (read the
working tree: `docs/design.md` has unstaged edits). Mode: review only. Do not edit, stage,
or commit anything. djb and filippo review separately; where they disagree, filippo's view
wins, as in every crypto review here.

## Why

Checking the design's references against their sources found claims the sources do not
make (listed below; the working tree's `docs/design.md` already has them corrected). Lev
asked for a review of the TLS choices themselves, in the light of what has been published
since the NSA's advisory of 1 Dec 2026. His goal: simplicity, and meeting the challenge's
criterion, which is (docs/challenge.md, Level 5): "Use mTLS authentication and verify
client certificate. Set up strong set of cipher suites for TLS and good crypto setup for
certificates. Do not use any other authentication protocols on top of mTLS."

## What we do today

`tlsconfig/tlsconfig.go`, `cmd/certgen`, and "Security" and "Tradeoffs" in
`docs/design.md`:

- TLS 1.3 only (`MinVersion`); the record cipher is Go's choice.
- Key exchange: `CurvePreferences` holds one group, `SecP384r1MLKEM1024`, on both ends.
- Certificates and handshake signatures: ML-DSA-87 only. The key and CA are checked at
  load (`checkKey`, `loadCA`), and the peer's verified leaf at every handshake, resumption
  included (`checkPeer` in `VerifyConnection`).
- Separate server and client CAs, CA keys discarded by certgen, leaf certs valid 30 days,
  key files 0600.

## Facts checked for this review

Go 1.27.1 (`go env GOROOT`, `src/crypto/tls/common.go`):

- Groups: `X25519MLKEM768`, `SecP256r1MLKEM768`, `SecP384r1MLKEM1024`, and the pure
  `MLKEM1024`, besides the classical curves. The defaults include the three hybrids.
- Signature schemes `MLDSA44`, `MLDSA65`, `MLDSA87`; `crypto/x509` handles ML-DSA certs.
  There are no composite certificates.
- TLS 1.3 cipher suites cannot be configured.

RFC 10024, "Post-Quantum Traditional (PQ/T) Hybrid Key Agreement Mechanisms for TLS 1.3"
(Aug 2026, Standards Track), https://www.rfc-editor.org/rfc/rfc10024:

- Defines `X25519MLKEM768`, `SecP256r1MLKEM768`, and `SecP384r1MLKEM1024`. The IANA
  "Recommended" field is Y for the first and N for the other two.
- On the P-384 group: "This group is intended for high-security environments that require
  FIPS-approved mechanisms with an increased security margin."

The NSA advisory (read only as quoted by the pages below; the PDF was not fetched):

- "If needing a hybrid key exchange, configure according to IETF RFC 10024
  specifications."
- An inventory item: "algorithms not approved in CNSA 2.0 or CNSA 1.0 (e.g., DSA, elliptic
  curves other than P-384 or P-521 for ECDH or ECDSA, EdDSA, ...)".
- CNSA 2.0 names ML-KEM-1024 and ML-DSA-87; CNSA 1.0 names P-384 and RSA 3072.

The CNSA 2.0 profile for TLS 1.3 (Internet-Draft draft-becker-cnsa2-tls-profile-06, 30 Oct
2026, work in progress): only ML-DSA-87 for signatures; only ML-KEM-1024 for key
exchange, with no hybrid listed; `TLS_AES_256_GCM_SHA384`.

Filippo Valsorda, "What to Make of the NSA Advisory" (2 Dec 2026),
https://words.filippo.io/nsa-advisory/:

- His summary of the advisory: "256-bit elliptic curves (P-256 and
  Curve25519/X25519/Ed25519) are likely broken or significantly weaker than we thought",
  and "RSA and P-384 might be fine as an interim solution". On 4 Dec he said he stands by
  it.
- His advice: "get your TLS connections to X25519MLKEM768, get your private PKI to ML-DSA
  (or RSA 3072/P-384 if you really can't do it)". He picks `X25519MLKEM768` "since it's the
  most widely available solution".
- "CNSA 2.0 specifically requires the largest parameters, ML-DSA-87 and ML-KEM-1024, but
  that's because it uniformly targets the 256-bit security level." He names no ML-DSA
  parameter set for a private PKI and does not mention `SecP384r1MLKEM1024`.

Filippo Valsorda, "Re: Composite ML-DSA", IETF TLS list (15 Apr 2026),
https://mailarchive.ietf.org/arch/msg/tls/oh3jmmkHzHdp1hk4R4M9QjkmvBk/: composite
signatures are "a net negative"; "Composite keys leak all over the API and
application/configuration layer."

Daniel J. Bernstein, "Exploiting ML-DSA bugs" (1 June 2026),
https://cr.yp.to/papers/mldsa-20260601.pdf:

- Section 9.5: "Using solo ML-DSA rather than Ed25519+ML-DSA would damage security, so
  don't do that." Section 9.2: by the paper's model, moving from Ed25519 to ML-DSA within
  the next 5 years would also damage security. It gives no recommendation between Ed25519
  and Ed25519+ML-DSA.
- His guide to solo-PQ talking points, https://nsa.2026.action.cr.yp.to/guide.html, argues
  for ECC+PQ over solo PQ in key exchange.

Other readings since the advisory:

- Symbolic Software (2 Dec 2026),
  https://symbolic.software/blog/2026-12-02-post-quantum-transition/: "We see no public
  evidence that anyone can practically break P-256, X25519 or Ed25519 today", but "their
  classical security margin has likely narrowed significantly". "`X25519MLKEM768` is a
  reasonable default" for general commercial use; "ML-DSA remains our default
  recommendation" for signatures, parameter set by threat model.
- Marin Ivezic (3 Dec 2026), https://postquantum.com/security-pqc/nsa-post-quantum-advisory/:
  of the RFC 10024 groups, "only SecP384r1MLKEM1024 is built from algorithms the NSA
  lists, P-384 and ML-KEM-1024"; "X25519MLKEM768 doesn't qualify under CNSA 2.0".
- Bruce Schneier (3 Dec 2026),
  https://www.schneier.com/blog/archives/2026/12/nsa-urging-transition-to-post-quantum-cryptography.html:
  "This implies a break to elliptic curve systems", "almost certainly not a break that
  exposes operational systems"; a later note repeats an unverified report that P-256 was
  broken.

## What the source check corrected in the design

- "In Valsorda's reading ... P-384 is acceptable for now" was given as the reason for our
  key exchange. He offers P-384 as an interim for authentication and advises
  `X25519MLKEM768` for TLS.
- "He [Bernstein] would use Ed25519 until Go can require both": the paper gives no such
  recommendation.
- "A double signature doubles the verifier code" and "the bug risk is better met by
  upstream test vectors" were given as Valsorda's; neither source says so.
- "The advisory lists EdDSA among the algorithms to retire": the advisory, as quoted,
  says "not approved in CNSA".

## The question

For each choice, say keep or change, and why, in a few lines:

1. The key exchange: `SecP384r1MLKEM1024` alone, against `X25519MLKEM768` (alone, or Go's
   defaults with no `CurvePreferences`), against pure `MLKEM1024`.
2. The signatures: ML-DSA-87 alone, against another parameter set, or a classical
   algorithm, or both.
3. The pinning: `CurvePreferences` with one group; `checkKey` at load; `checkPeer` at
   every handshake. Is each worth its code for this challenge?
4. Anything else in `tlsconfig` or certgen that the consensus since the advisory changes.
5. The rationale as now written in "Security" and "Tradeoffs" of `docs/design.md` (working
   tree): is every sentence true to the sources above, and is there a simpler, truer way
   to state why we chose what we chose? Propose the sentences.

Rank your points. Lev wants the simplest setup that meets the challenge's criterion and
stands up to a reviewer who has read the pages above; a change must pay for itself
(the streaming benchmarks, the tests, and the docs all assume today's algorithms). If the
choices are right as they are, say "no change" plainly; do not invent findings.
