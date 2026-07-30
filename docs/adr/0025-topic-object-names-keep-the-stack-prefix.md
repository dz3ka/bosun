# ADR-0025: Topic object names keep the stack prefix; the Kafka name travels in `spec.overwriteTopicName`

- **Status:** Accepted
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic

## Context
`PaymentStackTopic.Name` was first validated `^[a-zA-Z0-9._-]+$` — the characters Kafka
allows, including uppercase and underscores. A Kubernetes object name must be a DNS-1123
subdomain, so a CRD-*valid* name like `Payments_v2` could not name the object created for it.
The framing of the fix as "keep `metadata.name` equal to the Kafka topic name" was itself
wrong: [ADR-0024](0024-flat-app-list-with-deterministic-child-names.md) prefixes *every* child,
so a Topic object is `<stack>-<topic>` and can never equal the bare Kafka name whatever the
character set. The literal has to be carried explicitly either way.

## Decision
`Name`'s pattern is narrowed to a DNS-1123 subdomain whose dashes stand alone — no `--`
anywhere (`PaymentStackTopic.Name`, `api/v1alpha1/paymentstack_types.go`, `MaxLength=200`
kept) — the Topic object keeps its `childName` prefix, and `desiredTopic`
(`internal/controller/paymentstack_objects.go`) sets `spec.overwriteTopicName` to the
literal name unconditionally, so the Kafka-side name never depends on the object name.

Excluding `--` is what makes the prefix do its job: `--` is the separator in
`<stack>--<topic>` ([ADR-0024](0024-flat-app-list-with-deterministic-child-names.md)), and a
topic name containing it would make the joint ambiguous, so two different stack-and-topic pairs
could name one object.

## Alternatives considered
- **Drop the prefix for Topics only.** Rejected, and worse than the original problem: two
  stacks in one namespace both requesting `payments` would share one `Topic` object, fight over
  owner references, and ADR-0024's teardown would delete a foreign stack's topic. The prefix is
  necessary but not sufficient, though: it separates two stacks only if the separator cannot
  occur inside either operand, which is exactly what excluding `--` from this pattern buys.
- **Sanitise the name into a legal object name.** Rejected outright: any lowercasing or
  underscore mapping collapses `Payments_v2` and `payments-v2` onto one object name, destroying
  `childName`'s injectivity. The repairs are worse — an index suffix makes list order
  load-bearing, contradicting the "reordering this list changes nothing" contract stated in
  the `PaymentStackApp` type comment (`paymentstack_types.go`), and a hash suffix is
  collision-*resistant*, not injective.

## Consequences
Narrowing costs nothing today: the DNS-subdomain set is a strict **subset** of legal Kafka
characters, so nothing accepted after the tightening is an illegal Kafka name, and every
fixture and the sample still validate — `Payments_v2` is now rejected `Invalid` by the API
server, measured. `overwriteTopicName` is **accepted by the vendored schema, not proven at
runtime**: no Redpanda operator runs in M3b, so envtest can show only that the field is stored.

**Re-open trigger:** the first real need for an uppercase or underscored topic name. The answer
then is an explicit second field — a user-supplied DNS-safe suffix beside the literal name,
with uniqueness enforced across the list — **not** a sanitiser.
