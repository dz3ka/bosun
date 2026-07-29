# ADR-0015: A deliberately deferred map refresh warns in the map itself, not in every brief

- **Status:** Accepted
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
Bosun is built through the `/ship` agent pipeline, so the pipeline's own failure
modes cost this repo real time. Phase 1 already treats a dirty tree as a staleness
signal, but M2 shipped over six sessions with the whole milestone sitting
uncommitted: the stamp stayed `0b6c81d`==HEAD while the code moved underneath it.
Each session disclosed the deviation, deferred the full refresh as too expensive
against a tree that would re-stale immediately, and compensated by hand-writing a
"the map is stale here" warning into every sub-agent brief. The control held — no
sub-agent was actually misrouted — but it was re-authored per session with no
backstop if one brief ever omitted it, and the session-6 refresh found the map
**actively wrong in 7 places** (deleted symbols listed as key symbols, the write
path still described as `CreateOrUpdate`, a nonexistent import claim, stale line
numbers throughout).

## Decision
When a full refresh is deliberately deferred, the warning goes **once into the
artifact**: before briefing any further sub-agent, `Edit` a
`> **STALE:** <date> — <dirty paths>` blockquote directly under the map's
`<!-- map-commit -->` header. Sub-agent briefs stop carrying a hand-authored
warning. The `cartographer` treats that blockquote as a stamp-invalidating signal
(never short-circuits on "map current" while it is present) and clears it on a
successful refresh. Recorded in `/ship` Phase 1 step 3 and the cartographer's
refresh algorithm; the source is retro `2026-07-29-bosun-m2-server-side-apply`.

## Alternatives considered
- **Forbid deferring the refresh.** Rejected: on a fast-moving uncommitted tree a
  full refresh re-stales within the same session, so the ban would be ignored or
  would burn a sub-agent per session for a map nobody could trust anyway.
- **Keep the per-brief warning, add a checklist item.** Rejected: it preserves the
  per-session authoring tax and still fails silently the first time a brief omits
  it — the warning lives nowhere durable.

## Consequences
Every reader of the map — including a resuming session and any sub-agent that
opens it directly — sees the staleness without depending on the orchestrator
remembering to say so, and the handoff carries the deferral forward. Cost: one
more artifact edit at defer time, and a banner that goes wrong if a refresh
clears it while leaving some flagged area untouched — which is why the
cartographer narrows rather than deletes it in that case.
