# Context: Teleport job-worker challenge (2026-12-02)

## Why this exists

Lev applied to Teleport, Staff Backend Engineer - Performance (US remote), on 2026-11-25.
Teleport asked to schedule an intro call (2026-11-26). The posted loop: intro call, hiring
manager call, a Go coding challenge (about 1-2 weeks), a walkthrough call, then an offer.
The systems challenge is the Job Worker, `docs/challenge.md`, copied from
https://github.com/gravitational/careers/blob/main/challenges/systems/challenge-1.md
(last changed 2026-05-12 by Tim Ross, "Clarify and unify design document expectations";
the walkthrough call was added 2026-05-04, also by Tim Ross). Level 5 is the highest level
the challenge can score; Level 6 is internal promotion only.

Unconfirmed: that the Staff Performance loop uses this exact challenge. Lev confirms on the
intro call.

## How the process runs

1. After the hiring manager call, Lev is invited to a private Slack channel with the panel.
   The 1-2 week clock starts there. Speed does not score; quality does.
2. Design doc first, as a PR in Lev's own GitHub repo (private, panel added as
   collaborators). It needs 2 approvals, ideally within the first 2-3 days. No drafts:
   submit a doc that is ready for review.
3. Implementation in roughly 3-5 PRs, each merged after 2 approvals. Expect 1-2 rounds of
   feedback. They may end the challenge early if feedback is not absorbed.
4. Synchronous walkthrough call (hiring manager plus one interviewer) with Q&A on design and
   implementation choices.
5. Anonymous vote: +1 accept, -2 reject. One "no" outweighs two "yes" votes.

## What they grade

- Overall code quality, with the smallest scope that meets the requirements.
- They run the race detector and hunt for data races, deadlocks (example: a mutex held
  across a network call with no timeout), and goroutine leaks.
- Consistent error handling; no crashes on non-critical conditions.
- Reproducible builds.
- Tests for happy and unhappy paths of key components (authorization, output streaming,
  cgroups). No coverage target.
- Strongest transport security they can get; simple but secure authorization; no custom
  security schemes.
- Go CodeReviewComments style.

Past no-pass reasons they list: outsourcing thinking to AI (a strong recommendation to write
the doc and code yourself, not a rule; the challenge text predates current agent practice,
and Teleport's own repo has AGENTS.md and Codex bot reviews), scope creep (a caching layer
is their example), data races, deadlocks, unstructured code, not using PRs, custom auth.

## Lev's stance

- He is interviewing as a performance engineer. The submission must be POLISHED: correct,
  minimal, and visibly efficient in the mechanisms it has to build. Performance shows in the
  quality of those mechanisms and in measured numbers, not in extra layers.
- AI: Lev works with coding agents and reviews every line himself, and says so openly:
  this repo includes the agent instructions (`CLAUDE.md`), the reviewer personas
  (`process/agents/`), and the prompts he typed from 2026-12-02 on (`process/prompts/`).
  Every line must be something Lev can defend live in the walkthrough.
- Plan (changed 2026-12-02): build the whole submission, design and implementation, and
  submit the finished repo as a few logical commits, rather than a PR-by-PR review.
