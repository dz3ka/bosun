# ADR-0002: Tests are stdlib `testing`; the Ginkgo/Gomega scaffold is deleted

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context

`kubebuilder init` scaffolds its test suites on Ginkgo and Gomega — a
`RunSpecs`/`BeforeSuite` bootstrap with `Describe`/`It` blocks and `Expect(...)`
matchers. That is the controller-runtime community's default and the envtest
documentation is written in it, so the path of least resistance is to keep it.
The rest of this portfolio does not: the house convention is stdlib `testing`
with table-driven subtests, no testify, and no BDD runner. Following it here is
only defensible if it costs nothing — and the open question was whether envtest
*needs* Ginkgo, since the scaffold couples them and `BeforeSuite` is where the
control plane is normally started.

It does not. A stdlib `TestMain` owns an `envtest.Environment` directly: start
the control plane, build a client, run `m.Run()`, stop it. Verified before this
was recorded — the suite starts a real kube-apiserver and etcd, exercises
defaulting, round-tripping and schema rejection, and passes under `-race` in
6.5 s.

## Decision

All tests are stdlib `testing`. The Ginkgo/Gomega scaffold is deleted, along with
`test/` and its e2e bootstrap. `TestMain` owns the envtest control plane's
lifetime, delegating to a `run(m)` helper so that `os.Exit` cannot skip the
deferred `env.Stop()` and leak etcd and kube-apiserver processes.

## Alternatives considered

- **Keep Ginkgo for envtest, stdlib elsewhere.** Rejected: two test idioms in one
  small module, and the split would fall exactly where the interesting tests are.
- **Keep Ginkgo everywhere.** Rejected: it makes this repo the odd one out for no
  capability gained, and BDD phrasing buys nothing over a table of subtests when
  the assertion is "the API server stored X".
- **Skip envtest, assert against Go structs.** Rejected: the behaviour under test
  — defaulting and validation from kubebuilder markers — lives in the CRD schema
  the API server enforces. A struct-level test would assert nothing real.

## Consequences

Test failures read as `go test` output with no runner in between, and
`t.Context()`, `t.Run` and `t.Helper` are used directly. Ginkgo and Gomega are
not direct requires; `github.com/nunnatsa/ginkgolinter` remains **indirect**
because golangci-lint bundles it, which is expected and harmless — it is a linter
binary's dependency, not this module's, and it finds nothing to lint.

`go test ./...` stays green without envtest assets: `TestMain` treats an unset
`KUBEBUILDER_ASSETS` as "no control plane" and the API-server-backed cases skip
rather than fail. `make test` sets it via `setup-envtest` (ADR-0003). The risk
that buys is a silent skip, which is why each skip message carries the remedy
rather than a bare reason.
