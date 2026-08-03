# ADR-0052: No new `ManagedApp` field — the collector pipeline exports to `debug`

- **Status:** Accepted · follows [ADR-0010](0010-no-degraded-condition-in-m1.md)'s and [ADR-0041](0041-pull-request-identity-is-the-name-and-two-annotations.md)'s deferral shape
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
A collector needs somewhere to export to. The obvious addition is an `otlpEndpoint` field on
`ManagedAppSpec`. Plan v1's invariant — all four deliverables derive **entirely from existing spec**
— was under real pressure here, and the architect was required to rule on it explicitly.

## Decision
No new CRD field. The pipeline exports to the `debug` exporter at `verbosity: basic` (counts only;
`detailed` prints payload bodies and would put PII in the collector's own logs). All four
deliverables still derive from existing spec.

A field is permanent API surface with one consumer and no removal date, in a repository where
Prometheus and Grafana are absent too — "exports nowhere" is this milestone's *uniform* condition,
not an OTel-specific defect.

> **Re-open trigger:** the first telemetry backend this repository installs — an OTLP endpoint in
> `config/gitops/` or in `hack/preview-e2e.sh`. At that point one additive optional `*string` is
> cheap and upgrade-safe, and existing CRs keep today's behaviour because the zero value means
> "debug exporter". The deferred `batch` processor rides this same trigger: a pipeline requires only
> `receivers` and `exporters`, and ahead of a stdout exporter batching changes nothing observable, so
> the processor and the real exporter land in one edit.

## Alternatives considered
- **The field, opt-in.** Rejected: ships the golden path off-by-default on every CR.
- **The field with a guessed default endpoint.** Rejected: a collector exporting into a black hole,
  and unfalsifiable — nothing distinguishes "wrong endpoint" from "no backend".
- **An annotation carrying the endpoint.** Rejected: the same permanence with none of the schema
  validation, and [ADR-0041](0041-pull-request-identity-is-the-name-and-two-annotations.md)'s
  annotation precedent is for *identity*, not configuration.

## Consequences
`ManagedAppSpec` is unchanged by a milestone that added four owned objects. Telemetry reaches the
collector and stops there; a `kubectl logs` on the sidecar is the only place it is visible.
