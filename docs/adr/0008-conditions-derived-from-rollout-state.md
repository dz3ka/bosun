# ADR-0008: `Ready` and `Progressing` are derived from rollout state, not object existence

- **Status:** Accepted · narrowed in part by [ADR-0035](0035-a-deadline-is-a-timer-not-a-watch.md)
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
PRD F4 asks the CR to report `Ready` and `Progressing`. The cheap version sets
`Ready=True` once the Deployment has been written — bosun's own bookkeeping dressed
as a claim about the workload, and a lie in the field an operator reads first.

## Decision
`deriveConditions` is a **pure function** of (observed Deployment, ensure error) →
conditions. `Ready` comes from live `AvailableReplicas` against the in-cluster
`Spec.Replicas` — never from the object existing — and from availability on **every**
non-error branch, so a lagging `ObservedGeneration` cannot flap it False and trip
`kubectl wait --for=condition=Ready` on a workload that never stopped serving.
`Progressing` takes two checks: `UpdatedReplicas < desired` **or** `Replicas >
UpdatedReplicas`. `Reconcile` never returns `RequeueAfter`.

## Alternatives considered
- **`Progressing` from `UpdatedReplicas < desired` alone.** Rejected the expensive
  way: a live kind run with a bad image tag left the CR at `Ready=True`/
  `Progressing=False` forever, and the one-check fix passed its unit test with the
  cluster still broken. `UpdatedReplicas` counts pods that *exist* with the current
  template, not pods that work, and at `replicas=1` maxSurge rounds **up** to 1 while
  maxUnavailable rounds **down** to 0, so the surge pod satisfied it within
  milliseconds. Wedge observed: `replicas=2, updatedReplicas=1, availableReplicas=1`.
  The second check — old replicas not yet retired — is what catches it; together they
  are what `kubectl rollout status` compares.
- **`RequeueAfter` to poll the rollout.** Rejected: `.Owns()` is the level trigger and
  a timer on top of it is a hot loop; returned errors let controller-runtime's rate
  limiter back off and count the failure.

## Consequences
The truth table is testable with no cluster, leaving envtest responsible only for
persistence — and envtest cannot prove it: no kube-controller-manager, so replica
counts exist only because the tests fabricate them. **A live acceptance run is a
required part of this milestone's verification, not a nicety** — it is the only thing
that caught the one-check bug. `Progressing=True` still says "unfinished", not
"stuck"; that needs `ProgressDeadlineExceeded` (ADR-0010).
