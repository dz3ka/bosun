# ADR-0037: The preview environment's stack is named `<env>--stack`, and is never adopted

- **Status:** Accepted · narrows [ADR-0024](0024-flat-app-list-with-deterministic-child-names.md) in part
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
[ADR-0024](0024-flat-app-list-with-deterministic-child-names.md) settled how bosun names the
children it owns — derive the name, never list-and-guess — and its Consequences accepted the
matching risk in as many words: bosun **adopts** a pre-existing object sitting at a derived name.
It armed a trigger for that acceptance:

> **Re-open trigger:** the first non-bosun writer … in a namespace bosun manages.

M4a introduced ArgoCD. **That writer now exists, so the trigger has fired**, and the
environment→stack edge is the first edge built after it fired. The concrete collision is not
hypothetical: a `PreviewEnvironment` named `payments` would sit in the same namespace as the
GitOps-managed `PaymentStack/payments`.

## Decision
Two halves, and both are required.

**Naming.** The child is `previewStackName(env)` = **`<env.Name>--stack`**, derived once and used
by *every* site that names it — the builder, the label value, the teardown `Get`, the not-ready
message. This is ADR-0024's own `--` rule and derive-never-list discipline, inherited unchanged
and extended from the stack→children edge to the environment→stack edge.

**Adoption refusal.** Naming buys **disjointness, not a guarantee**, so the binding half is
ownership. `ensureChildStack` reads the child at that name from the `Owns()` informer cache
*before* applying, and refuses the apply — a plain error through the existing `ensureErr` funnel,
`Ready=False` — unless `metav1.GetControllerOf(existing)` names **this** environment's UID.
Absent → create. Ours → apply, on the unchanged SSA path. Anything else → **never touched**.

That predicate is the **same function** `tearDownStack` uses, extracted as
`controlledByEnvironment` so the inbound guard and the outbound guard cannot drift. The shared
identity is the contract, not an implementation detail.

## Alternatives considered
- **The suffix alone.** Rejected: it still silently adopts-and-destroys a pre-existing
  `PaymentStack` literally named `<env>--stack`. It lowers probability; only the ownership check
  is a contract.
- **The guard alone, child keeps `env.Name`.** Rejected: it leaves the informer-lag window open
  *and* has to survive the **likely** collision above, rather than an unlucky one.
- **Create-then-Apply, to close the TOCTOU atomically.** Rejected on Server-Side Apply grounds:
  `Create` records an `Update`-type entry in `managedFields` that the next Apply must then take
  over — a real change to the apply path ([ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md),
  [ADR-0022](0022-unstructured-apply-for-kinds-without-apply-configurations.md)) that would force
  a live acceptance re-run, in order to close a window the `--stack` suffix already makes empty.

## Consequences
ADR-0024's Status line gains `narrowed in part by ADR-0037`; its body stands unchanged. The
narrowing is deliberately minimal: **only the adoption stance, and only for the
environment→stack edge.** `ManagedApp`, `Cluster` and `Topic` adoption under a `PaymentStack` is
untouched, because no non-bosun writer produces those.

The cost is a read before every apply — informer-served, so cheap — and one more name shape to
know. What it buys is that the worst outcome of a name collision is a refused reconcile with a
`Ready=False` message, rather than a GitOps-managed production stack having its spec replaced and
its `ownerReferences` rewritten to point at an object that will delete itself in an hour.

That failure mode was reproduced before the fix was accepted: reverting exactly the two
behavioural bits made two envtests fail in precisely that shape.

> **Re-open trigger:** a deliberate hand-off where bosun is *meant* to take over an object it did
> not create — a migration, or a rename that must preserve a live child.
