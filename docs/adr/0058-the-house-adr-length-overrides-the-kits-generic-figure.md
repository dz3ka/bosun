# ADR-0058: The house ADR length overrides the kit's generic ≤30-line figure

- **Status:** Accepted
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
Phase 7's **Decision records** bullet in `~/.claude/skills/ship/SKILL.md` told the ADR writer to
follow the target repo's ADR README template `(≤30 lines each)`. That parenthesis is a kit default: a
figure written once, for no particular repository, and then quoted verbatim into every ADR-writing
brief the pipeline emits.

bosun's ADRs run **72–85 lines**. They are dense because the decisions are — an ADR here typically
carries a mechanism, four or five rejected alternatives with the reason each lost, and a named
re-open trigger. Thirty lines cannot hold that, so the figure does not tighten the writing; it asks
for a different document.

In M6 the ADR-writing sub-agent read the existing directory, judged the brief's number wrong against
what it saw, wrote 35–55 lines, and disclosed the deviation. The outcome was correct and the cost was
zero. But **"the sub-agent noticed the brief was wrong" is a lucky property of one agent, not a
control** — and it has now been the control three times, in three distinct goals
(`2026-07-31-bosun-m4b-secrets-eso`, `2026-08-02-bosun-m5b-preview-env-ci`, whose retro explicitly
pre-authorized proposing on a third occurrence in a different goal, and M6).

The sharper point is a precedence one. The working agreement already says repo conventions beat
generic best practice. The ADR README *is* this repo's convention and the directory is its evidence;
SKILL.md is generic machinery. The figure was the one place the kit contradicted its own precedence
rule — and it did so inside a brief, where a default reads as an instruction. The source is retro
`2026-08-03-bosun-m6-observability-golden-path`.

## Decision
The bullet now reads: follow the ADR README template **and the length of the ADRs already in that
directory — check before putting any line figure in an ADR-writing brief; ≤30 lines is a default for
a repo with no house convention, not a cap that overrides one.**

The default survives, scoped to the case it was actually written for: a repo whose ADR directory is
empty and has nothing to imitate. Where the directory has exemplars, the exemplars win and the
orchestrator is instructed to look at them *before* the brief is written, not to leave the correction
to whichever agent draws the job.

## Alternatives considered
- **Delete the figure entirely.** Rejected: the first ADR in a fresh repo has no house convention to
  read, and an unbounded brief there produces a three-hundred-line essay. The default earns its keep
  exactly where there is nothing to measure against.
- **Raise it to a larger number (~80).** Rejected: it repeats the original mistake pointing the other
  way — a figure asserted against a directory the author has not read. It would be right for bosun
  and wrong for the next repo, and the failure class is precisely "generic number vs. local reality".
- **Record the length in each repo's ADR README and have the brief cite that.** Rejected: it creates
  a second statement of a fact the directory already demonstrates, to be kept in sync by hand, and it
  does nothing for any repo that never receives the edit. A `wc -l` over two existing ADRs is cheaper
  and cannot drift.
- **Leave it and rely on the ADR writer deviating.** Rejected: that is the status quo, it worked three
  times, and each time it cost a deviation disclosure and depended on an agent choosing to override
  an explicit instruction in its own brief — the behaviour the pipeline otherwise discourages.

## Consequences
An ADR-writing brief now costs one look at the target directory before it is composed. In exchange
the pipeline stops handing sub-agents a number that contradicts the repository they are writing for,
and stops rewarding them for disobeying it. **This ADR and its three siblings were written to the
length of this directory rather than to a figure in a brief — the rule in its first application.**

What this does not fix: every other generic figure the kit carries into a repo it has not measured.
The codebase-map cap has its own escalation and its own history of being wrong
([ADR-0039](0039-a-map-cap-breach-escalates-at-the-third-refresh.md),
[ADR-0045](0045-the-map-cap-moves-to-575-lines.md)); sub-agent report caps have none. Re-open — or
rather generalise — if a third *different* kit figure is found contradicting a repo's own convention;
that would argue for a single "measure before you quote a number" rule instead of a per-figure patch.

A residual limit worth naming: length is a proxy. A house convention could as easily be about
structure — a re-open trigger in every ADR, say, or a status line that names what each decision
amends — and matching the line count while missing that would satisfy this rule and still produce a
foreign-looking document.
