# ADR-0061: A negative assertion settles on quiescence, not on readiness

- **Status:** Accepted · constrains [ADR-0060](0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md) · reads on [ADR-0055](0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
S6a–f — the conformance cases that encode ADR-0055's watch gap — are *negative* assertions: six
unwatched objects are deleted at once and must still be absent after a quiet window. The scenario
was flaky in the way that hides worst: green on a fresh run, all six leaves failing on an immediate
second run against the same cluster. The premise was never the problem. Quiescence is a genuine
terminal state here, because both reconcilers guard their status write on a computed `statusChanged`
(`managedapp_controller.go:219-227`, `paymentstack_controller.go:152-158`), which terminates the
self-wake chain, and nothing in this operator resyncs on a period.

The settle step was the problem, and it failed for a reason that generalises. It waited on status
*content* — `waitAppReady` — and treated that as "the system has stopped moving". It has not:

- `For()` is registered with **no predicate** (`managedapp_controller.go:762-767`), so the very Ready
  status write the wait observes is itself a pending enqueue. **Ready is not settled.**
- The `PaymentStack` sees its children through `Owns(ManagedApp)`, which puts it **two passes
  behind** the app the wait watched — and it was not waited on at all.

A positive assertion tolerates this: an in-flight reconcile can only re-establish what is being
asserted. A negative one does not, because that same reconcile re-applies the deleted object and
falsifies the claim. The asymmetry is the whole finding.

## Decision
Before any assertion that something **stays** absent or unchanged, settle on quiescence, on **every**
parent whose reconcile could re-apply the object — not on the one whose status is most convenient to
read. `waitQuiescent` (`internal/chaos/harness_test.go:283`) polls `metadata.resourceVersion` and
requires it unchanged across three consecutive `pollInterval`s (500 ms), under a `quiescenceTimeout`
of 60 s. S6a–f now settles in three stages: the existing `waitAppReady` calls, then
`waitForStackOffender`, then `waitQuiescent` on all three parents — the app, the stack's child app,
and the stack itself.

`resourceVersion` is the signal because it is the API server's own record that a write happened,
independent of what the write contained; a status-content wait can only see the writes it knows to
look for. **Stated honestly:** the property needed is "no reconcile pass in flight"; the property
observed is "no write reached this parent in 1.5 s". A trailing pass that decides to write nothing
is invisible to the wait. The gap is closed by margin, not by proof — such a pass completes in
milliseconds against a 1.5 s window — so this is a quantified probabilistic guarantee, not a
guarantee. Anything that makes reconcile passes slow enough to approach that window reopens it.

## Alternatives considered
- **A longer fixed sleep before asserting.** Rejected: it trades a flake for a slower flake. The
  failing window is however far behind the grandparent is, which no constant knows.
- **Registering a predicate on `For()` so status writes stop self-enqueueing.** Rejected here — a
  controller change, and M7a was ruled test-only. It is a real candidate on its own merits and would
  make this settle cheaper, not unnecessary.
- **Polling `metadata.generation`.** Rejected: for a CR with a status subresource the API server does
  not increment `generation` on a metadata-only or status-only write, so it is blind to exactly the
  writes that break the assertion. (Same fact explains why the suite's annotation-bump provokes a
  reconcile at all: it is the predicate-less `For()`, not a generation change.)
- **Asserting absence once, immediately.** Rejected: it passes for the wrong reason, before the
  reconcile that would have falsified it has run.

## Consequences
Negative scenarios in `internal/chaos` cost one extra settle per parent. Measured: **0.01–0.02 s per
parent**, against a 60 s ceiling never approached — the parents are usually already quiet, and the
wait is a proof of that, not a delay bought blindly. The standing evidence bar for this scenario is
now **two back-to-back runs**, because that is how the original flake surfaced and one green run
never reproduced it.

> **Re-open trigger:** a resync period is introduced anywhere in the operator (quiescence stops being
> a terminal state and this whole approach fails), or `waitQuiescent` starts approaching its 60 s
> ceiling, which would mean something is writing in a loop and the flake was a symptom, not a race.
