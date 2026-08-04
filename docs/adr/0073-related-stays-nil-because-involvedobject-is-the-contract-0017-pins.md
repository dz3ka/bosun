# ADR-0073: `related` stays nil, because `involvedObject` is the contract 0017 pins

- **Status:** Accepted · constrains [ADR-0072](0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md) · applies [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md)
- **Date:** 2026-08-05
- **Deciders:** Bogdan Dzekic

## Context
`events.EventRecorder.Eventf` takes **two** object parameters where `record.EventRecorder.Eventf`
took one:

```go
Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any)
```

`regarding` becomes the event's `regarding` reference — the field a core/v1 reader sees as
`involvedObject`. `related` is optional and becomes `related`, intended for the *secondary* object
an event is about: the Pod a scheduling event names, the Endpoint a Service event touched.

Every one of bosun's 20 emission sites has an obvious candidate. `ManagedApp`'s converge events
are about a `Deployment`, a `Service`, a `ConfigMap`; `PaymentStack`'s are about the child
`ManagedApp`s; `PreviewEnvironment`'s are about the child stack. The parameter exists, the data is
in hand at every call site, and filling it in is a one-token change per site.

That is precisely why it needs a decision rather than a reflex.
[ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md) does not merely say "emit
events" — it pins the *stream* as an observable contract: which object each event hangs off, which
`reason` it carries, and which paths emit at all. `kubectl describe managedapp foo` shows the
events whose `involvedObject` is that `ManagedApp`, and that is the interface an operator uses.

## Decision
**`related` is `nil` at all 20 sites.** Every event's `regarding` is the custom resource being
reconciled, exactly as before the migration, and no event gains a second object reference.

The reasoning is not that `related` is useless — it is that populating it **adds a field to a
stream 0017 pins**, and a contract is not widened as a side effect of a lint fix. The migration's
job was to keep the observable stream identical while changing the API underneath it; the three
deltas it could not avoid are enumerated in
[ADR-0072](0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md).
A fourth, chosen freely, would be a different decision wearing the migration's clothes.

The house shape is therefore fixed and uniform:

```go
r.Recorder.Eventf(obj, nil, corev1.EventTypeNormal, reason, action, note, args...)
```

## Alternatives considered
- **Pass the child object at the sites that have one.** Rejected as above: a widened contract
  smuggled inside a deprecation fix. It is also the *asymmetric* option — the sites that have a
  natural child would carry `related`, the finalizer and validation sites would not, and the
  stream's shape would then depend on which branch produced the event.
- **Pass the owner (the `PaymentStack`) as `related` on `ManagedApp` events.** Rejected for a
  second reason on top of the first: ownership is already discoverable from `ownerReferences`, so
  the field would duplicate a link the API already carries, in a place nothing reads it.
- **Populate `related` and *also* keep `regarding` on the CR — "it is additive, nothing breaks".**
  Rejected. Additive is a claim about *this* repo's consumers, and this repo's only event consumer
  is `hack/preview-e2e.sh`. The stream is published for operators, and a field that appears on some
  events and not others is read as meaning something.
- **Emit a second event on the child object itself.** Rejected outright: that doubles the emission
  volume on a stream 0017 already reasons carefully about rate-limiting, to say the same thing
  twice.

## Consequences
`nil` appears 20 times in production code, doing nothing, and every future emission site must be
told to keep it that way — this ADR is the answer to "why is that argument always nil?", which is
otherwise a plausible cleanup a reader would attempt.

The event stream visible from `kubectl describe` on a `ManagedApp`, a `PaymentStack` or a
`PreviewEnvironment` is unchanged in its object attribution, so the acceptance suite's
`involvedObject.*` field selectors keep matching (proved on live kind — see
[ADR-0072](0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md)) and
0017's contract text still reads true.

The cost is real and accepted: an operator debugging a failed converge still has to read the
event's *note* to learn which child failed, rather than reading it off a structured field. That
information has always been in the note, and the note is what 0017 promised.

> **Re-open trigger:** a consumer that needs to *filter* events by child — a dashboard or an
> alerting rule selecting on the child rather than the CR. Filtering on a structured field is the
> one thing a note genuinely cannot do, and it would be a good reason to widen the contract
> deliberately, in its own ADR, with the amendment to 0017 written down.
