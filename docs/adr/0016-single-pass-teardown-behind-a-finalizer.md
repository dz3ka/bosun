# ADR-0016: Teardown is a single pass, gated by a finalizer

- **Status:** Accepted · Superseded for `PaymentStack` by [ADR-0026](0026-two-phase-ordered-teardown-for-paymentstack.md) (the re-open trigger below fired); unchanged for `ManagedApp`
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
Owner references already garbage-collect the owned Deployment and Service, so M3a is
**not a correctness fix**. What was missing is *observability* and a *seam*: nothing in
bosun records that a teardown happened, and M3b (`PaymentStack`) will need an ordered
cleanup hook that GC cannot provide. A finalizer is the only mechanism that lets the
controller act before the CR disappears — which immediately raises how many reconcile
passes teardown should take.

## Decision
`ManagedApp` carries the kind-qualified finalizer `platform.bosun.dev/managedapp-teardown`.
On a CR with a `deletionTimestamp`, one `Reconcile` pass deletes both owned objects
(`NotFound` counts as success) and then removes the finalizer. There is no second pass and
no `RequeueAfter`. **NotFound-tolerance on every write in that path is the load-bearing
property** — the removal `Update`'s outcomes are decided as follows:

| Outcome | Verdict | Why |
|---|---|---|
| `nil` | success | finalizer stored off; the CR drops if it was the last one |
| `NotFound` | success, silent | the API server drops a deleting object only once its **last** finalizer is off, so a NotFound proves bosun's is already gone — and this pass's deletes already returned success-or-NotFound, so nothing is owed |
| `Conflict` | real error, returned | a 409 compares resourceVersions against a *stored* object, so the CR still exists. The next pass re-Gets and converges three ways (idempotent re-run on a fresh RV; `RemoveFinalizer` no-ops under a foreign finalizer; or `client.IgnoreNotFound`). Non-wedging. |
| `Invalid` (422) | unreachable | we only shorten the list; a concurrent foreign change is caught as `Conflict` by the RV first |
| `Forbidden`, throttling, timeouts, transport | real errors, returned | the rate limiter retries; the finalizer stays on |

Optimistic concurrency is also what makes the `NotFound` swallow **safe against name reuse**:
a CR deleted and recreated under the same name has a fresh RV and UID, so a stale-RV update
is a `Conflict`, never a silent finalizer strip on the new object.

## Alternatives considered
- **Two-pass "delete, then wait until the children are gone".** Rejected: neither owned kind
  carries its own finalizer and bosun never requests foreground propagation, so an accepted
  `DELETE` means the object is already out of etcd — there is no interval to wait through.
  Worse, with no `RequeueAfter` only a child Delete watch event could wake pass 2, so a
  **missed event wedges the CR with a held finalizer forever**: a new failure mode bought to
  solve a wait that does not exist.
- **No finalizer at all, relying on GC.** Rejected: fails the blocking and observability
  requirements and leaves teardown untestable in envtest.
- **A UID precondition on the child deletes.** Rejected as unnecessary complexity inside a
  sub-second window; the consequence is recorded below.

## Consequences
Deleting a `ManagedApp` now blocks on bosun. Live proof: `kubectl delete` returned in 0.146s
with both children and the CR gone; killing the manager mid-delete left the CR `Terminating`
with the finalizer held, and a restart cleared it in 269ms of reconcile.

- **Stuck-finalizer escape hatch**, if teardown errors persistently:
  `kubectl patch managedapp <name> --type=merge -p '{"metadata":{"finalizers":[]}}'`.
- **Rollback is not a clean revert.** Reverting this code leaves live CRs carrying a
  finalizer no controller removes; rollback = revert **plus** that patch for every
  outstanding CR.
- No ordering is claimed between Deployment and Service (a Service selects Pods by label —
  there is no reference relationship), and no UID precondition guards the deletes, so a
  same-named Deployment recreated inside the teardown window would be deleted.
- A CR deleted before its first reconcile never receives a finalizer and falls back to GC.
- `BlockOwnerDeletion` on the owner references is orthogonal — it constrains foreground
  propagation, which bosun never requests.
- One extra reconcile per CR creation (the finalizer `Update`) is expected and bounded.
- In-cluster this path will need `delete` on deployments/services and `update` on
  managedapps; ADR-0006 (no RBAC markers while running out-of-cluster) is unchanged.

**Re-open trigger:** the first owned kind that carries its own finalizer or does not delete
instantly — a PVC, a `type: LoadBalancer` Service, or M3b's CloudNativePG cluster. Any of
those makes the "no interval to wait through" premise false and forces the two-pass design.
