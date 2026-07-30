# ADR-0023: Third-party CRDs are vendored verbatim, and deliberately kept out of the kustomize overlay

- **Status:** Accepted
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic

## Context
M3b's acceptance is envtest ([ADR-0007](0007-per-package-envtest-testmain.md)), and envtest
starts an API server that knows only the CRDs it is handed. Nothing about CloudNativePG's
`Cluster` or Redpanda's `Topic` — not the CEL rules, not the served versions, not whether a
field exists — can be asserted without those schemas present, and neither operator runs here.

## Decision
The two upstream CRD YAMLs are committed verbatim under `config/crd/vendor/`, each behind a
`#` provenance header naming the exact source URL and pinned ref (CNPG `v1.30.0`; Redpanda
the 40-char commit SHA and `operator/` subdirectory both *read out of* the module cache's
`.info`, not guessed). Each body is byte-identical to its source, verified with `cmp`. The
directory is entry #2 of `CRDDirectoryPaths` in the `internal/controller` `TestMain`, and
there is **no Makefile target** that fetches or refreshes it.

They are **excluded from `config/crd/kustomization.yaml` on purpose**, and the exclusion is
recorded in a comment there: listing them would make `make dev-install` push bosun's frozen
copy of CNPG's own CRD over the real operator's on a live cluster.

## Alternatives considered
- **Put them in `config/crd/bases/`.** Rejected: that is controller-gen's *output* directory,
  so a hand-placed file is one `make manifests` away from a confusing diff or a deletion.
- **A `make vendor-crds` target with `CNPG_VERSION`/`REDPANDA_REF` variables.** Rejected: it
  would be excluded from the CI drift gate to keep CI offline-safe, so nothing would ever run
  it and nothing would ever detect it rotting — live-looking wiring that is not live.
- **Fetch the CRDs at test time.** Rejected for the same offline-safety reason, and it makes
  the test suite depend on GitHub being up.

## Consequences
The schemas are frozen at a named ref and refreshing them is a deliberate manual act: replace
the body below the header, keep the header truthful. Deletion is equally cheap —
`rm -r config/crd/vendor` and drop `CRDDirectoryPaths` entry #2. The wiring **fails closed,
proven by negative control**: with the `CRDDirectoryPaths` edit stashed, all three vendored-CRD
subtests failed with `no matches for kind …` rather than silently passing. `api/v1alpha1`'s own
`TestMain` deliberately does *not* load the vendored CRDs — that package tests bosun's schema
only, and widening its control plane would blur which API server rejected what.
