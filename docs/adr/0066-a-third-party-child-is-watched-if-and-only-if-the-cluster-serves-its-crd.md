# ADR-0066: A third-party child is watched if and only if the cluster serves its CRD

- **Status:** Accepted · supersedes the two-reason argument in `paymentstack_controller.go`'s old `SetupWithManager` comment · amends [ADR-0055](0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)'s Consequences · extends [ADR-0048](0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md) to a new site · constrains [ADR-0060](0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md) and [ADR-0061](0061-a-negative-assertion-settles-on-quiescence-not-readiness.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
`PaymentStackReconciler` watched its `ManagedApp` children and not the CNPG `Cluster` or the Redpanda
`Topic`. The argument in the code had two limbs: those kinds never acquire a status worth re-reading,
and an unconditional `Owns()` on an unstructured kind resolves its GVK through the RESTMapper at
`SetupWithManager` time — so on a cluster without the CRD the manager **fails to boot**, and
`make dev-install` and `hack/preview-e2e.sh` install bosun's three CRDs and nothing else
([ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)).

**The first limb was false, and M7b's demo is what disproved it** — because it is the first cluster
here that ever ran the real operators. Every child of `PaymentStack payments` converged, and then the
`Cluster payments--db` went Ready **33 seconds after the last `ManagedApp` status event**, which was
the last thing to wake this loop. The stack held `Ready=False`, reason `ChildNotReady`, message
`Cluster payments--db is not ready`, with a frozen `lastTransitionTime`, until `kubectl wait` gave up
ten minutes later. Nothing about `deriveStackConditions` was wrong; the reading was simply never taken
again. **A watch surface is not an optimisation — it is the convergence contract**, and a status this
controller reads is a status that has to be able to wake it.

The second limb survives intact, and is why the fix is not simply two more `Owns()` calls.

## Decision
`SetupWithManager` registers the CNPG `Cluster` and the Redpanda `Topic` **if and only if the cluster
serves that kind when bosun starts**, through a capability probe: `ownsIfServed`
(`paymentstack_controller.go:645`, called at `:618` and `:622`) asks the manager's RESTMapper for a
`RESTMapping`, adds the `Owns()` when it resolves, and on `meta.IsNoMatchError` logs at `Info` and
returns the builder untouched (`:652`). Any *other* mapper error — most likely an unreachable API
server — is returned, because that is not a missing CRD and must not be silently read as one.

`Info`, not `Warn`, follows [ADR-0048](0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md)
verbatim: a cluster deliberately without those operators is in its permanent expected configuration,
not degraded. **This ADR extends 0048 to a second site rather than contradicting it.** 0048 rejected a
RESTMapper pre-check *on the apply path*, and correctly — there, the apply itself returns a readable
error, so a pre-check buys a second failure mode (a stale mapper) for nothing. Here there is no such
error to read: `mgr.Start` fails fatally before any reconcile runs, and the probe is the only reading
available.

`ownsIfServed` takes the mapper and the logger rather than the manager they came from, so the branch
with a cluster shape behind it can be exercised with no API server and no manager —
`TestOwnsIfServedSkipsAKindTheClusterDoesNotServe` (`paymentstack_controller_test.go:26`) drives it
against a hand-seeded `meta.NewDefaultRESTMapper` carrying only bosun's own group version.

## Alternatives considered
- **Two unconditional `Owns()` calls.** Rejected: it makes a bare kind cluster — a supported
  configuration this repository's own acceptance scripts create — a cluster bosun cannot boot on.
- **Leave them unwatched and requeue the stack on a period.** Rejected, and it is the load-bearing
  rejection: a resync is exactly
  [ADR-0061](0061-a-negative-assertion-settles-on-quiescence-not-readiness.md)'s named re-open
  trigger, because quiescence would stop being a terminal state and the whole `internal/chaos`
  negative-assertion approach would fail. **No resync was introduced. 0061's trigger has not fired.**
- **Watch by CRD, with a controller that re-registers when one appears.** Rejected: dynamic watch
  installation after `mgr.Start` is machinery this operator has no other use for, bought for a
  transition that happens once per cluster and is already served by restarting a process.
- **Have bosun install the CRDs so the kinds always exist.** Rejected by
  [ADR-0062](0062-the-demo-installs-three-operators-as-prerequisites-in-a-load-bearing-order.md):
  bosun does not own third-party operator installation.

## Consequences
**[ADR-0055](0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)'s Consequences
are amended: the objects nothing watches go from six to four** — the `ServiceMonitor`,
`PrometheusRule`, `OpenTelemetryCollector` and dashboard `ConfigMap`, all a `ManagedApp`'s. Its
*Decision* — pre-read only a kind the controller already `Owns()` — is untouched, and now reads
truthfully of two more kinds. `internal/chaos`'s S6 is re-scoped accordingly: the table asserts
exactly four entries (`unwatched_kinds_test.go:161`) and the two newly-watched children move to a
positive scenario that asserts they come back inside a quiet window, with UIDs proving a restore
rather than a survival.

**The accepted limitation:** the probe is a one-shot at start-up, so a CRD installed *after* bosun is
running is not watched until bosun restarts. A stack on such a cluster behaves exactly as it did
before this change — correct at every reading, dependent on some other child to trigger the next one.

> **Open, honestly:** the skip branch has only been exercised against a hand-seeded
> `DefaultRESTMapper`. That controller-runtime's lazy dynamic mapper takes the same branch was
> established by *reading* — `meta.IsNoMatchError` in apimachinery v0.36.2 uses `errors.Is`, not a
> type assertion, so a wrapped `*NoKindMatchError` still matches. One `make dev-up && make dev-install
> && make dev-run` on a bare cluster would close it empirically.
