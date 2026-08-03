# ADR-0048: A kind the cluster does not serve is success, on the apply and on the delete alike

- **Status:** Accepted · follows [ADR-0026](0026-two-phase-ordered-teardown-for-paymentstack.md)'s precedent
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
Bosun installs neither prometheus-operator nor the OpenTelemetry Operator. `make dev-install` and
`hack/preview-e2e.sh` install bosun's three CRDs and nothing else
([ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)). On such a cluster
every apply and delete of the three CRD-backed observability kinds returns a `*meta.NoKindMatchError`
— which is not an `APIStatus`, so `apierrors.IsNotFound` says nothing about it. Untreated, every
`ManagedApp` would flip `Ready=False`, and worse, **wedge in `Terminating` for ever**: `tearDown`
returns the error and keeps the finalizer, cascading into every `PaymentStack` and
`PreviewEnvironment` waiting on it.

## Decision
`meta.IsNoMatchError` is success. On the apply it is a branch inside `applyUnstructured`, so it
covers exactly the three CRD-backed kinds; the dashboard `ConfigMap` is core `v1`, always matches,
and gets **no** tolerance branch — a NoMatch there would be a fact about the cluster nobody should
swallow. On the delete the branch sits in the shared `deleteOwned` helper beside
`apierrors.IsNotFound`, so it covers all six deletes; that is wider than the design specified and is
harmless — a kind the API server does not serve cannot be holding an object, whatever the kind.

**The tolerated apply logs at `Info` on every pass, not once.** The line is bounded, not unbounded:
the branch returns `nil`, so no error requeue follows — the pass converges and the loop goes quiet
until the next watch event. `Info` is also the right level: a cluster deliberately without
prometheus-operator is in its permanent expected configuration, not degraded, and a warning that is
normal on every acceptance run trains operators to ignore warnings. The only once-per-process
alternative is an in-memory map, which `recordOwnedObjectChange` already refused — it leaks on CR
deletion and resets on leader handover.

## Alternatives considered
- **Let the error propagate.** Rejected: the `Terminating` wedge above, on the repo's own default
  cluster.
- **Pre-check the RESTMapper.** Rejected: a second failure mode (a stale mapper) bought to avoid
  reading an error the apply already returns.

## Consequences
A `ManagedApp` on a bare kind cluster reaches `Ready=True` with three of its six objects skipped.
`hack/preview-e2e.sh` runs its first two scenarios before installing the CRDs, so that path is
proven live rather than asserted.
