# ADR-0022: Kinds with no generated apply configuration are applied unstructured

- **Status:** Accepted
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic
- **Scopes in part:** [ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md)

## Context
[ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md) writes owned
objects with **typed** apply configurations, which `k8s.io/client-go` ships for every
built-in kind at no dependency cost. `PaymentStack` writes three kinds that have none:
CloudNativePG's `Cluster`, Redpanda's `Topic`, and — the surprise — bosun's own
`ManagedApp`, because this repo runs no `applyconfiguration-gen` and therefore generates
no apply configuration for its own API types either.

## Decision
Every kind lacking a generated apply configuration is built as an
`*unstructured.Unstructured` and passed through `client.ApplyConfigurationFromUnstructured`,
which returns exactly the `runtime.ApplyConfiguration` the existing `r.Apply` already takes
— **no fourth write idiom**. So this is not a third-party concession: the typed
`desiredManagedApp` is converted by `managedAppAsUnstructured`
(`internal/controller/paymentstack_controller.go`) before its apply, and that child's
conditions are read back through `unstructuredConditions` (`paymentstack_objects.go`).
This **scopes ADR-0013, it does not supersede it**: typed where the types are free,
unstructured where they are not; 0013's Deployment/Service claim stands.

Relatedly, `SetupWithManager` (`paymentstack_controller.go`) is
`For(&PaymentStack{}).Owns(&ManagedApp{})` with **no watch on the third-party kinds**.
`Owns()` on an unstructured kind requires that CRD to exist at manager start, which breaks
`make dev-up && make dev-install && make dev-run` on a bare kind cluster — and those kinds
are permanently statusless under this milestone's acceptance, so the watch could never
deliver a signal that changes an output. GC and explicit teardown are unaffected.

## Alternatives considered
- **Typed imports of the CNPG and Redpanda API packages.** Rejected on the **dependency
  graph, not compatibility** — the compatibility fear was measured false: CNPG v1.30.0 pins
  bosun's exact `k8s.io v0.36.2`/controller-runtime `v0.24.1` and a typed `cnpgv1` import
  compiles clean. The cost is 76 `require` lines and 286 packages for two written fields
  against bosun's five direct requires, plus a forced `k8s.io 0.36.0 → 0.36.2` that
  `Makefile:9` ties to `ENVTEST_K8S_VERSION`; Redpanda's `Topic` has no tagged release
  at all. Typed CNPG with unstructured Redpanda loses the same way and buys two code paths.
- **A hand-written minimal Go struct per kind.** Rejected: a private copy of someone else's
  schema that drifts silently.
- **`Create` and ignore `AlreadyExists`.** Rejected: it never converges — editing
  `topics[0].partitions` from 1 to 3 must reach the cluster, and a test proves it does.

## Consequences
`go.mod` gained no `require` line across the milestone — the point of the decision, measured
rather than argued. The price is field names the compiler does not check, paid down by golden
whole-document tests over every builder and by envtest against the real vendored schemas.
Unstructured content holds JSON types only: a `map[string]string` inside it panics
`runtime.DeepCopyJSON`, hence `stackChildLabelsMap` beside the typed `stackChildLabels`.
**Re-open the watch half** the day a real CNPG or Redpanda operator is installed beside
bosun — the CRD then exists at start-up and a status appears that is worth watching.
