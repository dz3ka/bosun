# ADR-0009: Owned objects use `CreateOrUpdate`; server-side apply waits for M2

- **Status:** Superseded by [ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md)
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
The reconciler must write a Deployment and a Service and put them back when they
drift. Two mechanisms exist: `controllerutil.CreateOrUpdate` — read, mutate, write,
with a mutate function that must not clobber server-defaulted fields — and
server-side apply, where the operator declares a field manager and the API server
arbitrates ownership. The PRD gives SSA and its apply-configuration types to M2 as
a milestone of their own.

## Decision
M1 uses `CreateOrUpdate` with mutate functions that assign field by field, never a
wholesale spec or label assignment. Owned objects carry `app.kubernetes.io/name`
and `app.kubernetes.io/managed-by=bosun` on their own `ObjectMeta`, set key by key.
SSA stays in M2.

## Alternatives considered
- **Adopt SSA now.** Rejected: it is M2's whole subject, and pulling it forward
  collapses the milestone that teaches it.
- **Widen enforcement with a hand-rolled list of fields to blank.** Rejected: exact
  field ownership is what SSA gives us next milestone, so the list would be written
  to be deleted.

## Consequences
Drift correction is **field level**: bosun asserts the labels, `spec.replicas`, the
selector and pod-template labels, and the container's name, image and ports, so
`command`, `args`, `env`, `resources` and `volumeMounts` set by a third party
survive on the owned Deployment. The ownership *claim* in the code comments and the
README was narrowed to that asserted list rather than the enforcement widened — the
honest description until M2. Setting labels key by key leaves foreign labels from
Argo, Helm or kubectl intact, so no write-fight starts and an unchanged reconcile
still writes nothing.
