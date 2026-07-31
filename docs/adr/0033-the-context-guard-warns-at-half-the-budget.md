# ADR-0033: The context guard's warn tier fires at half the budget, not two-thirds

- **Status:** Accepted
- **Date:** 2026-07-31
- **Deciders:** Bogdan Dzekic

## Context
The `[context-guard]` hook fires in two tiers off one transcript-size estimate: a
`warn` ("plan the stop") and a `hard` at the 120k budget ("hand off now"). The warn
tier exists because self-estimation alone let the hard tier fire late four runs
running (ADR-0011). At a warn fraction of 0.66 the two tiers sat only ~41k apart,
and that buffer keeps being jumped clean over: a single large tool call — a big
status file, a log, a diff read — can add tens of thousands of tokens in one step,
so the session crosses from "silent" to "hard" with no useful warning in between.
That failure shape has now recurred three times (`bosun-m3a-finalizers-teardown`,
`bosun-m3b-paymentstack`, and `bosun-m4a-gitops`, whose session-4 stop hit ~126k
hard with no preceding warn), clearing the rule-of-three gate.

## Decision
Default `CG_WARN_FRACTION` drops from `0.66` to `0.5`, widening the warn-to-hard
buffer from ~41k to ~60k tokens. Changed in `~/.claude/hooks/context-guard.sh`
(the shell default plus both Python fallback literals) and in the two places that
quote the threshold as prose: `~/.claude/CLAUDE.md` and `~/.claude/skills/ship/SKILL.md`.
The source is retro `2026-07-31-bosun-m4a-gitops`.

## Alternatives considered
- **Add machinery — per-tool-call deltas, a rate-of-growth tier.** Rejected: the
  guard's value is that it is mechanical and cheap; a one-constant change buys the
  same headroom with no new failure surface.
- **Leave it and rely on sub-step self-estimation (ADR-0011).** Rejected: that rule
  is already in force and is exactly what failed on the fourth-through-sixth runs.
- **Raise the budget instead of lowering the warn.** Rejected: it inflates the thing
  the guard exists to enforce rather than improving the notice before it.

## Consequences
The warn now fires around 60k — roughly mid-session — so it is a genuinely early
signal and a long Phase 7 can still be re-planned when it lands. Cost: more warns,
some of them on sessions that would have finished comfortably anyway. That is the
accepted trade; a warn is advisory by construction and costs one line of context,
while a missed warn costs a ceiling breach. The `CONTEXT_GUARD_WARN_FRACTION`
env override is unchanged for anyone who wants the old behaviour.
