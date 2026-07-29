# ADR-0018: The finalizer is written with a guarded metadata `Update`, a third write idiom

- **Status:** Accepted
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
The reconciler already carries two write idioms: server-side apply for **owned** objects
([ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md)) and
`Status().Update` for the CR's status ([ADR-0014](0014-status-stays-a-status-update-not-an-apply.md)).
M3a needs a third kind of write — to the CR's **own `metadata.finalizers`** — and a repo that
has just spent a milestone arguing about write idioms owes an explicit answer for why it is
adding another rather than reusing one.

## Decision
The finalizer is added by a plain `r.Update` on the CR, guarded by
`controllerutil.ContainsFinalizer`. This does **not** supersede ADR-0014: that ADR scopes SSA
to *owned* objects and says nothing about the CR's metadata.

The guard is **load-bearing, not decorative** — though for a more precise reason than the
obvious one. An unguarded `Update` does *not* automatically self-feed the `For()` watch: the
API server collapses an update that leaves the stored object byte-identical, skipping the
etcd write and returning the same resourceVersion, so no watch event fires. What the guard
actually buys is (a) one fewer write request per reconcile, through the whole admission
chain, for every `ManagedApp` in the cluster forever, and (b) immunity to the cases where
the write *does* land — a mutating webhook that rewrites some other field, or a stale cache
read that makes the submitted object differ from what is stored. Those are the ingredients a
reconcile loop actually needs, and they are exactly the ingredients this repo cannot rule
out for a CR anyone else may admission-control later.

The *removal* `Update`, by contrast, is deliberately **unguarded**: it is not gated on
`RemoveFinalizer`'s returned bool, because the deletion path runs at most once per CR and the
extra conditional would buy nothing.

## Alternatives considered
- **Apply the CR, for uniformity with owned objects.** Rejected: it would need an
  apply-configuration type this repo does not generate, plus a field-manager claim on
  `metadata.finalizers` — a field whose whole semantics are "a list several independent
  controllers append to and remove from". Field-level arbitration there is not obviously
  correct, and nothing forces the question today.
- **Write it through `Status().Update`.** Not an option: the status subresource cannot write
  `metadata.finalizers` at all.
- **Fold the finalizer write into the existing owned-object apply.** Rejected: different
  object, different manager, different failure semantics.

## Consequences
The reconciler now carries three write idioms, and the comments at each site name which is
which and why — a real readability cost, accepted deliberately for the second time in two
milestones. Creating a `ManagedApp` costs one extra reconcile pass (the finalizer `Update`
bumps the RV once); this is expected and bounded, and an unchanged-pass assertion of
`mutations == 0` exists specifically to keep the `ContainsFinalizer` guard from being
deleted as redundant.

**Re-open trigger:** a second controller placing a finalizer on `ManagedApp`. Concurrent
appenders to the same list are where the read-modify-write `Update` starts losing to a
field-managed apply, and the `Conflict` handling in
[ADR-0016](0016-single-pass-teardown-behind-a-finalizer.md) is what buys time until then.
