# ADR-0039: A codebase-map cap breach escalates to a trim work package at the third refresh

- **Status:** Accepted · amended in part by [ADR-0045](0045-the-map-cap-moves-to-575-lines.md)
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
The codebase map carries a hard cap of ~500 lines. It has been breached for seven
consecutive milestones. An earlier fix (retro `2026-07-31-m2b-run-pane`) made the
cartographer write a `> **OVER CAP:** …` blockquote naming the offending sections
and the recoverable line count, so the debt is carried in the map itself rather
than lost in a digest. That worked as designed and is confirmed still working —
but it fixed *visibility*, not *enforcement*.

M5a shows the difference plainly. The cartographer cut ~60 lines; the milestone's
own new content added ~55; the map ended at 589 against a ~500 cap, net flat, with
the blockquote faithfully rewritten. Each refresh does its bounded trim, each
records the breach honestly, and the debt never shrinks, because no refresh has a
mandate to do more than its own pass and nothing ever schedules the sweep that
would. A cap breached seven times running without once being enforced is either
the wrong cap or the wrong mechanism, and nothing in the loop escalates.

## Decision
The breach escalates on a streak. The `OVER CAP` blockquote gains a consecutive
count, making the streak mechanically readable rather than a thing an agent must
remember across sessions:

`> **OVER CAP:** <N> lines (cap ~500), <K>th consecutive refresh over — trim <sections>, ~<M> lines recoverable.`

`K` is read off the blockquote being replaced and incremented; no blockquote → `K=1`;
a blockquote without a count (written before this rule) stands for at least one prior
breach → `K=2`. **At `K >= 3` the cartographer appends `REQUIRES TRIM WP` and makes
it the first line of its final report**, which obliges the orchestrator to schedule a
dedicated trim work package before the next milestone. The streak resets only by
landing under cap, which deletes the blockquote.

Changed in one file: `~/agent-kit/.claude/agents/cartographer.md`, refresh-algorithm
step 6. The source is retro `2026-08-02-bosun-m5a-preview-environments`.

## Alternatives considered
- **Raise the cap to ~600 and call the map compliant.** Rejected: it ratifies drift
  rather than deciding what the map is for. The cap exists because a map nobody skims
  is not a map, and 589 lines is already past skimmable. If the cap is genuinely wrong
  that deserves its own decision with a reason, not a quiet round-up to current size.
- **Let the cartographer trim without bound until it lands under cap.** Rejected: it
  blows the agent's own context budget on a refresh that is meant to be cheap — M5a's
  cartographer already hit its own `[context-guard]` at ~129k mid-pass and stopped.
  Unbounded trimming also invites dropping verified facts to hit a line count.
- **Have the cartographer trim code or open its own PR.** Rejected: the agent edits
  exactly one file by construction, and widening that is a much larger change than
  the problem warrants.
- **Keep tracking and rely on the orchestrator noticing.** Rejected: that is precisely
  the status quo, and it has now failed seven times.

## Consequences
The debt now has a scheduled discharge point instead of an indefinite carry: the
third consecutive over-cap refresh converts a tracked breach into named work. Cost:
a trim work package will occasionally land in a milestone that has nothing to do with
the map, which is the intended friction — it is what makes the cap real. The
cartographer still does not trim beyond its step-6 budget and still touches only the
map, so nothing about its cost or blast radius changes.

bosun's map enters this rule already carrying an uncounted blockquote at 589 lines,
so its next refresh is `K=2` and the one after that trips `REQUIRES TRIM WP`. Re-open
if a trim WP is scheduled and the map is back over cap within two milestones — that
would mean the cap is wrong, not the mechanism.
