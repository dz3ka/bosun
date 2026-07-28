# ADR-0005: The reconciler lives in `internal/controller/`, not the PRD's `controllers/`

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
PRD §7 sketched the layout as `api/`, `controllers/`, `internal/builders` — the
kubebuilder v2/v3 convention. This project is `go.kubebuilder.io/v4` (`PROJECT`),
whose `create api` writes reconcilers into `internal/controller/`: singular, and
under `internal/`. The README and codebase map have said so since M0; the
conflict stayed prose-deep until M1, the milestone where the package exists.

## Decision
The reconciler is `package controller` at `internal/controller/`. The PRD is the
outlier and has been corrected — §7 now names `internal/controller/`. This
ratifies the M0-era scaffold choice rather than making a new one.

## Alternatives considered
- **Rename to `controllers/` to match the PRD.** Rejected: it fights the tooling —
  every future `kubebuilder create api` writes `internal/controller/` again — and
  gives up the import barrier for nothing.
- **A top-level, importable `controller/`.** Rejected: nothing outside this module
  constructs a `ManagedAppReconciler`, and exporting it makes its shape API surface.

## Consequences
`ManagedAppReconciler` is unimportable outside `github.com/dz3ka/bosun`, so it
stays free to change shape — it has already dropped kubebuilder's scaffolded
`Scheme` field for `client.Client`'s own `Scheme()`. M3's `PaymentStack`
reconciler lands in the same package. Where PRD and tree disagree the tree wins
and the PRD gets edited: it is a plan, not a spec of the layout.
