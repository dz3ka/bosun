# ADR-0026: `PaymentStack` teardown is two-phase and ordered, superseding ADR-0016 for this kind only

- **Status:** Accepted · narrowed in part by [ADR-0028](0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md)
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic
- **Supersedes:** [ADR-0016](0016-single-pass-teardown-behind-a-finalizer.md), **for `PaymentStack` only**

## Context
ADR-0016 chose single-pass teardown because no owned kind carried a finalizer, and named the
re-open trigger: *the first owned kind whose deletion is not instantaneous*. That trigger fires
on bosun's own kind, before CloudNativePG is considered at all — a stack's children are
`ManagedApp`s, and M3a puts `platform.bosun.dev/managedapp-teardown` on every one of them
(`managedAppFinalizer` in `internal/controller/managedapp_controller.go`, added
unconditionally by that controller's `ensureFinalizer`).

## Decision
`tearDownOrdered` (`internal/controller/paymentstack_controller.go`) runs two blocks
derived **entirely from a live list** — no phase enum, no stored state, no status field.
Phase 1 deletes each child `ManagedApp` (only when its `DeletionTimestamp` is zero, so the
DELETE and its `Deleted` event happen once) and, if any is still live, returns with
the finalizer held. Phase 2 runs only once none is left: Topics in spec order, then the CNPG
`Cluster`, then the finalizer comes off in that same pass. `ManagedApp`'s own single-pass
teardown is **unchanged**; ADR-0016 stands for that kind.

[ADR-0019](0019-no-condition-and-no-status-write-while-terminating.md)'s re-open trigger fired
too, was evaluated, and **the answer stayed no**: still no status write and no `Terminating`
condition. The `deletionTimestamp`, the shrinking child set and the `Deleted` events already
say it, and a status write on a multi-pass teardown races the finalizer removal on every pass.

[ADR-0008](0008-conditions-derived-from-rollout-state.md) also holds unbroken — **the repo
still has no `RequeueAfter` anywhere**. Phase 1's wait is woken by the `Owns(&ManagedApp{})`
Delete event, and phase 2 needs no wake-up because nothing gives a Topic or a `Cluster` a
finalizer here, so their DELETE is out of etcd on return. There is no interval left to time.

## Alternatives considered
- **Single-pass, as ADR-0016.** Rejected as *harmful*, not untidy: the parent's finalizer would
  come off while children are still `Terminating`, so `kubectl delete paymentstack` returning
  would be a lie — the exact thing 0016 exists to prevent. Worse, re-creating the stack under
  the same name then applies children whose predecessors are still `Terminating`, which the API
  server will not resurrect, so the new stack wedges with a `Ready` that never flips. Owner-ref
  GC does not save it: the owner is already gone, so GC has nothing to cascade from.
- **A phase enum or a `status.phase` field.** Rejected: stored state about a fact the cluster
  can be asked for, which then has to be reconciled against reality — and unwritable anyway
  under ADR-0019.

## Consequences
The harm above is reproduced, not argued: with the `living > 0` early return removed, the
manager-running envtest fails with the CNPG `Cluster` gone while a child `ManagedApp` is still
terminating. Teardown always takes ≥2 passes even when no child has a finalizer, because a
child observed live at the top of a pass counts as living; that costs one pass and buys no
re-read. The phase-1 `Deleted` event fires when the DELETE is *accepted*, not when the child is
gone — the same claim `ManagedApp`'s teardown makes, merely visible here.

**Re-open trigger for phase 2's single-pass shape:** the first live CNPG operator run. It gives
the `Cluster` a finalizer, which turns phase 2 into a third wait.
