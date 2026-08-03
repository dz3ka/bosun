# ADR-0060: The chaos suite is a Go package behind a `chaos` build tag, not a third bash script

- **Status:** Accepted · applies [ADR-0002](0002-stdlib-testing-no-ginkgo.md) · adds a tier above [ADR-0042](0042-the-ttl-and-the-adoption-refusal-are-proven-on-a-live-cluster.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
PRD F11 asks for failure injection on a real cluster, and this repository already had somewhere
obvious to put it: `hack/preview-e2e.sh`, 514 lines of bash that creates a kind cluster, runs the
manager out-of-cluster against it and asserts. A fourth scenario there would have cost no new
machinery at all.

Three properties of the thing being built made that the wrong host. **Independent findings:** ~14
scenarios must each report on their own, and `set -euo pipefail` — the discipline that makes the
existing scripts trustworthy — yields exactly one finding per run, so scenario 3 failing hides
scenarios 4 through 14. **Structured assertions:** S3 asserts on a `managedFields` entry's
`fieldsV1`, which in bash means `jq`, a binary used **nowhere** in `hack/`, `.github/` or the
`Makefile` today. **Conformance means the API:** a suite that keeps working after a field is renamed
out from under it is testing strings, not the operator; a Go suite importing
`platformv1alpha1` fails to *compile* on API drift, which is the strongest assertion available.

## Decision
`internal/chaos/`, a package of stdlib `testing` files behind **`//go:build chaos`**, with
`hack/chaos-e2e.sh` reduced to what a Go test cannot own — the cluster, the CRDs, and a `-race` build
of the manager. ADR-0002 already makes stdlib `testing` with table-driven subtests the house tier;
the unwatched-kinds conformance table (S6a–f) is that shape, and every scenario gets its own `t`.

**The tag is a mechanism, not a label, and the second half of this decision.** `make test` is
hardcoded `go test -race -count=1 ./...` with no argument passthrough, so a package that must never
run there cannot be excluded by a flag. Without the tag these files belong to no package `./...` can
see; with it, they cannot quietly do nothing. That second half is why the tag beat an environment
guard: `internal/controller/managedapp_envtest_test.go:149-154` **skips silently** when
`KUBEBUILDER_ASSETS` is unset, which is right for a package sharing a run with cluster-free ones and
wrong for a suite somebody asked for explicitly. `TestMain` therefore errors where that one skips —
proven by removing `bin/manager-race`, which exits 1 with a named error rather than reporting
success for having tested nothing.

## Alternatives considered
- **A fourth scenario in `hack/preview-e2e.sh`.** Rejected on the three properties above; the
  independent-findings one alone is fatal at fourteen scenarios.
- **A new bash script that does not `set -e`.** Rejected: it re-implements a test runner — result
  accumulation, per-scenario naming, a failure summary — in the language with the worst tools for it.
- **Adding `jq`.** Rejected as an unearned dependency (engineering standards: a new dependency is a
  design decision) bought to parse one field that Go already types.
- **A `t.Skip` behind an env var, no tag.** Rejected: it is exactly the envtest idiom that was
  deliberately not copied. A green `make test` that ran no scenario is the failure mode this suite
  exists to make impossible.
- **`-short`/`testing.Short()`.** Rejected for the same reason and one more: `make test` passes no
  flags at all, so the suite would run inside `./...` by default, cluster or no cluster.
- **Ginkgo, as kubebuilder scaffolds for e2e.** Rejected by ADR-0002, unchanged: nothing here needs
  a second test framework.

## Consequences
The suite is invisible to `make test` — the test counts stay at 109 / 17 / 15 — and visible to
`golangci-lint` only because `.golangci.yml` now lists `chaos` under `run.build-tags`. That listing
is load-bearing: without it, ~2k lines of test code lint clean by not being compiled. The price of
the tag is that `go build ./...`, editors and `gopls` also ignore the package until told otherwise,
so a rename in `internal/controller` can leave it broken until CI's `live-e2e` job runs it.

> **Re-open trigger:** a scenario that needs a cluster the script cannot create (a second node pool,
> a real CNPG operator), or the first time the tag hides a compile break long enough for someone to
> merge it.
