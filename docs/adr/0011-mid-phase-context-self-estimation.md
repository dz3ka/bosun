# ADR-0011: The agent pipeline self-estimates context mid-phase rather than waiting for the guard

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
Bosun is built through the `/ship` agent pipeline, so the pipeline's own failure
modes cost this repo real time. The working agreement caps a session at ~120k
tokens with a 150k hard ceiling, and enforcement leaned on a mechanical
`[context-guard]` warning. That guard has now fired **late three times running** —
past 150k with no 120k warning at all — most recently during M1's wrap. Long
phases are where it bites: a Phase 7 that bundles six ADRs, a mentor pass, a map
refresh and a summary reads as "bounded enough to finish" at every sub-step, so
the orchestrator reasons forward to the ceiling instead of stopping.

## Decision
Inside a multi-step phase the orchestrator self-estimates cumulative tokens after
**each sub-step** and treats crossing 120k as the phase boundary itself — hand off
there, do not wait for the guard and do not reason forward to 150k. Recorded in
`~/.claude/CLAUDE.md`; the source is retro `2026-07-28-bosun-m1-managedapp-controller`.

## Alternatives considered
- **Fix the guard's threshold.** Rejected: the guard measures a transcript
  estimate that has been wrong in both directions, and a threshold change would
  not touch the actual mechanism — discretion applied at sub-step granularity.
- **Split Phase 7 into smaller phases.** Rejected as insufficient alone: it moves
  where the boundary falls without removing the incentive to finish "just one more"
  sub-step past it.

## Consequences
More handoffs, each cheaper and written with decisions intact rather than lost to
auto-compact. M1 forced handoffs in two of three sessions; the aim is that M2's
land deliberately. Cost: an estimate is a judgement call, so it will sometimes fire
early — the accepted trade against a third ceiling breach.
