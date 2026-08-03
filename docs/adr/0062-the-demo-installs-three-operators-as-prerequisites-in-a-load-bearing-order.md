# ADR-0062: The demo installs three operators as prerequisites, in an order the apply path depends on

- **Status:** Accepted · extends [ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md) · reads on [ADR-0048](0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md) · applies [ADR-0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md)'s split
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
PRD §9's success metric is a *working, observable* `PaymentStack` — and a `PaymentStack`'s readiness
is not something bosun asserts about itself. `deriveStackConditions` reads `status.conditions[Ready]`
off each child, so readiness is a claim only if something else is publishing those conditions. The
vendored CRDs under `config/crd/vendor/` ([ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md))
make a CNPG `Cluster` and a Redpanda `Topic` *creatable*, which is all bosun's own tests need, and
nothing reconciles them. On a schemas-only cluster the demo stack never becomes Ready and there is
nothing to demo. The same holds for observability: bosun generates a `ServiceMonitor`, a
`PrometheusRule` and a dashboard `ConfigMap`, and without prometheus-operator and Grafana they are
three YAML documents nobody reads.

So the demo needs real operators. What it must not do is make bosun own them: bosun's charter is the
three CRDs it defines and the children it derives, and
[ADR-0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md) already drew that line for
the GitOps layer — the delivery mechanism ships custom resources, deliberately not the operator.

## Decision
The operator layer is a **demo-time prerequisite**, installed by `hack/demo.sh` and by nothing else.
Three charts, each into its own conventional namespace, each pinned to an exact version hard-coded in
the script rather than ranged (`demo.sh:93,95,97`, resolved with `helm search repo --versions` on
2026-08-03): **kube-prometheus-stack 88.1.3**, **cloudnative-pg 0.29.0** — deliberately the same
operator version as `config/crd/vendor/postgresql.cnpg.io_clusters.yaml`, so the demo runs the schema
the tests use — and **redpanda/operator 26.2.1** with **`--set crds.enabled=true`** (`demo.sh:434`).
That flag is not tuning: the chart defaults it to `false`, and without it the operator runs and
serves no `Topic` kind at all.

**The install order is load-bearing, and was checked rather than assumed.** `applyChild`
(`paymentstack_controller.go:414`) has **no** `meta.IsNoMatchError` tolerance — unlike
`applyUnstructured`, which has one by [ADR-0048](0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md).
Every CRD the stack writes against, plus the `Redpanda` CR its topics reference
(`config/demo/redpanda-cluster.yaml`, waited on to `condition=Ready`), must exist **before** the
`PaymentStack` is applied. The script's step sequence is that constraint made executable, and its
header states it (`demo.sh:23-29`) so a later edit that reorders the steps knows what it is breaking.

## Alternatives considered
- **Have bosun install its own dependencies.** Rejected: an operator that installs operators owns a
  chart lifecycle, a namespace policy and an upgrade story for software it does not define — and it
  would make `make dev-run` on a bare cluster a heavier thing than the four seconds it is today.
- **Run the demo on the vendored CRDs alone.** Rejected: it is exactly the cluster
  [ADR-0048](0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md) describes, where
  objects store cleanly and nothing reconciles them. The stack would sit `Ready=False` for ever with
  every apply having succeeded — a demo of bosun's writes, not of a working stack.
- **Version ranges, or `helm install` with no `--version`.** Rejected: a demo whose dependencies
  float is a demo that breaks on a day nobody changed anything, and the failure lands on whoever is
  presenting rather than on whoever bumped.
- **Give `applyChild` the same NoMatch tolerance so ordering stops mattering.** Rejected, and it is
  the tempting one: it would turn a missing CNPG operator into a stack that applies everything it
  can and reports on what it applied. A database silently skipped is precisely the failure this
  demo exists to catch.
- **Install the OpenTelemetry Operator too, for symmetry.** Rejected (`demo.sh:405-410`): it drags
  in cert-manager and a fourth chart, and the collector's absence already costs nothing —
  `ensureOwnedObjects` logs it as a no-op. Memory for a signal this demo neither asserts nor renders.

## Consequences
`make demo` needs network access to three chart repositories and about 1 GB of Redpanda image on a
cold host; the operator layer measures ~2m52s of the run's ~4m30s. The three pins are now maintenance
the repository owns — they will age, and a chart that renames a value breaks the demo rather than
bosun, which is the correct blast radius. `helm repo add` is deliberately not used (`demo.sh:89-92`):
each install names its repository inline, leaving a developer's Helm configuration exactly as it
found it.

> **Re-open trigger:** `applyChild` gains a `meta.IsNoMatchError` branch (the ordering constraint
> would then be advice, not a requirement), or a second consumer needs the operator layer — at which
> point it belongs in something reusable rather than inside one script.
