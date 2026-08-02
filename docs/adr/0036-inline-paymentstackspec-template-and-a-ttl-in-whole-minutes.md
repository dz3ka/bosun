# ADR-0036: A `PreviewEnvironment` carries a whole `PaymentStackSpec` inline, and a TTL in whole minutes

- **Status:** Accepted
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
A preview environment is "a `PaymentStack` that expires". Two API-shape questions fall out of
that sentence and neither has an obvious answer: how the caller says *which* stack, and how the
caller says *how long*.

Both are boundary-validation questions, which in this repo is settled ground.
[ADR-0029](0029-name-uniqueness-by-cel-not-listtype-map.md) and
[ADR-0032](0032-adr-0029-holds-and-atomic-lists-are-not-patched.md) bind the operator to
schema-only validation — the API server rejects bad input, and there is no Go-side revalidation
behind it.

## Decision
**`spec.template` is an inline, full `PaymentStackSpec`.** The CEL uniqueness rules, the name
patterns and the `+kubebuilder:default` markers are generated into the new CRD **verbatim**, so
the API server defaults the template on admission and the builder may dereference pointers with
no nil check.

**`spec.ttlMinutes` is a `*int32`** (`Minimum=1`, `Maximum=10080`, default `60`), not a
`metav1.Duration`. A CRD stores unstructured JSON, and the API server never unmarshals through
`metav1.Duration`'s custom `UnmarshalJSON` — so `ttl: "abc"` is **admitted**, and fails later when
the controller's own `Get` decodes it. That is validation off the boundary, which ADR-0029/0032
forbid. An integer is fully checked by plain markers. The unit lives in the field name so `60` is
unambiguous, following upstream's `ttlSecondsAfterFinished`. The **pointer** is what makes
`ttlMinutes: 0` a rejection rather than a silent default-to-60 (`managedapp_types.go:16-29` sets
that precedent).

## Alternatives considered
- **A `templateRef` to a separate object.** Rejected: it needs a watch, a resolution step and
  staleness semantics — a whole new seam, for one owner.
- **A reduced template surface (image + replicas only).** Rejected, and it *cannot* express the
  goal: `PaymentStack`'s database and messaging blocks are `+required`, so a reduced spec would
  have to synthesise a database shape no caller could change.
- **`metav1.Duration` plus a `Pattern` marker.** Rejected: a hand-rolled duration regex is a
  second grammar to keep in step with Go's, forever.

## Consequences
The status surface stays as narrow as
[ADR-0027](0027-stack-status-is-two-state-conditions-and-no-counts.md) requires, and this is where
the TTL decision pays for itself. **The expiry is recomputed from `creationTimestamp +
ttlMinutes` on every pass and is never stamped into status.** Both inputs are values the API
server already stores, which is ADR-0008's own principle — status is never derived from bosun's
own bookkeeping — and lesson `0002` on fabricated state applies directly. A stamped
`status.expiresAt` would also go **stale on a `ttlMinutes` edit**, a present defect rather than a
hypothetical one since `ttlMinutes` is a mutable spec field, and correcting it would mean guarding
state the same change introduced.

The deliberate cost: **the deadline is not machine-readable.** It appears in the `Ready`
condition message as an absolute RFC3339 instant and never as a remaining duration — a countdown
would flip `statusChanged` on every pass and defeat the write-when-changed gate. This is why
`derivePreviewEnvironmentConditions` takes no clock at all.

Inlining the template means a `PaymentStackSpec` change lands in two CRDs at once. That is the
price of not owning a second resolution path, and `make manifests` pays it mechanically.

> **Re-open trigger:** the first caller that needs two preview environments to share one template
> definition, or a TTL that must be expressed at sub-minute or calendar granularity.
