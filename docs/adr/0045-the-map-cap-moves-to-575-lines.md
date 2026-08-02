# ADR-0045: The codebase-map cap moves to ~575 lines, and ADR-0039's mechanism is untouched

- **Status:** Accepted
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic
- **Amends in part:** [ADR-0039](0039-a-map-cap-breach-escalates-at-the-third-refresh.md)

## Context
[ADR-0039](0039-a-map-cap-breach-escalates-at-the-third-refresh.md) armed an escalation for a cap
breached seven milestones running: a `K`-counter in the map's `OVER CAP` blockquote, and at `K >= 3`
a mandatory trim work package. It fired for the first time at the M5b wrap. **The mechanism worked
exactly as designed and the debt is still there**, which is the only interesting fact in this ADR.

Two deliberate trim passes have now run against the map. The second was the escalation's own work
package — trim-only, no re-survey, no new content, so its output is a clean measurement of what is
left to cut. It removed **82 lines and added none**, landing the map at **573**: −29 from `Entry
points & flows`, −16 `Hotspots`, −10 `Decision index`, −9 `Modules`, −9 `Testing & commands`,
−5 `Overview`, and smaller cuts across the rest. Prose compressed; no verified fact dropped.

**ADR-0039's escalation was banking on a structural cut that does not exist.** The accounting it
carried — in the map's own blockquote — assumed that dropping the `Decision index`'s `Governs`
column would take that section from 73 lines to ~45. That is arithmetically false, and the error is
worth naming because it is easy to make again: **a markdown table row occupies exactly one line
however many columns it carries**, so deleting a column recovers **zero** lines. Confirmed by
inspection — every one of the forty-four ADR rows is a single physical line. The column was kept; it
is the map's only decision→artifact reverse index, and the thing a fresh agent most wants from it.

**Nor does the next cut on offer reach 500.** Dropping the three `###` subsections under `Modules`
(`config/gitops/`, `hack/`, per-package notes, −60) *and* collapsing the seven process-ADR rows into
the sentence that already names them (−7) lands at **506**. Both are navigational content, not fat.

The figure is simply older than the repository. ~500 was set when the map covered materially less
than it does today: three CRDs (`ManagedApp`, `PaymentStack`, `PreviewEnvironment`) and their three
reconcilers, a four-tree GitOps delivery layout (`base`/`envs`/`argocd`/`secrets`), a preview-
environment CI pipeline, four `hack/` scripts, two `package main`s, and 44 prior ADRs.

## Decision
**The cap moves from ~500 to ~575 lines. Nothing else about ADR-0039 changes.** The `OVER CAP`
blockquote, the `K` counter and its carry-forward rules, `REQUIRES TRIM WP` at `K >= 3`, and the
reset-by-landing-under-cap all stand exactly as written; only the number they compare against moves.
That number appears three times in `~/agent-kit/.claude/agents/cartographer.md` — refresh-algorithm
step 6's threshold, its blockquote template, and the guardrail line — plus the installed copy at
`~/.claude/agents/cartographer.md`; all four move together or the rule reads inconsistently.

This is ADR-0039's own re-open clause being honoured rather than overruled. It said: *"Re-open if a
trim WP is scheduled and the map is back over cap within two milestones — that would mean the cap is
wrong, not the mechanism."* The WP was scheduled, it ran, and the map is over cap inside the same
milestone. The clause names its own verdict, and this ADR records it.

**~575 rather than a comfortable round number is the point.** The map is at 573, so the new cap
grants two lines of headroom and the very next accretion trips the counter again. Two passes'
evidence is that the compressible fat is gone: what remains is paths, symbol names, ADR rows and
hotspot identifications that a fresh agent cannot cheaply re-derive. 575 is the honest post-trim
floor, not a ceiling anyone gets to grow into.

## Alternatives considered
- **Hold ~500 and schedule a second trim work package.** Rejected: the measured cuts that remain are
  the `Modules` subsections and the process-ADR rows, they total −67 against a −73 requirement, and
  they delete navigation. A cap a repository cannot reach without deleting the content the map
  exists to provide is a cap set for a different, smaller repository.
- **Drop the cap and let the map be as long as it is.** Rejected: the cap's job is not the number,
  it is forcing a periodic deliberate curation pass. Both trim passes earned their keep — the first
  found real duplication, the second found the arithmetic error above. Remove the cap and nobody
  ever reads the map with a knife again.
- **Round up to ~600 for headroom.** Rejected on ADR-0039's own reasoning, which turned down exactly
  this move as "a quiet round-up to current size". 600 would hand out ~27 lines of growth that no
  measurement supports, and would push the next escalation a milestone or two further out.
- **Per-section caps instead of a whole-file one.** Rejected: it is new machinery for a rule whose
  whole value is that it is one `wc -l`, and section sizes are exactly what a refresh should be free
  to rebalance.

## Consequences
The map is compliant as of the trim pass, and the `OVER CAP` blockquote is deleted at the next
refresh that confirms it under 575. The escalation stays armed and stays sensitive: with two lines
of slack, the next milestone that adds content starts a fresh streak, and three of those buy another
trim work package. The cost is honest and small — the map is ~15% longer than the figure the kit
advertised, and "a map nobody can skim is not a map" is now being asserted at 575 rather than 500.

Nothing in the cartographer's cost or blast radius changes: it still edits one file, still trims
within its step-6 budget, still never drops a verified fact to hit a line count.

> **Re-open trigger:** a trim pass that recovers more than ~40 lines of genuinely duplicated content
> — the same fact stated in two sections, not prose merely tightened. That would show compressible
> fat had returned, and therefore that 575 was set too early against a map that was still padded.
