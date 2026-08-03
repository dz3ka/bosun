# ADR-0054: The OTel half adds exactly one vendored CRD, applied unstructured and never watched

- **Status:** Accepted · applies [ADR-0022](0022-unstructured-apply-for-kinds-without-apply-configurations.md) and [ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md) unchanged
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
[ADR-0053](0053-the-collector-config-lives-in-the-crs-spec-config.md) puts the collector config in a
third-party CR, so envtest needs its schema. M6 vendors three CRDs in total — the two
`monitoring.coreos.com` kinds plan v1 already required, plus this one — and the question for the OTel
half specifically was whether one CRD is the whole cost, or the first of several.

## Decision
One: `config/crd/vendor/opentelemetry.io_opentelemetrycollectors.yaml`, pinned to
`opentelemetry-operator` **v0.156.0**, taken from `config/crd/bases/` (controller-gen's own output
directory, the convention bosun and CloudNativePG both use) rather than the OLM-repackaged
`bundle/community/manifests/` copy, which can lag or rewrap the schema. Byte-verbatim below a
six-field provenance header, with ADR-0034's *adapted* module-cache clause: bosun requires no
opentelemetry-operator Go module, so the pinned tag is the sole provenance anchor.

Applied unstructured per [ADR-0022](0022-unstructured-apply-for-kinds-without-apply-configurations.md)
— **no `go.mod` require**, and no `Owns()` watch, because `Owns()` on an unstructured kind requires
that CRD to exist at manager start and would stop the manager booting on a bare cluster. The existing
Deployment and Service watches already wake the loop, and the CR is level-reconverged next pass.

**`Instrumentation` (auto-instrumentation) is an explicit non-goal.** F8 says "sidecar/collector
config"; that would be a second CRD, a second annotation family, and a language-runtime contract
bosun does not have.

## Alternatives considered
- **A typed `go.mod` dependency on opentelemetry-operator.** Rejected on ADR-0022's standing
  reasoning: a whole module's transitive graph to construct one object.
- **The `bundle/community/manifests/` path.** Rejected: repackaged for OLM, and not always
  byte-identical to the source of truth across releases.

## Consequences
[ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md) **holds unchanged and is
not superseded**: none of the three is listed in `config/crd/kustomization.yaml`, and
`hack/preview-e2e.sh` installs them by `kubectl apply -f <file>`, one per file, after its first two
scenarios have already proven the operator converges without them. That comment in
`config/crd/kustomization.yaml` still names only CNPG and Redpanda, and is now five CRDs out of date.
