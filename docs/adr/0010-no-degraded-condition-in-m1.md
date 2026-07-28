# ADR-0010: No `Degraded` condition in M1, deferred behind a named trigger

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
PRD F4 names three conditions: `Ready`, `Progressing`, `Degraded`. M1 ships the
first two. `Degraded` is a statement about the **workload** — the rollout is not
merely slow, it is stuck or broken — which is a different fact from a *controller*
failure. The controller failure is already reported: a write that does not land
sets `Ready=False` with reason `ReconcileFailed`, plus a Warning event.

## Decision
M1 ships `Ready` and `Progressing` only. The trigger for `Degraded` is stated
precisely: M1 has no signal distinguishing a stuck rollout from a slow one — that
needs the Deployment's own `ProgressDeadlineExceeded` condition, which nothing here
reads. Add `Degraded` when a failure must stay visible **while `Ready` is True**: a
rollback-worthy CrashLoop behind a healthy old ReplicaSet.

## Alternatives considered
- **Ship `Degraded` from what M1 already knows.** Rejected: with only replica
  counts it could be raised on guesswork, or on facts `Ready=False` already carries
  — a third condition restating the second.
- **Reuse `Degraded` for controller errors.** Rejected: it renames
  `Ready=False`/`ReconcileFailed` and puts bosun's own health in a field readers
  will take as the app's.

## Consequences
An operator reading the CR sees availability and rollout progress, and must look at
the Deployment for *why* a rollout is not finishing. That gap is real: the M1
acceptance run demonstrated exactly this shape of failure — a bad image tag wedged
behind a serving pod (ADR-0008) — which is why the trigger above is concrete rather
than hypothetical. Wiring `ProgressDeadlineExceeded` through is the follow-up.
