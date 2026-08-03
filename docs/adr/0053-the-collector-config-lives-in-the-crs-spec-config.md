# ADR-0053: The collector config lives in `OpenTelemetryCollector.spec.config`, not a ConfigMap

- **Status:** Accepted · extends [ADR-0046](0046-dashboards-are-delivered-by-the-controller-as-an-owned-labelled-configmap.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
[ADR-0046](0046-dashboards-are-delivered-by-the-controller-as-an-owned-labelled-configmap.md) put a
generated artifact in a ConfigMap. The collector's YAML config is also a generated artifact, so the
symmetric move is another ConfigMap — and the razor pass had every right to ask why not, since a
ConfigMap needs no vendored CRD.

## Decision
The collector config is `spec.config` on the `OpenTelemetryCollector` CR itself. ADR-0046's rule is
*the artifact lands in the shape its consumer reads, owned by the CR*: Grafana's sidecar reads
labelled ConfigMaps, so the dashboard is a ConfigMap; the OpenTelemetry Operator reads its own CR, so
the collector config is the CR. Ownership, labelling and die-with-the-CR are identical either way.

`spec.config` is **structured** in `v1beta1` — it requires `receivers`, `exporters` and `service`;
`service` requires `pipelines`; each pipeline requires `receivers` and `exporters` (measured against
the fetched CRD) — where a ConfigMap string is validated by nothing. Both OTLP receivers bind
`localhost` (`:4317` gRPC, `:4318` HTTP): the app and the collector share a network namespace once
injected, so localhost is reachable from the app container and nothing outside the pod may send.
`processors` is absent entirely, per
[ADR-0052](0052-no-new-managedapp-field-the-pipeline-exports-to-the-debug-exporter.md)'s deferral.

**ADR-0046 is extended, not contradicted.** The two decisions apply one test and reach opposite
answers because their consumers differ.

## Alternatives considered
- **A ConfigMap holding the collector YAML, no vendored CRD.** Rejected: nothing would read it —
  `mode: sidecar` injection is driven by the CR, so the ConfigMap would be inert wiring, and its
  contents would be schema-checked by nothing at any point.
- **Both: a CR referencing a ConfigMap.** Rejected: two owned objects and an indirection for a config
  bosun generates whole.

## Consequences
The config is validated by a real API server in envtest against the vendored CRD
([ADR-0054](0054-the-otel-half-adds-one-vendored-crd-applied-unstructured-and-unwatched.md)), which
is exactly what a ConfigMap could not have given. The price is the vendored CRD itself.
