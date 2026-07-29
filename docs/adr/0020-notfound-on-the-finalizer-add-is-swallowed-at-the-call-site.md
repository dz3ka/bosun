# ADR-0020: A `NotFound` on the finalizer add is swallowed at the call site, not inside the helper

- **Status:** Accepted
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
`ensureFinalizer` runs before the reconciler creates or applies anything. Its `Update` can
legitimately fail with `NotFound` — the CR was deleted between the cache read and the write,
a real race in a level-triggered controller. Swallowing that error is obviously right; *where*
it gets swallowed looked like a style question and is not.

## Decision
The `NotFound` is dropped **at the call site** in `Reconcile`, via
`err = client.IgnoreNotFound(err)`, and the call site **returns early** on it. The helper
itself returns the raw error.

## Alternatives considered
- **Swallow it inside `ensureFinalizer` and return `nil`.** Rejected: a `nil` return is
  indistinguishable from success, so `Reconcile` falls through to the owned-object apply and
  **creates a Deployment and a Service owned by a UID that no longer exists** — objects with
  a dangling owner reference, whose GC behaviour is not something to rely on for correctness.
  This is not theoretical: mutating the code into that shape makes the suite fail with
  `applies = 2` and both children present.
- **Return a sentinel error the call site checks.** Rejected: `client.IgnoreNotFound` plus an
  early return is the idiom the ecosystem already reads fluently, and a sentinel adds a type
  for the same control flow.

## Consequences
The load-bearing half of this decision is the **early return**, not the swallow — a fact easy
to lose in a later refactor, so the call site carries a comment saying it and a test pins it
by asserting that **no Deployment is created** when the finalizer cannot be stored.

The same early-return shape is preserved verbatim on both the success and failure sides of
the [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md) event amendment: a
vanished CR is not a failure and stays silent, while a non-`NotFound` failure emits a Warning
and returns the error.

A `422 Invalid` on the add path is deliberately **not** handled here. `IgnoreNotFound`
correctly does not swallow it, so it surfaces as one counted error and the next pass takes
the teardown branch and converges.

This is recorded as its own ADR rather than folded into
[ADR-0016](0016-single-pass-teardown-behind-a-finalizer.md) because the reasoning is
distinct: 0016 is about how many passes teardown takes, and this is about a dead-UID hazard
on the *creation* path that happens to be introduced by the same finalizer.
