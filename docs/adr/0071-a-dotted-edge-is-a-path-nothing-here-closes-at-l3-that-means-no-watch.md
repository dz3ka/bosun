# ADR-0071: A dotted edge is a path nothing here closes; at L3 that means no watch

- **Status:** Accepted · fixes the semantics of the diagrams [ADR-0070](0070-the-c4-diagrams-are-mermaid-flowcharts-not-mermaids-c4-blocks.md) chose the notation for · reads on [ADR-0055](0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md), [ADR-0066](0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md) and [ADR-0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md)
- **Date:** 2026-08-04
- **Deciders:** Bogdan Dzekic

## Context
A line style is the cheapest place in a diagram to tell a lie: read instantly, checked never.
`README.md`'s three diagrams all use solid and dotted edges, so either one rule covers all three
levels or the reader learns three and trusts none. It took **two re-framings**, both recorded here.

**The first framing (v1) put the rule on the solid side:** *"Solid: bosun writes it and an event on
it wakes the loop."* Precise, checkable, and **true only at L3**. At L1 the edge `dev --> bosun` is
a person declaring a `ManagedApp`; at L2 `envtests --> envtestcp` is a test binary running against a
control plane with no kubelet. Neither is a write and neither has a watch to speak of, so the rule
was un-checkable at the two levels a reader starts on — worse than no rule, since it teaches them to
skim the legend.

**The plan's own framing was flatter:** *"line style is a convergence claim."* Too broad in the other
direction — it makes every solid edge at all three levels a promise about the reconcile loop closing,
including edges about people, CI and test harnesses that promise no such thing.

## Decision
**The cross-level invariant is stated on the dotted side, because the dotted side is the uniform
one: a dotted edge is a path this repository draws and nothing here closes. At L3, what is missing
is a watch.** Solid is then defined per level, which is where the levels genuinely differ:

- **L1 and L2** — solid means something in this repository actually executes the path: a person
  declaring or reading, a binary, a `hack/` script, or the API server admitting a manifest.
- **L3** — solid means bosun writes the object and an event on it wakes the loop.

Three riders close the ways the rule could be over-read:

1. **The convergence reading applies only to L3's box↔object edges** — the ones that say whether a
   thing deleted out of band comes back. No other edge in any diagram makes that claim.
2. **Intra-box arrows are calls and carry no line-style claim at all — and the box at an arrow's tail
   is the actual caller.** The wording also licenses an arrow through one unshown helper ("directly
   or one unshown step down"), so the diagram need not show every hop.
3. **L1's Grafana edge is dotted**, as the deliberate consequence of a supporting rule: **one object
   never appears on two line styles.** The dashboard `ConfigMap` is dotted at L3 (watched by nothing,
   [ADR-0055](0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)), so the L1
   edge standing for it is dotted too, however real the sidecar pickup is.

**Enforcement is the labels, not the counts.** Every dotted edge must carry a label naming *what is
missing* — "watched by nothing", "synced by nothing", "no caller repository invokes this workflow" —
the one check a merely self-consistent diagram cannot satisfy. The tally is a regression guard only:
**L1 = 6 dotted / 6 solid, L2 = 4 dotted / 7 solid, L3 = 4 dotted / 18 solid**, re-derived today.

## Alternatives considered
- **v1's single cross-level solid rule.** Rejected above: literally true at L3 only.
- **The plan's flat "convergence claim".** Rejected above: true at one level, promised at three.
- **A legend with a named exception — "arrows mean X, except this one".** Rejected; it is the failure
  mode this ADR exists to prevent. Rider 2 caught the real case: `ownsIfServed`
  (`internal/controller/paymentstack_controller.go:645`) is called only from `SetupWithManager`
  (`:618`, `:622`), never on `Reconcile` — so L3 gained a `PaymentStackReconciler.SetupWithManager`
  node and the edge was re-tailed onto it, rather than the legend carrying a carve-out.
- **Drop dotted entirely; list the aspirational paths in prose beneath each diagram.** Rejected: the
  honest reading has to be visible *in the picture*, not in a caveat reached after the impression.

## Consequences
**The invariant earns its keep — it caught four edges drawn solid that the rule says are dotted.**
Three were CI edges (`ci -.-> api` at L1; `prevman -.-> ci` and `ci -.-> api` at L2):
`.github/workflows/preview-environment.yml` is `workflow_call:`-only and **no caller repository has
ever invoked it**, so neither the render it would consume nor the apply it would perform
([ADR-0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md)) has ever run. The
fourth was L1's OpenTelemetry Operator edge: nothing here installs that operator, only its CRD is
vendored
([ADR-0054](0054-the-otel-half-adds-one-vendored-crd-applied-unstructured-and-unwatched.md)).

**The correction then propagated the other way, which is the part worth remembering.** Dotting the L2
render edge left `preview-manifest` with no solid edge at all, and a node whose every edge is dotted
reads "never run here" — false, since two scripts run it (`hack/preview-up.sh:107`,
`hack/preview-e2e.sh:376`), so a `scripts --> prevman` edge was added. A rule that only *removes*
solid edges leaves a diagram less true than it found it.

Ongoing costs, accepted: a dotted edge with a vague label is a defect, not a quibble; the tallies go
stale and are re-derived rather than trusted; a call crossing two unshown hops gains a node.

> **Re-open trigger:** an edge that is honestly neither — a path closed only partially, or only on
> one cluster shape. `ownsIfServed`'s conditional watch is the near miss: it stays solid with the
> condition in its label, and a second case would argue for a third line style.
