# ADR-0013: Owned objects are server-side applied, with an exclusive Service port claim

- **Status:** Accepted · scoped in part by [ADR-0022](0022-unstructured-apply-for-kinds-without-apply-configurations.md)
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic
- **Supersedes:** [ADR-0009](0009-createorupdate-now-server-side-apply-in-m2.md)

## Context
M1 wrote the owned Deployment and Service with `controllerutil.CreateOrUpdate`,
which reads, mutates and writes a whole object and therefore cannot express *which*
fields the operator claims. ADR-0009 accepted that as honest-for-now and named M2
as the milestone that replaces it. Server-side apply moves ownership arbitration
into the API server: the operator sends only what it claims, under a named field
manager, and `managedFields` records the claim per field.

## Decision
Both owned objects are written with `r.Apply` using **typed apply-configuration
types**, under the field manager **`bosun-managedapp-controller`**, always with
`ForceOwnership`. The name is spelled in full because `managedFields` entries are
cluster-global and the name is effectively immutable — renaming it strands every
entry already recorded. Forcing is unconditional: reverting a competing edit to a
claimed field is the drift correction this operator exists to perform.

The claim is exactly: on both objects `metadata.name`/`namespace`, the two
`app.kubernetes.io/*` labels and one controller owner reference; on the Deployment
`spec.replicas`, the selector and pod-template labels, and one container named
`app` (its `name`, `image`, and one `containerPort`/`protocol`); on the Service
`spec.selector` and one `spec.ports` entry (`port`, `targetPort`, `protocol`).
Nothing else — no `strategy`, `resources`, `restartPolicy`, `spec.type`, `clusterIP`.

**`spec.ports` is claimed exclusively, and apply alone cannot do it.** It is a
list-map keyed on `{port, protocol}`, so when another manager changes the port
*number* bosun's key ceases to exist and the next apply *adds its port back beside*
the edited one — a two-port Service, which requires a `name` on every port, so
every subsequent reconcile fails forever with `spec.ports[0].name: Required value`.
`ForceOwnership` does not rescue this: force is scoped to fields it **conflicts**
on, and an apply replaying the live list verbatim modifies nothing. So immediately
before the apply, and only when the live list is not a single entry carrying
bosun's `{port, protocol}`, the reconciler issues a strategic-merge patch carrying
`$patch: replace`. Bosun's port is deliberately unnamed, which makes the claim
self-enforcing at the source.

## Alternatives considered
- **Unstructured/`map[string]any` apply bodies.** Rejected: typed apply
  configurations make every field a pointer, so "unset" and "set to zero" are
  distinguishable and the request says exactly what is claimed.
- **Conflict-aware forcing (force only on detected conflict).** Rejected: two round
  trips and a state machine to reach the same end state forcing reaches in one.
- **A second field manager for the prune.** Rejected: a second cluster-global,
  effectively immutable identity is a worse permanent cost than the cosmetic
  artifact below.
- **Naming bosun's port.** Rejected: a name buys no validity under an exclusive
  claim and forfeits the source-level rejection of a foreign second port.
- **Leaving port drift to duplicate (M1 behaviour).** Rejected: it wedges the
  Service permanently, which was verified live, not reasoned about.

## Consequences
A mesh-injected sidecar now survives, where M1's setters truncated the container
slice; pod-template labels merge key by key, so foreign labels survive. No apply
can say "and no other containers" about a built-in list-map, so that narrowing is
accepted rather than worked around. Bosun still fights an HPA over `spec.replicas`.

**Co-ownership of the port key is permanent, and the reason is load-bearing.**
structured-merge-diff keys managers by name **and operation**, so bosun's own
`Update` entry from the prune is a *foreign* manager to bosun's own apply. Because
the prune already made the list correct, the apply's `Modified ∪ Added` is empty →
no conflict → force takes nothing → the `Update` entry survives alongside the
`Apply` one, both owning the same key, permanently. Empty entries *are* GC'd (a
foreign `kubectl patch` entry vanished once the prune took its only fields). This
was confirmed in envtest and on a live kind cluster. It genuinely introduces a
failure mode — a stale key in bosun's own `Update` entry could be resurrected on a
bare port change — and it is masked **completely** because `s.update` subtracts
`compare.Removed` from every manager's set on every Update and every Apply, so a
key that leaves the object leaves all managed sets with it. The masking depends on
the prune firing whenever the live key differs from desired. **If that condition is
ever narrowed, this failure mode reopens.**

Two documented non-claims, deferred to M3: a `name` added to bosun's port by
another manager never triggers the prune and is therefore permanent (which disarms
the self-enforcing unnamed claim from that moment), and a prune against a
`type: NodePort` Service reallocates the node port. Re-open when bosun claims
`Service.type` or starts naming its port.
