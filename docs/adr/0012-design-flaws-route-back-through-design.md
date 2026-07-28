# ADR-0012: A design-traced review finding goes back through design, never a hand-authored fix

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
M1's live acceptance run found that a bad image tag left a ManagedApp at
`Ready=True`/`Progressing=False` forever. The fault was in a *design* assumption —
how rollout progress is derived — not in an implementation slip. The orchestrator
authored the replacement contract itself, in-thread, because the fix looked small:
`UpdatedReplicas < desired`. It passed its own unit test and was still wrong on a
live cluster, because `UpdatedReplicas` counts pods that merely exist with the
current template, and at `replicas=1` maxSurge rounds up while maxUnavailable
rounds down. The real fix needs both checks (ADR-0008). Cost: a full implement
round, a live re-run, and a second reviewer finding.

## Decision
A verify or review finding that traces to a design decision rather than an
implementation bug goes back through the pipeline's design phase with the finding
attached. The orchestrator does not author the replacement contract itself, however
small and contained the fix looks. Recorded in `~/.claude/CLAUDE.md`; the source is
retro `2026-07-28-bosun-m1-managedapp-controller`.

## Alternatives considered
- **Allow a hand-authored fix when a test covers it.** Rejected by this exact
  incident: the hand-authored fix *had* a passing test. The test encoded the same
  wrong assumption, so it confirmed rather than challenged it.
- **Require a full re-run of design for every finding.** Rejected as too blunt —
  implementation bugs are correctly fixed in place; the trigger is specifically a
  finding that invalidates a design assumption.

## Consequences
A slower path for the findings most likely to be wrong twice, and an independent
implementer and verifier checking the assumption that already broke once. Cost: a
round trip on fixes that would sometimes have been fine. The classification itself
is a judgement call — "is this design or implementation?" — and misclassifying
downward reintroduces the failure.
