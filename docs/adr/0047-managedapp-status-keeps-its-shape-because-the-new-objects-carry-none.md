# ADR-0047: `ManagedApp.status` keeps its exact shape, because the four new objects carry no status

- **Status:** Accepted · upholds [ADR-0008](0008-conditions-derived-from-rollout-state.md) and [ADR-0010](0010-no-degraded-condition-in-m1.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
M6 takes a `ManagedApp` from two owned objects to six. The obvious move is to make `status` say
something about the four new ones. But `ServiceMonitor`, `PrometheusRule`, `OpenTelemetryCollector`
and the dashboard `ConfigMap` carry **no upstream status conditions at all** — there is nothing to
aggregate, and inventing a condition from "the apply returned nil" would report the write, not the
world.

## Decision
`status` is unchanged: `observedGeneration` plus `Ready` and `Progressing`, derived from the
Deployment's rollout alone ([ADR-0008](0008-conditions-derived-from-rollout-state.md)).
`ensureOwnedObjects` keeps its `(*appsv1.Deployment, error)` signature; a failed observability apply
joins `ensureErr` and surfaces through the existing `Ready=False`/`ReconcileFailed`. Only the message
string generalised — `"failed to ensure the Deployment and Service"` became `"failed to ensure the
app's owned objects: %v"`, deliberately not an enumeration of six kinds that would go stale.

**The `errors.Join` split stays asymmetric, on purpose.** The four observability applies are joined
among themselves; the Deployment and Service keep their early returns. The line is not old-vs-new, it
is *whether this object's failure has a downstream consumer in this pass*: a missing Deployment is
`deriveConditions`' one precondition, and the Service early return guards the prune-then-apply
ordering M2's envtest pins. The four carry no status, so joining is strictly more informative there
and uniformity would be a change with a cost and no consumer.

## Alternatives considered
- **`PaymentStack`'s `map[string][]metav1.Condition` + `childConditionKey`.** Rejected: it exists to
  aggregate *child conditions*, and there are none to read.
- **A new `Degraded` condition.** Rejected: [ADR-0010](0010-no-degraded-condition-in-m1.md) deferred a
  third condition behind a named trigger, and this is not that trigger.

## Consequences
Six owned objects, two-condition status. A user asking "is my ServiceMonitor there?" asks the API
server, not the CR — which is the honest answer while nothing reads those objects back.
