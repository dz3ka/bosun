# ADR-0059: The handoff doc quotes the `[context-guard]` firing verbatim

- **Status:** Accepted · extends [ADR-0038](0038-the-hard-tier-says-whether-a-warn-preceded-it.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
The context-budget breach is the most-recurring failure in the retro corpus, and the only class with
no durable evidence. Two decisions have already been aimed at it:
[ADR-0033](0033-the-context-guard-warns-at-half-the-budget.md) widened the warn-to-hard buffer to
~60k, and [ADR-0038](0038-the-hard-tier-says-whether-a-warn-preceded-it.md) made the hard tier state
whether a warn preceded it, so that a **single-step jump** could finally be told apart from a genuine
**warn-tier failure** — two causes that look identical at the receiving end and want opposite fixes.

M6 is the fifth hard-without-useful-warn. The hard tier fired around ~135k, past the 120k budget and
under the 150k ceiling, with `[context-guard][warn]` silent all session despite `CG_WARN_FRACTION`
being live at `0.5` (~60k). Whether ADR-0038's `jumped` clause appeared in that message is
**unknown** — and this is the whole problem. **The diagnostic adopted after the fourth occurrence ran
correctly and its output went nowhere.** A hook message is injected into a transcript that is cleared
at the end of the session; nothing reads it, nothing keeps it. Retros are therefore forced to mark
class-1 evidence "summary-reported, uncorroborated", and the fifth occurrence is exactly as
undiagnosable as the first four.

ADR-0038 closed with its own re-open trigger: *"a sixth hard-without-warn lands and the message shows
the warn stamp **was** present."* That trigger cannot be evaluated by anyone who does not write the
message down. The source is retro `2026-08-03-bosun-m6-observability-golden-path`.

## Decision
Step 2 of the **Handoff protocol** in `~/.claude/skills/ship/SKILL.md` — the list of things the
handoff doc must record — gains one clause: when a `[context-guard]` firing is what stopped the
session, the doc carries **the guard's message quoted verbatim** — the estimate, the tier, and
whether the "No warn tier preceded this" clause was present.

The handoff doc is the right home because it is the artifact that already survives the session, is
already being written at exactly the moment a firing stops one, and is already read by `/retro` and
by the resuming session. The clause costs three lines in a document that is being composed anyway.

## Alternatives considered
- **Have the hook append every firing to a log file.** Rejected on the standing reasoning of ADR-0033
  and ADR-0038: this hook runs on every tool call, must stay cheap, and must never break a session —
  file writes and rotation are new failure surface. A tempdir log also has no reader; `/retro` reads
  handoffs, prior retros and `ship-status.json`, not the machine's scratch space.
- **A new field in `ship-status.json`.** Rejected: schema keys are a hard rule there, and the size
  discipline exists because ad-hoc keys once grew a repo's status file to 25 KB against a mandatory
  `Read` every session. That file's own note already says narrative belongs in the handoff doc.
- **Record the tier and estimate, paraphrased.** Rejected: the load-bearing content is the presence or
  absence of one sentence, and a paraphrase is the first thing a summarising agent drops. Verbatim is
  also strictly cheaper to produce than a summary.
- **Move another threshold instead.** Rejected deliberately, and this is the point of the ADR: two
  threshold decisions have not stopped the shape, and a third would be a guess about which of the two
  failures is recurring. Gather the evidence that distinguishes them first, then tune.

## Consequences
From the next handoff onward, the corpus's most-recurring failure class has evidence outside a
transcript nobody keeps, and ADR-0038's re-open trigger becomes evaluable for the first time. A retro
reading a handoff can finally say *jump* or *warn-tier failure* instead of *class 1, uncorroborated*.

The gap this leaves is deliberate and must not be mistaken for absence later. The rule fires **only
when a guard firing is what stops the session**. A session stopped by a `[usage-guard]` HARD trip
records nothing here, and — sharper — a session whose hard tier fires while the goal is already
complete owes no handoff at all, which is exactly M6: the firing that motivated this decision would
not itself have been recorded under it. Paying for a handoff nobody needs, purely to log a benign
firing, costs more context than the datum is worth. So a quiet corpus after this change means
"no breach stopped a session", not "no hard tier fired".

Re-open if two consecutive recorded firings both show the warn stamp *was* present — that is
ADR-0038's trigger met with evidence, and it would mean the warn tier fires and is ignored, a
behavioural failure no threshold or diagnostic can address.
