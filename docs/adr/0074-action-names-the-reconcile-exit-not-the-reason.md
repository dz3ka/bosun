# ADR-0074: `action` names the reconcile exit, not the reason

- **Status:** Accepted · constrains [ADR-0072](0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md) · applies [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md)
- **Date:** 2026-08-05
- **Deciders:** Bogdan Dzekic

## Context
The second parameter `events.k8s.io/v1` adds is `action`, and unlike
[`related`](0073-related-stays-nil-because-involvedobject-is-the-contract-0017-pins.md) it cannot
be waved away: the API server **requires it to be non-empty**. Some value gets invented at every
one of the 20 emission sites whether or not anybody has thought about what it means.

The upstream definition is thin — "what action was taken/failed regarding the Regarding object" —
and the ecosystem's usage is inconsistent enough to be no help. The genuine risk here is not
picking the wrong vocabulary; it is picking twenty vocabularies, one per call site, each obvious
to whoever wrote that line and meaningless in aggregate.

bosun's `reason` values are already the *what*: `Created`, `Updated`, `Deleted`, `Deleting`,
`ReconcileFailed`, `ValidationFailed`, `Expired`. Whatever `action` carries has to be information
`reason` does not already have, or the field is noise with a schema.

The one axis `reason` genuinely does not capture is **which exit of `Reconcile` produced the
event**. A `Deleted` event means one thing on the teardown path — a `PreviewEnvironment` being
torn down deletes its child stack — and a materially different thing on the converge path, where
`reapOrphanedChildren` (`internal/controller/paymentstack_controller.go`) deletes a child that has
dropped out of `spec.apps` while the CR is alive and healthy. Same `reason`, opposite operator
response. That distinction is invisible in every other field of the event.

## Decision
**`action` names the reconcile exit the event was emitted from.** Three constants, defined once in
`internal/controller/managedapp_objects.go` and shared by all three reconcilers:

```go
actionConverging  = "Converging"   // the converging exit
actionTearingDown = "TearingDown"  // the deleting exit — inside !DeletionTimestamp.IsZero()
actionExpiring    = "Expiring"     // PreviewEnvironment's expired exit
```

The rule is mechanical, which is the point: **look at which branch of `Reconcile` you are in, not
at what you are about to say.** Every site under the deletion branch is `actionTearingDown`; every
site on the normal path is `actionConverging`, including the orphan reap; `PreviewEnvironment`'s
expiry branch is `actionExpiring` because expiry is a third exit and not a flavour of either.

The pairing that proves the vocabulary earns its keep is `reasonDeleted` + `actionConverging` at
the orphan reap — the one place in the tree where a deletion is *not* a teardown.

## Alternatives considered
- **`action == reason`.** The cheapest option and the most tempting: it satisfies the API server
  and adds a field with zero thought. Rejected — a field that duplicates another field is worse
  than an absent one, because a reader assumes two fields mean two things and goes looking for the
  difference.
- **One action per call site** (`"CreateDeployment"`, `"UpdateService"`, …). Rejected: twenty
  magic strings, no schema, no way to aggregate, and each one restates what `reason` plus the note
  already say. This is the failure mode the decision exists to prevent.
- **A single `"Reconcile"` everywhere.** Satisfies the API server and is at least honest. Rejected
  because it erases the reap-vs-teardown distinction — the one thing `action` was in a position to
  record, discarded to save two constants.
- **The verb bosun performed** (`"Create"`, `"Delete"`). Rejected as `reason` in the past tense;
  it collapses onto the first alternative.
- **The `ManagedApp` phase.** Rejected: the phase is already on `status`, it is a property of the
  object rather than of the event, and it drifts from what the reconcile pass actually did.

## Consequences
`action` is aggregatable. Grouping the event stream by `action` answers "is this cluster mostly
converging or mostly tearing down?" — a question nothing else in the observability stack answers,
since the metrics [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md) and the M6
dashboards export are per-CR gauges, not per-pass counters.

Every new emission site now has one more decision to get right, and the wrong answer is silent —
nothing validates that a `TearingDown` event was emitted from the deletion branch. The mitigation
is that the constants are named after the branches, so the correct value is legible from the
enclosing `if`; the envtest suite asserts the `action` on the `Created` and `Deleted` paths, which
pins the two that carry the reap-vs-teardown distinction.

The vocabulary is closed at three by design. A fourth exit would need a fourth constant, and that
is the signal to re-read this ADR rather than reach for the nearest existing value.

> **Re-open trigger:** a `Reconcile` that grows a fourth exit, or a site where the branch genuinely
> does not determine the action — a helper called from both the converge and teardown paths that
> emits its own events. Today the only such candidate, `tearDownStack`, has a single caller inside
> the deletion branch, which is why `actionTearingDown` is unambiguous there.
