# ADR-0067: The codebase-map cap moves to ~635 lines, and the Decision index stays whole

- **Status:** Accepted · amends [ADR-0045](0045-the-map-cap-moves-to-575-lines.md) · leaves [ADR-0039](0039-a-map-cap-breach-escalates-at-the-third-refresh.md)'s mechanism untouched
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic (user ruling)

## Context
[ADR-0045](0045-the-map-cap-moves-to-575-lines.md) moved the codebase-map cap from ~500 to ~575, set
deliberately two lines above the then-current 573 so that "the very next accretion trips the counter
again". It did. The map has been over cap at every refresh since — M6, M7a, and now M7b, which is the
**fourth consecutive breach** and would arm
[ADR-0039](0039-a-map-cap-breach-escalates-at-the-third-refresh.md)'s trim work package for the second
time.

The map is **632 lines**, measured this session. The question is what those 57 lines over cap are, and
the answer is not fat. Two deliberate trim passes have already run; the second was trim-only, cut 82
lines and added none, and its own output is the measurement that **prose compression is exhausted** —
what is left is paths, symbol names, hotspot identifications and ADR rows that a fresh agent cannot
cheaply re-derive.

**The growth since 575 is Decision-index growth.** M6 added ten ADRs, M7a five, M7b six: twenty-one
rows in three milestones, one physical line each, roughly the whole overage. That is the index doing
exactly its job — it is the map's only decision→artifact reverse index, and the thing a fresh agent
most wants from it. A cap that a repository breaches *by recording decisions* is measuring the wrong
thing.

Offered three options — accept a fourth consecutive breach, split the Decision index behind a pointer
file, or raise the cap — **the user ruled: raise the cap.**

## Decision
**The cap moves from ~575 to ~635 lines. Nothing else changes.**
[ADR-0039](0039-a-map-cap-breach-escalates-at-the-third-refresh.md)'s `OVER CAP` blockquote, its `K`
counter and carry-forward rules, `REQUIRES TRIM WP` at `K >= 3`, and the reset-by-landing-under-cap
all stand exactly as written; only the number they compare against moves. As with ADR-0045, that
number appears three times in `~/agent-kit/.claude/agents/cartographer.md` — refresh-algorithm step
6's threshold, its blockquote template, and the guardrail line — plus the installed copy at
`~/.claude/agents/cartographer.md`; all four move together or the rule reads inconsistently.

**~635 rather than a comfortable round number, for ADR-0045's own reason.** 0045 set 575 against a
573-line map: the cap is set just above the honest post-trim size, not at a figure anyone gets to grow
into. 632 measured, so 635 grants three lines — about two more ADR rows — and the next milestone that
records a decision trips the counter again. 700 would hand out ~68 lines of growth no measurement
supports and push the next deliberate curation pass a year out.

**The Decision-index split is explicitly rejected, not merely unchosen** — it must not be re-proposed
at the next breach.

This is ADR-0039's own re-open clause being honoured for the second time: *"Re-open if a trim WP is
scheduled and the map is back over cap within two milestones — that would mean the cap is wrong, not
the mechanism."* ADR-0045's separate trigger — a trim pass recovering ~40 lines of genuinely
duplicated content — has **not** fired, and its absence is the evidence that 575 was honest when it
was set, and that the map has grown rather than sagged.

## Alternatives considered
- **Accept a fourth consecutive breach and schedule the trim work package.** Rejected: the measured
  remaining cuts delete navigation, and a WP whose only honest output is "there is nothing left to
  cut" costs a work package to learn what two prior passes already established.
- **Split the Decision index into a pointer file.** Rejected by ruling, and on its merits: it turns
  one `wc -l` and one file into two artifacts to keep in sync, and it hides the section a fresh agent
  reaches for first behind an extra read — while the map's *content* is unchanged, so the "map nobody
  can skim" concern is not addressed, only relocated.
- **Drop the cap entirely.** Rejected on ADR-0045's reasoning, unchanged: the cap's job is not the
  number, it is forcing a periodic deliberate curation pass. Remove it and nobody reads the map with
  a knife again.
- **Cap the map's prose sections and exempt the Decision index.** Rejected: it is per-section
  machinery for a rule whose whole value is that it is one measurement, and it would let the prose
  sections grow to their own cap while the exemption absorbs the rest.

## Consequences
The map is compliant at 632 as of this milestone's refresh, and the `OVER CAP` blockquote is deleted at
the next refresh that confirms it. The escalation stays armed and stays sensitive at three lines of
slack. The cost is stated plainly: the cap has now moved twice, 500 → 575 → 635, and each move was
argued from a measurement rather than from comfort — but a figure that only ever moves upward is a
figure to be suspicious of.

> **Re-open trigger:** the next raise. A third increase would mean the whole-file line count is not
> the right control for this artifact, and the argument should shift to what the map is *for* — one
> read that orients a fresh agent — rather than to another number.
