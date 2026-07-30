# ADR-0021: A carried baseline or delta claim is verified against git history, not the current tree

- **Status:** Accepted
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
M3a ran across five sessions. The pre-M3a envtest count was carried through the
handoff chain as "24". It was wrong — the real figure is 32. The number survived
the resume protocol's *explicit* re-verification step in session 4, where it was
re-listed as a checked load-bearing fact, and it propagated into sub-agent briefs
before the wrap-time cartographer caught it by independently running
`git show HEAD` against both test files. The suite grew 32 → 42, i.e. 10 new
tests, not the 18 the lesson draft claimed.

The resume protocol was not ignored; it was insufficient. Its cheap check tells
you to grep the named symbols and run the test binary for its count — both of
which interrogate the *current* tree. A baseline is a statement about a point in
the past, so running today's suite cannot confirm or refute it. The check was
performed, returned a consistent-looking answer, and the wrong number was
promoted to verified.

This is the third occurrence of the shape. `bosun-m0` carried "five vs four
startup paths"; the `bosun-m2-server-side-apply` retro caught a "25/50" test
count. Both were recorded as observations below threshold with an explicit
"watch, propose on a third".

## Decision
When a claim carried across sessions is a **delta or a baseline against a point
before the current tree** — "N new tests since M", "the suite grew from X to Y",
"this file had K handlers before the refactor" — the past-side number must be
checked against history (`git show <base-sha>:<file>` or equivalent) before it is
repeated in any sub-agent brief, ADR, or lesson. Restating a figure because it
still matches what the handoff says is not a re-verification.

Recorded in `~/.claude/skills/ship/SKILL.md`, in the `/ship resume` clause,
extending the existing cheap-check rather than adding a separate step. The source
is retro `2026-07-29-bosun-m3a-finalizers-teardown`.

## Alternatives considered
- **Leave it to the wrap-time cartographer.** Rejected: that is what happened
  here, and it worked only because the cartographer chose to re-derive the number
  independently rather than trust its brief. Catching a false fact after it has
  already seeded five sessions of briefs is luck, not a control.
- **Ban carrying counts across handoffs entirely.** Rejected as too blunt.
  Baselines are genuinely useful in lessons and ADRs ("this milestone added N
  tests" is the kind of thing a reader wants). The failure is unverified
  restatement, not the carrying.
- **Require a full historical audit of every carried fact on resume.** Rejected
  as disproportionate; the existing current-tree checks already cover symbols,
  line refs and DONE claims cheaply. Only the past-side of a delta needs history.

## Consequences
One extra `git show` on resume, and only when a carried claim actually reaches
back before the current tree. In exchange, a class of false fact that is
invisible to every current-tree check stops propagating at the first session
boundary instead of the last. The rule depends on the agent *recognising* a claim
as a baseline — a number stated without its "since when" may still slip through,
which is the residual gap this ADR does not close.
