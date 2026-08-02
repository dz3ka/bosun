# ADR-0035: A deadline is a timer, not a watch — `PreviewEnvironment` requeues on time and deletes itself at expiry

- **Status:** Accepted · narrows [ADR-0008](0008-conditions-derived-from-rollout-state.md) in part
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
Every reconciler in this repo is purely level-triggered and purely watch-driven.
[ADR-0008](0008-conditions-derived-from-rollout-state.md) states the rule plainly — `Reconcile`
never returns `RequeueAfter` — and its rationale is about **convergence**: a rollout that has not
finished will change some watched object when it does, so the watch is the wake-up and a timer is
just a hot loop wearing a delay.

A TTL does not fit that argument. When a preview environment expires, **no object changes**. Time
passes. There is nothing for a watch to fire on, and the deadline is not observable through any
watch this operator could add.

## Decision
Four parts, taken together.

**1. `RequeueAfter` is returned, and bounded three ways.** It is computed independently of the
write-status-when-changed gate and returned **only** on the converging exit with a nil error — a
`Result` is not a write, so the gate that guards `resourceVersion` churn is untouched. The three
bounds are what keep this from being the hot loop ADR-0008 rejected:

- the duration is always the **remaining TTL**, never a fixed poll interval, so a converged
  environment costs one wake-up per environment per lifetime;
- it is never returned beside a non-nil error — controller-runtime drops the `Result` and warns,
  and the rate limiter is the correct back-off;
- it is **never used to poll child state**. `Owns(&PaymentStack{})` still carries every
  convergence and teardown wake-up, exactly as ADR-0008 requires.

A converging pass therefore returns `0 < RequeueAfter <= ttl`.

**2. The clock is an injected seam, and it stops at the reconciler.** `Now func() time.Time` is a
required, non-nil field on the reconciler, documented exactly as `Recorder` already is, and
`Reconcile` calls it once per pass. The pure `_objects.go` layer takes **no clock at all** — not
even a `now time.Time` parameter, which is what the design originally called for. `expiresAt(env)`
derives the deadline from `creationTimestamp + ttlMinutes`, both of which live on the object, so
the pure layer stays cluster-free *and* clock-free and the whole TTL truth table is table-tested
with no cluster, no sleeps, and no injected time. Only the *comparison* against the deadline needs
to know what time it is, and that comparison lives in `Reconcile`.

**3. At expiry the controller deletes the `PreviewEnvironment` itself.** Its own finalizer then
tears the child stack down through the existing machinery: `r.Delete` stamps a
`DeletionTimestamp`, the `For()` watch fires, and the deleting exit runs the same
[ADR-0016](0016-single-pass-teardown-behind-a-finalizer.md) /
[ADR-0026](0026-two-phase-ordered-teardown-for-paymentstack.md) path. Deletion is the timer's
terminal state, and the object disappearing is a truthful report that the environment is gone.
`Expired` is an **event reason**, not a condition type.

**4. The child stack is found with a typed `Get`, never a `List`.** The child's name is derived
(see [ADR-0037](0037-the-preview-environments-stack-is-never-adopted.md)), so it is known before
the read; a typed cached `Get` answers both "does it exist" and "is it ours" in one call.
[ADR-0028](0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md)'s list exists to
discover the **undesired** set, and that set is empty here by construction: cardinality is fixed
at one kind and one object, and no spec field can rename the child, so `spec.apps`' ability to
shrink — the defect 0028 fixes — has no analogue. 0028's "and only `ManagedApp`s" clause is a
narrowing of its own remedy, so a new owned kind inherits **no** listing obligation from it.
0028's controller-ref UID identity rule is **retained**, not dropped.

## Alternatives considered
- **`k8s.io/utils/clock` instead of a `func` field.** Rejected: it is `// indirect` only
  (`go.mod:263`), and importing it promotes it to a direct require — which the CI drift check
  surfaces — to buy a `Timer`/`Ticker` API nothing here uses.
- **`time.Now()` inside the builder, or in `Reconcile` with no field.** Rejected: the first
  destroys the package's purity split; the second cannot make the expiry test deterministic,
  because envtest sets `creationTimestamp` server-side, so a test could not reach the deadline
  without a real ≥60s wall-clock sleep (`Minimum=1`), which the standards ban.
- **Keep the object at expiry and report an `Expired` condition.** Rejected: it needs a third
  condition type (against [ADR-0010](0010-no-degraded-condition-in-m1.md)'s cap), a second mode
  in the converging exit, and it leaves a tombstone nothing collects.
- **Delete the child `PaymentStack` directly and leave the environment alive.** Rejected: the
  converging exit is unconditional, so the child is re-created on the very next pass.
- **A `List` to find the child, citing ADR-0028.** Rejected. It orphans nothing and loses no
  correctness — its cost is dead generality plus a **mis-citation** in a code comment that would
  teach the next reader that any owned kind warrants a `List`. The precedent, not the round trip,
  is the real cost; both reads are informer-served, so cost is not the discriminator.

## Consequences
ADR-0008's Status line gains `narrowed in part by ADR-0035`; its body stands unchanged. The
narrowing is **exactly** the deadline case: a timer is admitted only where the thing being waited
on cannot be watched. Convergence stays watch-driven everywhere, including here.

Every reconciler now has to answer which kind of waiting it is doing. That is a real cost — the
rule used to be one word, "never" — and the three bounds above are what keeps the answer
mechanical rather than a matter of taste.

> **Re-open trigger:** the first `RequeueAfter` in this repo whose duration is a **fixed interval**
> rather than a remaining deadline, or the first one returned to observe a child's state.
