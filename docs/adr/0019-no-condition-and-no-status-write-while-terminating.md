# ADR-0019: No condition and no status write while a `ManagedApp` is terminating

- **Status:** Accepted
- **Date:** 2026-07-29
- **Deciders:** Bogdan Dzekic

## Context
`Ready` and `Progressing` are derived from rollout state on every pass
([ADR-0008](0008-conditions-derived-from-rollout-state.md)), and the reconciler writes status
at the end of each successful pass. Introducing a deletion branch raises two questions at
once: does the terminating path still write status, and does a terminating CR deserve a
condition of its own — the `Terminating` that many operators expose?

## Decision
Neither. The deletion branch returns **before** the status block, so status is never written
to a doomed object, and no `Terminating` condition is introduced.

This follows [ADR-0010](0010-no-degraded-condition-in-m1.md)'s convention of deferring a
condition behind a named trigger rather than adding it speculatively. With single-pass
teardown there is no interval in which anyone could read a `Terminating` condition: the
`deletionTimestamp` and the finalizer list already say the same thing, and they say it
during the window the condition would have to be written *and* observed.

## Alternatives considered
- **Write status on the terminating pass too, for uniformity.** Rejected: the write races the
  finalizer removal against an object the API server is about to drop, and the conditions it
  would carry are derived from children that this same pass just deleted — so it would be
  publishing a snapshot that is false by the time it lands.
- **Add a `Terminating` condition.** Rejected on the same grounds as `Degraded` in M1:
  nothing consumes it, and single-pass teardown gives it no observable lifetime. Adding a
  condition is a compatibility commitment; the trigger below is what would make it earn one.

## Consequences
The observable record of a teardown is the log lines plus the Events from
[ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md), not the CR's status —
which is the right split, since the status disappears with the CR and the events do not.

This ADR scopes **conditions and status writes**, not events. An Event is a separate
namespaced object written by the recorder, not a `Status().Update` racing the removal, so
emitting a `Warning ReconcileFailed` from a path that writes no condition is consistent with
this decision rather than an exception to it.

**Re-open trigger:** the same one as
[ADR-0016](0016-single-pass-teardown-behind-a-finalizer.md) — the first owned kind whose
deletion is not instantaneous. A teardown with a real interval creates something for a
`Terminating` condition to describe, and a reader to observe it.
