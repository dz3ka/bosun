# ADR-0027: `PaymentStack.status` is `observedGeneration` plus two-state conditions, and nothing else

- **Status:** Accepted
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic

## Context
A stack aggregates over children of three kinds, two of which are **permanently statusless**
under this milestone's acceptance — no CloudNativePG or Redpanda operator runs, so their
objects will never carry a condition. That raises two questions at once: how many states does
the aggregate `Ready` have, and does the status publish how many children are ready.

## Decision
`Ready` is two-state (`True`/`False`), matching `ManagedApp`, and **a child with no `Ready`
condition counts as not ready**. `Progressing` is `True` whenever `Ready != True` and there is
no ensure error, and the `Ready` message names the **first offending child in spec order**
under `reasonChildNotReady` (`deriveStackConditions`, `internal/controller/paymentstack_objects.go`).

`PaymentStackStatus` stays `observedGeneration` + `conditions`: no `appCount`/`readyApps`/
`desiredApps`, no `Apps` printer column, and no counts in the condition message either.

## Alternatives considered
- **Tri-state `Ready`, with `Unknown` for a statusless child.** Rejected on adjudication:
  `Ready=False` is the *true* claim — we are not ignorant of that `Cluster`, we know no operator
  has ever acted on it, so no Postgres exists and the stack is not ready. `Unknown` would assert
  an uncertainty we do not have, and `kubectl wait --for=condition=Ready` treats `Unknown` and
  `False` identically, so the third value buys no consumer anything while committing the API to
  it forever. [ADR-0008](0008-conditions-derived-from-rollout-state.md) forbids inferring
  `Ready=True` from existence; it does not require a third value.
- **An `Apps` printer column over `.spec.apps[*].name`.** Rejected with evidence: the API
  server's table converter takes only `results[0][0]` of a column's JSONPath, so it would print
  one app's name for a multi-app stack — a column that lies — and client-go's JSONPath has no
  `length()`, so a count is not expressible over the spec at all.
- **A status count field to restore that column.** Declined. `ManagedAppStatus` is already
  exactly `observedGeneration` + `conditions` even though its controller reads three replica
  counts and publishes none — an on-point precedent. Deployment's `READY 2/3` is not analogous:
  those counts drive the controller's own decisions and feed `kubectl rollout status` and HPAs,
  whereas this field's only consumer would be the column displaying it. And under
  [ADR-0026](0026-two-phase-ordered-teardown-for-paymentstack.md)/[ADR-0019](0019-no-condition-and-no-status-write-while-terminating.md)
  no status is written while terminating, so the count would freeze at `3/3` for the whole
  teardown — publishing a snapshot false by the time it is read.
- **The counts in the `Ready` message instead.** Rejected: one string, one function, and naming
  the offender beats a count for the only thing a reader does with that line — find which child
  is holding the stack back.

## Consequences
`kubectl get paymentstack` shows `READY` and `AGE`; anything wanting the number lists the
children. **Re-open trigger:** the first consumer that must read the count *without* listing
them — a `kubectl wait --for=jsonpath=`, a second controller, a dashboard, or a `scale`
subresource — at which point `readyApps`/`desiredApps` (`int32`, `+optional`) and the column
land together in one change. The "no Apps column yet" comment on `PaymentStack`'s printer
columns (`api/v1alpha1/paymentstack_types.go`) already names that trigger and stands as
written.
