# ADR-0055: An owned object is pre-read only if the controller already `Owns()` it

- **Status:** Accepted · scopes [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md)'s create-side counterpart · extends [ADR-0022](0022-unstructured-apply-for-kinds-without-apply-configurations.md) · its unwatched consequence is pinned as conformance by [ADR-0060](0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
`recordOwnedObjectChange` narrates a write by comparing the resourceVersion before an apply with the
one after, so every narrated object needs a pre-read. Extending that to M6's four new objects looked
free. It is not. **A manager-backed client reads through an informer cache populated only for watched
types.** For an unstructured object the client falls straight through to a **live API GET** —
controller-runtime builds the manager's client with `CacheOptions{Unstructured: false}`
(`cluster.go:208`, and already recorded in
[ADR-0028](0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md)) — so three
unstructured pre-reads are three live GETs per reconcile of every `ManagedApp`, forever. Worse, the
typed dashboard `ConfigMap` pre-read would lazily **start a cluster-wide ConfigMap informer**,
LIST/WATCHing and holding decoded every ConfigMap in the cluster to answer a question about one,
because nothing `Owns()` that kind.

## Decision
Pre-read only a kind `SetupWithManager` already `Owns()`. `cachedResourceVersion` keeps exactly its
two original call sites — Deployment and Service — and its name is true again; the invariant is
stated in its doc comment. The four new applies pre-read nothing, following
`paymentstack_controller.go`'s `applyChild`, which applies unstructured children with no pre-read and
no `Created` event.

**The consequence a reader will find surprising:** the `ServiceMonitor`, `PrometheusRule`,
`OpenTelemetryCollector` and dashboard `ConfigMap` are **silent on create and narrated on delete** —
a DELETE reports whether it removed something without being asked twice. A creating pass emits **2**
`Created` events against **6** applies, and teardown emits **6** `Deleted`. Asymmetric on purpose.

## Alternatives considered
- **`CacheOptions{Unstructured: true}`.** Rejected: an informer per CRD kind including kinds the
  cluster does not serve, which stops the manager booting on a bare cluster, and it would silently
  change `PaymentStack`'s reads too.
- **An explicit `mgr.GetAPIReader()` pre-read.** Rejected: the same three live GETs, buying only an
  honestly-named helper. **This option is now closed, not merely unchosen** — the codebase map's
  Hotspot 5 named it as a candidate double-narration fix and it must not be re-derived.
- **`Owns(&corev1.ConfigMap{})`.** Rejected, and it is *not* a scoping fix: the same cluster-wide
  watch **plus** reconcile triggering, bought for drift correction on a dashboard no status consumer
  reads.
- **A label-selected `ByObject` cache.** Works, and rejected: a manager-global read restriction
  invisible at every call site, and unreachable by an envtest suite that drives the reconciler with
  an uncached client — a production-only behaviour no test could pin.
- **Inferring "created" from `creationTimestamp`.** Rejected: one-second granularity plus the known
  double-reconcile makes it false-positive.
- **Narrating unconditionally, before-value or not.** Rejected on
  `recordOwnedObjectChange`'s standing reasoning: a `Created` event on every pass is not noise, it is
  a false statement about the cluster kept in `kubectl describe`.

## Consequences
Six owned objects cost zero added API round trips per reconcile.
`TestReconcileDoesNotPreReadUnwatchedObjects` pins it, and the envtest suite asserts the created kinds
are exactly `{Deployment, Service}`, so reintroducing a pre-read fails loudly. The cost is that four
of six objects announce their creation to nobody; `Deleted` events and the objects are the record.

The other cost was named later, by the suite that had to assert against it. Nothing watches those
**four** — the `ServiceMonitor`, `PrometheusRule`, `OpenTelemetryCollector` and dashboard `ConfigMap`
— and this operator has **no periodic resync**, so a deleted one stays deleted *indefinitely*, until
an unrelated event reconciles its parent. That is narrower than PRD F11's "owned resources converge
within 2 minutes", and the discrepancy is resolved in this ADR's favour: the decision stands and the
gap is documented rather than closed. `internal/chaos`'s scenarios **S6a–d** encode it as four
positive conformance cases — all deleted at once and asserted still absent through a shared quiet
window, then asserted restored once the parent is touched
([ADR-0060](0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md)). A future watch would fail
the first half, which is the intended alarm.

> **Amended by [ADR-0066](0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md):**
> this paragraph originally read *six*, counting the CNPG `Cluster` and the Redpanda `Topic`.
> `PaymentStack` now `Owns()` both where the cluster serves the kind, so they are watched and have
> moved to a positive scenario. The Decision above is untouched.
