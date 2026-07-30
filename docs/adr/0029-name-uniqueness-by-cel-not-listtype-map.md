# ADR-0029: Name uniqueness in a stack spec is a CEL rule, because declaration order is load-bearing

- **Status:** Accepted
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic

## Context
ADR-0024 recorded the gap and named the fix: neither list enforced name uniqueness, so two
identical `apps` entries collapse onto one child object, "cheaply closable later with a CEL
`self.all(...)` rule". Closing it exposes a choice, because Kubernetes has a purpose-built
answer for a list keyed by one field — `listType=map` with `listMapKey=name`, where the API
server rejects a duplicate key itself, with no validation expression to write or cost.

## Decision
Both lists keep the default `atomic` merge strategy and carry an `XValidation` rule instead:
`self.all(a, self.exists_one(x, x.name == a.name))` on `spec.apps`
(`PaymentStackSpec.Apps` in `api/v1alpha1/paymentstack_types.go`) and the same shape on
`spec.messaging.topics` (`PaymentStackMessaging.Topics`), each with its own message.

`listType=map` is rejected because a map list is semantically **unordered**. That is not a
formality: server-side apply merges map lists by key and may interleave entries in merge order,
so the stored list's order becomes a function of which field manager wrote what and when.

**Spec declaration order is load-bearing in this API, in exactly one place.** It decides which
not-ready child the stack's aggregate `Ready` message names first (`deriveStackConditions`, and
ADR-0027's "first offending child in spec order"), and it fixes the order of the joined error
`ensureStackChildren` returns. `atomic` preserves what the client wrote; `listType=map` cannot
promise it. The `PaymentStackApp` type comment
(`api/v1alpha1/paymentstack_types.go`) states the true distinction and stands as written:
reordering the list renames, recreates and disturbs **nothing**, because names are derived
(ADR-0024) — but the order *is* observable in that one reported name.

The evaluation cost is quadratic in list length, which is affordable only because it is bounded:
`MaxItems=10` on `apps` and `MaxItems=20` on `topics` cap the scan well inside the API server's
CEL cost budget. Those bounds were already there for other reasons; this rule now depends on
them.

## Alternatives considered
- **`listType=map` + `listMapKey=name`.** Rejected, above: it buys server-enforced uniqueness by
  giving up the one ordering guarantee the status contract reads.
- **A third CEL rule forbidding an app and a topic from sharing a name.** Rejected: "payments" is
  a valid DNS label *and* a valid Kafka topic name, so such a rule would reject a spec that is
  legal in both namespaces to spare an implementation detail. The collision it was aimed at —
  two children folding onto one entry in the observed-conditions map — is closed instead by
  widening that map's key to `childConditionKey(kind, name)`
  (`internal/controller/paymentstack_objects.go`), which is process-local and not API.

## Consequences
A duplicate name is now rejected at admission with a message naming which list it was in, and no
reconcile ever sees one — `childName`'s injectivity over distinct suffixes becomes injectivity
over the whole spec. The lists stay `atomic`, so any write to either sends the whole list;
per-entry patching by a second field manager is not possible.

**Re-open trigger:** the first consumer that must patch a single `apps` or `topics` entry without
sending the list whole — a second field manager, or a GitOps tool doing per-entry patches. At
that point order-dependence has to be paid for explicitly (an explicit priority field, or a
status message that reports every offender rather than the first) *before* the lists can become
maps, not after.
