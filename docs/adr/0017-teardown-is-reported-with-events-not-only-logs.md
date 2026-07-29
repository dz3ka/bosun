# ADR-0017: Teardown is reported with Events, including a Warning on its failure paths

- **Status:** Accepted
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
The reconciler already refuses to emit an `Updated` event when it re-applies an owned object
that a foreign writer keeps mutating. That refusal rests on **unboundedness**, so it
distinguishes cases rather than governing all of them — and teardown is the case where the
distinction matters most, because the log line lives in the manager's stderr, which the
person holding `kubectl` on a namespace they do not administer cannot read. Events are
independent namespaced objects with their own TTL, so an event about a teardown is the only
record that survives the CR it describes.

## Decision
Teardown emits a `Normal Deleted` event per owned object, on the `ManagedApp`, alongside the
log lines. Its failure paths emit **one** `Warning ReconcileFailed`, from a single call site
in `Reconcile`'s deletion branch — the funnel for every error `tearDown` returns, including
the finalizer-removal failure. The symmetric gap on the finalizer-*add* path is closed the
same way: `client.IgnoreNotFound` first, emit only if the result is non-nil.

**The unboundedness constraint is hereby stated in its general form.** It applies to
**success-path** events, which are driven by a foreign writer's cadence: each round
reconciles successfully, so the rate limiter's `Forget` resets and emissions are genuinely
unbounded. **Failure-path** events are bounded twice over — a failing pass returns an error,
so controller-runtime's exponential limiter (5ms base, 1000s cap) settles at roughly one
emission per 16 minutes, and client-go's `EventCorrelator` collapses repeats into one Event
object with a rising `count` behind a per-source+object token bucket. This is **not** an
argument that teardown emits "at most twice per CR lifetime"; that narrow framing is exactly
the blind spot that let the failure paths ship silent in the first place.

## Alternatives considered
- **Log line only on failure.** Rejected: the CR wedges in `Terminating` and the only signal
  is in a log the CR's owner cannot read. A teardown that *fails* is where the object-visible
  channel matters more, not less.
- **A new `TeardownFailed` reason.** Rejected: the messages already begin
  `delete Deployment ns/name:` / `remove finalizer from ManagedApp ns/name:`, and a second
  reason splits an operator's `--field-selector reason=` with no condition counterpart to
  justify it. `ReconcileFailed` is the controller's single "a write bosun needed did not
  land" vocabulary.
- **Emit inside the per-object delete's error branch.** Rejected: it misses the
  finalizer-removal error, which returns from `tearDown` on a different path, and it emits
  two events per failing pass instead of one.

## Consequences
`ReconcileFailed` now also fires on two paths where ADR-0019 deliberately writes no status
and no condition. That pairing is the point, not a contradiction: the event is the *only*
signal those paths have, and the code comments say so at the emission sites.

The joined error from two rejected child deletes is flattened with
`strings.ReplaceAll(err.Error(), "\n", "; ")` before emission — `Error()` joins with newlines,
which breaks the `kubectl describe` Events table in exactly the scenario the event exists
for. That transform is pinned by a test asserting on the event **message**, not its reason;
a reason-only assertion cannot catch it.

**Re-open trigger:** more than one `Warning ReconcileFailed` **Event object** (not `count`
increments on one object) per ManagedApp per failure episode — that means the message text
varies per pass and defeats the correlator's dedupe, and the fix is a stable message with the
volatile detail left to the log line. Also re-open if teardown becomes multi-pass or acquires
a `RequeueAfter`: the backoff-bounds-the-emission argument depends on the failing pass
returning an error rather than a timed requeue.
