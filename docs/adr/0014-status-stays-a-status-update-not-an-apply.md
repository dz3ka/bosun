# ADR-0014: `ManagedApp.status` stays a `Status().Update`, not an apply

- **Status:** Accepted
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
M2 converted every write to an **owned** object (the Deployment and the Service) to
server-side apply under a dedicated field manager — see
[ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md). That
raised the obvious follow-on question: should the reconciler's write to its *own*
CR's status subresource convert too? Consistency argues yes. Nothing else does.

## Decision
`ManagedApp.status` continues to be written with `Status().Update`. The SSA
conversion is scoped to owned objects only.

## Alternatives considered
- **Apply the status too, for uniformity.** Rejected: SSA's value is *ownership
  arbitration between competing managers*, and `ManagedApp.status` has exactly one
  writer — this reconciler. Field-level arbitration against nobody buys nothing,
  while costing an apply-configuration type, a second field-manager code path, and
  a `managedFields` entry on every CR.
- **Apply the status to silence the transient conflict noise.** Rejected on the
  facts: the `the object has been modified` errors observed live occur on the
  status subresource, self-heal via the rate-limited requeue, and end in zero
  terminal errors. They are pre-existing M1 behaviour, verified byte-identical
  across this diff. Converting the write to an apply would not remove them — an
  apply against a stale resourceVersion conflicts the same way — so this would be
  a change justified by a symptom it does not fix.

## Consequences
The reconciler carries two write idioms, which is a real cost in readability, and
the code comments say plainly which is which and why. The transient status
conflicts remain and are recorded as pre-existing debt for a later milestone rather
than absorbed into M2's scope.

**Revisit trigger, named so this is not re-litigated from taste:** convert the
status write to an apply when a **second writer of `ManagedApp.status` exists** —
another controller, a webhook, or an operator-managed field owned elsewhere. Until
then there is nothing to arbitrate.
