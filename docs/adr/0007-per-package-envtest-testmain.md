# ADR-0007: Each envtest package owns its own control plane, with no shared testenv

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
ADR-0002 put the envtest control plane's lifetime in a stdlib `TestMain` that
delegates to `run(m)`, so `os.Exit` cannot skip `env.Stop()`. M1 adds a second
package needing one: `internal/controller` tests owner references, status
persistence and a live manager against a real API server, alongside the existing
`api/v1alpha1` suite. Two copies is where the urge to extract fires — and this is
occurrence *two*, not three.

## Decision
Each package starts and stops its own control plane in its own `TestMain`. There
is no shared test-environment package. The extraction trigger is a third envtest
package.

## Alternatives considered
- **Extract `internal/testenv` now.** Rejected: the harnesses genuinely differ.
  `api/v1alpha1` needs a control plane and a client; `internal/controller` also
  builds a manager with a namespace-scoped cache, a real event broadcaster and
  polling helpers. A shared helper would take a mode flag, or couple the API suite
  to manager machinery it never uses.
- **One `TestMain` shared across packages.** Not available in Go: `TestMain` is per
  test binary, and sharing it would mean a non-test package shipped in the module.

## Consequences
`make test` starts two control planes — an etcd and a kube-apiserver each — which
costs seconds of wall clock on every local run and in CI. That is the honest price
of not extracting early. What is duplicated is small and stable: the
`KUBEBUILDER_ASSETS` skip path (ADR-0002) and the deferred `Stop`.
