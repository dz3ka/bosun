# ADR-0065: An alert's `labels` are Prometheus label names, so only `severity` belongs there

- **Status:** Accepted · corrects [ADR-0049](0049-the-sli-is-scrape-availability-with-two-multi-window-burn-rate-alerts.md)'s generated object · reads on [ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
Every object bosun generates carries the same two identity labels —
`app.kubernetes.io/name` and `app.kubernetes.io/managed-by: bosun` (`stackChildLabels`,
`paymentstack_objects.go:109`) — and that uniformity is load-bearing: it is how the demo's Prometheus
selects the generated `ServiceMonitor`s and `PrometheusRule`s, and how the dashboard `ConfigMap` is
located ([ADR-0064](0064-the-demo-cluster-is-the-deliverable-so-it-is-durable-read-back-from-and-rarely-deleted.md)).
Applying that same pair to the two burn-rate alerts' own `labels` maps looked like more of the same
consistency. It is a category error, and one the type system cannot see: both fields are
`map[string]string`, and both are called "labels".

They are labels in two different namespaces. **A `PrometheusRule` rule's `labels` keys are
*Prometheus* label names**, matching `[a-zA-Z_][a-zA-Z0-9_]*` — they are merged into the label set of
the alert time series, where a `/` is not legal. prometheus-operator enforces this on write, through
its `prometheusrulevalidate.monitoring.coreos.com` admission webhook, which rejects
`app.kubernetes.io/name` with `invalid label name` and **rejects the whole `PrometheusRule`**, not the
offending key.

The blast radius is what makes this worth an ADR. The rejected apply is one of a `ManagedApp`'s six
owned objects, so `ensureOwnedObjects` returns an error and every `ManagedApp` in the demo sat
permanently `Ready=False`/`ReconcileFailed` — a controller wedged by a label. **envtest never saw
it:** the vendored CRD under `config/crd/vendor/` carries the schema and no webhook
([ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)), so the illegal document
stored cleanly and every unit and envtest assertion passed. A live `hack/demo.sh` run against a real
prometheus-operator is what found it.

## Decision
**Generated alert `labels` carry `severity` and nothing else** — `page` on the fast-burn rule,
`ticket` on the slow-burn one (`managedapp_objects.go:449-465`). The two discovery labels live on the
`PrometheusRule`'s **`metadata.labels`** (`:441`), where they are ordinary Kubernetes labels on an
ordinary Kubernetes object, selected by Prometheus's `ruleSelector` exactly as before.

Nothing is lost by the removal, and that is the reason it is a correction rather than a trade. An
alert's identity is `alertname` plus the series' own labels, and `upSeriesQuery`
(`managedapp_objects.go:396`) already pins `namespace` and `service` into the expression — a live run
confirms the `up` series comes back carrying `namespace="bosun-demo"` and
`service="payments--payment-rail-api"` alongside `job` and `endpoint`. The Kubernetes keys would have
duplicated, in an illegal spelling, what the query already asserts.

Two tests pin it at different grains. `TestDesiredPrometheusRuleAlertsAreVerbatim`
(`managedapp_objects_test.go:933`) compares the whole `labels` map rather than the severity alone, so
re-adding a key fails. `TestDesiredPrometheusRuleLabelNamesArePrometheusLegal` (`:1049`) walks every
group and every rule against the Prometheus name regex and fails if the walk validated nothing — the
general rule, so a third alert added later inherits the check for free.

## Alternatives considered
- **Sanitise the keys — `app_kubernetes_io_name`.** Rejected: it invents a spelling nothing queries by
  and no convention names, to carry information the series already carries. The result would be legal
  and useless.
- **Keep the keys and drop the webhook** (`--deny-namespaces`, or disabling the admission plugin in
  the demo's Helm values). Rejected outright: it makes bosun's output valid only against a
  deliberately weakened cluster, and the objects would still be wrong everywhere else.
- **Assert the constraint in the envtest suite instead of in unit tests.** Rejected: envtest is
  precisely the environment that could not see this, because the vendored CRD carries no webhook. The
  check has to be a property of the *document* bosun builds, not of a cluster's reaction to it.
- **Install prometheus-operator into the envtest control plane so the webhook runs.** Rejected: it
  puts a chart, a cert and a webhook service into every package's test start-up
  ([ADR-0007](0007-per-package-envtest-testmain.md)), for one class of mistake a regex catches.

## Consequences
A generated alert is discoverable by Prometheus (metadata labels) and self-describing when it fires
(`severity`, plus the series' own labels), which was the intent all along. The wider lesson is
recorded here on purpose: **this repository writes two kinds of "labels" into the same objects, and
the CRD schema validates neither.** Any future generated field whose keys are consumed by a
non-Kubernetes system — a rule's `labels`, a metric relabel target — needs the same explicit check,
because the round trip through envtest will not object.
