# ADR-0076: The front door is a contract, so its order, its vocabulary and its claims are fixed

- **Status:** Accepted · governs `README.md` and `PRD.md` · extends [ADR-0021](0021-baseline-claims-are-verified-against-history.md) from claims in commits to claims in documents · reads on [ADR-0070](0070-the-c4-diagrams-are-mermaid-flowcharts-not-mermaids-c4-blocks.md)
- **Date:** 2026-08-05
- **Deciders:** Bogdan Dzekic

## Context
A reader arriving cold at this repository decides in roughly fifteen seconds whether it is worth
more of their time, and they decide it on `README.md` — before a line of Go, before the ADRs,
before the diagrams [ADR-0070](0070-the-c4-diagrams-are-mermaid-flowcharts-not-mermaids-c4-blocks.md)
was written to protect. The front page is therefore not documentation *about* the project in the
way `docs/architecture.md` is; it is the project's only interface with a reader who has not yet
decided to have one.

Before this decision the front page did not behave like an interface. It was **1202 lines** — long
enough that the answer to "what is this and does it work?" was somewhere in the middle — and it
used the internal increment codes **46 times** in prose, describing capabilities as the milestones
that delivered them ("M4b adds an External Secrets pair", "M6 adds the observability golden path").
`PRD.md` did the same in its header rows, in §8's heading, and in a §9 success metric.

Both faults share a cause worth naming: **the front door was written by the person who built the
project, in the vocabulary of building it.** To that author "M5 added preview environments" is the
most natural sentence available — dense, accurate, carrying the history. To a reader it carries only
the signal that they are holding somebody's internal working document rather than a released
project, which is the clearest tell of a learning draft and costs more credibility than any missing
section.

A third fault the first two hide: a README is the one document in the repository that readers
**execute**. Its commands, badge, links and counts are claims, and unlike the claims in Go files
nothing compiles them. A `make` target renamed six months ago, a badge pinned to a branch that no
longer exists, an anchor into a retitled section — each decays silently, and each is found by a
stranger at the exact moment they were extending trust.

## Decision
**`README.md` and `PRD.md` are treated as a contract with three clauses.**

### 1. A fixed section order, shared with the sibling repositories
The front page runs, top to bottom:

> H1 + italic tagline → two badges (CI, licence) → blockquote disclaimer → **Status** ("Feature-complete."
> then capability prose) → **Features** as capability bullets, closing with the pointers into
> `docs/` → **Architecture** → **Quickstart**, prerequisites first → the domain sections
> (GitOps, previews, chaos, demo, alerts) → **Repository layout** → **Scope & limitations** →
> **License** last.

The order front-loads *what it is* and *what state it is in*, and defers *what it does not do* to
the end, where it informs a reader who has already decided to care instead of deterring one who has
not. Prerequisites come before the first command because a Quickstart that fails on step one is
worse than no Quickstart. The disclaimer sits third — above every command — because "kind only, no
production traffic" is a fact a reader needs before `make dev-up`, not after it.

The same order is used by payment-rail and Tollgate. That is the point of fixing it: a reader who
has navigated one of the three can navigate the others without re-learning where anything lives.

### 2. No development-process vocabulary, and no increment codes as shorthand
Front-door prose describes capabilities the software **has**, never increments that were
**delivered**. No `M0`–`M7` codes, no phase or cadence names, no vocabulary from how the work was
scheduled.

**The exception is narrow and precise: a code may appear where it is the subject matter rather than
shorthand for a capability.** In this repository that is exactly two places. `PRD.md` §8
(`## 8. Milestones`) is a table whose rows *are* the increments — it documents the delivery history
and legitimately names `M0`–`M7`. The filenames under `docs/learning/` likewise carry the code of
the increment whose lessons they record. The rule binds **prose that uses a code as a stand-in for a
capability**; it does not bind a document that is about the increments themselves.

### 3. Every claim and every command is verified against the tree before it ships
Not reviewed — *executed*. Counts, version pins, badge parameters, paths, links, in-page anchors,
and each command's target actually resolving. The checks run for this decision, with results:

- **Badge branch.** `?branch=main` must match both the real default branch and a branch
  `.github/workflows/` triggers on. `git rev-parse --abbrev-ref HEAD` → `main`; `ci.yml` has
  `on: push: branches: [main]`. Consistent — and this pair is easy to break, because a badge keeps
  rendering a plausible-looking image after the branch behind it stops existing.
- **Every `make` target named in the README.** All 14 (`build`, `chaos-e2e`, `demo`, `demo-down`,
  `dev-down`, `dev-install`, `dev-run`, `dev-up`, `generate`, `gitops-render`, `lint`,
  `preview-e2e`, `test`, `vet`) resolve under `make -n`.
- **Every relative link and anchor.** All 14 resolve, including the cross-document anchor
  `PRD.md#9-success-metrics` against `## 9. Success metrics`.
- **Version pins.** README prerequisites say Go 1.26+; `go.mod` says `go 1.26.0`; `PRD.md`'s header
  says 1.26+ (it said 1.24+, which was wrong at the time it was written and stayed wrong).
- **The vocabulary rule itself.** `grep -E '\bM[0-7][a-c]?\b'` returns 0 hits in `README.md`, and in
  `PRD.md` returns hits only inside §8's table.

## Alternatives considered
- **Keep the increment narrative — "it is the honest history".** It is honest, and it is the wrong
  document. The history already has three homes that are *about* it: `PRD.md` §8, the ADR sequence,
  and `docs/capstone.md`. Repeating it on the front page taxes every reader to serve the one who
  wanted a changelog.
- **Let each repository order its own README to suit its subject.** Rejected: the ordering's value
  is almost entirely in being shared. Three repositories with three shapes make a reader re-orient
  three times, and the per-repo gain — a slightly better fit for one subject — is small against that.
- **Enforce the checks in CI: a link checker, a `make -n` sweep over the fenced commands, a grep for
  the code pattern.** Genuinely tempting, and deferred rather than dismissed. Fenced commands are
  not mechanically separable from prose examples here (several fences show *output* or third-party
  YAML), and a checker that must be taught exceptions is a second thing to keep true. The honest
  position is in the Consequences: this is a review obligation today.
- **Move the disclaimer below Status, so the reader meets the capabilities first.** Rejected: the
  disclaimer is load-bearing precisely because it precedes the commands.
- **Drop "Scope & limitations" — it argues against the project.** Rejected, and it inverts the
  reason the section exists. An inventory of what is deliberately not built, with reasons, is the
  strongest evidence that the scope was chosen rather than reached; the ordering already places it
  where it informs instead of deterring.

## Consequences
The front page fell from 1202 lines to 337 and answers "what is this, does it work, how do I run
it" above the fold. `PRD.md` reads as a product document rather than a schedule.

**None of this is enforced by tooling, so all of it is checked by review.** That is the standing
cost and it should not be dressed up: nothing fails when a section is inserted in the wrong place,
when a new bullet describes an increment instead of a capability, or when a renamed `make` target
leaves the Quickstart pointing at nothing. An edit to a front-door document carries an obligation
the code does not — re-run the clause-3 checks for whatever the edit touches — and only a reviewer's
attention keeps it discharged.

The exception in clause 2 needs judgement rather than pattern-matching, and that is deliberate.
"§8 documents the increments" and "this bullet uses `M6` to mean the observability work" are not
distinguishable by grep, only by asking whether the code is the subject or the shorthand.

What is bought: a reader who has read one of the three repositories knows where to look in the other
two, and the commands they copy out of the Quickstart run.

> **Re-open trigger:** a stale command, dead link or wrong count actually reaching `main`. The
> review obligation is cheap only while it is being met, and one real escape is the argument for the
> CI checks rejected above — starting with the two that need no exceptions: link resolution, and
> `make -n` over the targets named in the Quickstart.
