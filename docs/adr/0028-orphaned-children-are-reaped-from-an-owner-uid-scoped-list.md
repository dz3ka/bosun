# ADR-0028: Orphaned children are reaped from an owner-UID-scoped list, and only `ManagedApp`s

- **Status:** Accepted
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic
- **Amends in part:** [ADR-0024](0024-flat-app-list-with-deterministic-child-names.md)
- **Narrows in part:** [ADR-0026](0026-two-phase-ordered-teardown-for-paymentstack.md)

## Context
ADR-0024 made every child findable by recomputing its name, so the reconciler would never
list-and-guess which objects are its own. That holds for every child the spec still declares —
and it left the converge loop add-only. Shrink `spec.apps`, and the `ManagedApp` that entry
created keeps serving while the stack reports `Ready=True` over the children it still names.
Owner-reference GC is no backstop: it cascades from a *deleted* owner, and this owner is alive.
Reaping asks a question no derived name can answer — what exists that nothing asked for? The
complement of a name-derived set is not itself name-derivable.

## Decision
`reapOrphanedChildren` (`internal/controller/paymentstack_controller.go`) diffs an
owner-scoped list against the name-derived desired set and deletes the complement. It runs as
`ensureStackChildren`'s **last** step, so every child the spec still declares exists
before any child it dropped is removed; a renamed app has no window with neither workload.

Identity is the **controller owner reference's UID** — `metav1.GetControllerOf(child).UID ==
stack.UID` (`listOwnedManagedApps`). Never a label, never a name shape. The *controller*
reference specifically: a child with several owners has exactly one controller, and reaping
something bosun merely co-owns is deleting another operator's object. ADR-0024 is amended **in
part**, not violated: identification of desired children stays name-derived, and listing is
confined to discovering the **undesired** set.

**Only `ManagedApp`s are reaped, deliberately.** The bug being fixed is "an unrequested workload
still serves", which is `ManagedApp`-only. A stale Topic under this milestone is inert etcd
data: no Redpanda operator reconciles it, no broker topic exists, it carries no finalizer, and
its delete cannot block. The cost, stated exactly: between a spec shrink and the stack's
deletion, `kubectl get topics` shows an object no stack declares. That is operator
**legibility**, not correctness, and it narrowly falsifies ADR-0024's "each named after the
thing that asked for it". **Re-open trigger: the first live Redpanda operator run** — already
carried by ADR-0024 and ADR-0026, so this adds no new trigger to track.

The narrow scope also pays: `SetupWithManager` already runs an `Owns(&ManagedApp{})` informer, so
this List is served from that cache at zero added API round trips, where an unstructured List of
Topics would be a live, unwatched read on *every* converge pass — `cmd/main.go`'s
`ctrl.NewManager` call passes no client cache options, leaving `Unstructured` false.

ADR-0026 is **narrowed in part**: its "two blocks derived entirely from a live list" now describes
phase 1 alone, since phase 2 recomputes Topic and `Cluster` names from the spec, as
`tearDownOrdered`'s own comment says. It was inaccurate for phase 1 as well when written — phase 1
iterated derived names then too, and the list arrived only with this reap, so the claim held for
neither phase on the day it was recorded. Listing is also no longer a teardown-only mechanism,
which is the framing this ADR changes.

## Alternatives considered
- **A `status.childNames` inventory to diff against.** Rejected twice over: ADR-0027 fixes the
  status at `observedGeneration` plus two-state conditions — no counts, no inventories — and
  ADR-0019 forbids a status write while terminating, so teardown could only ever read a copy
  that froze before the last shrink.
- **A `platform.bosun.dev/stack=<name>` label plus a server-side selector.** Rejected on
  arithmetic: a label *value* stops at 63 characters where an object name runs to 253, so it
  fails on exactly the long-named stacks it would be added for. Selecting on the existing
  `app.kubernetes.io/managed-by` fails differently — bosun re-adds that label only on children
  it still desires, so a foreign manager that stripped it would hide an orphan for ever.

## Consequences
An orphan whose DELETE was accepted this pass is still `Terminating`, and the stack stops
counting it, so `Ready=True` is reachable for a sub-second window while it drains. Precedent
rather than a new concession: ADR-0026 already states phase 1's `Deleted` event fires when the
DELETE is *accepted*, not when the child is gone. The reap's error is joined into the one
`ensureStackChildren` returns, so a reap bosun cannot finish reaches the status as `Ready=False`
and the workqueue as a retry instead of being logged and forgotten.
