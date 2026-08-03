# ADR-0063: Helm is a demo-only tool dependency, kept outside the module graph

- **Status:** Accepted · scopes [ADR-0003](0003-go-tool-directives-for-tooling.md) · supports [ADR-0062](0062-the-demo-installs-three-operators-as-prerequisites-in-a-load-bearing-order.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
[ADR-0062](0062-the-demo-installs-three-operators-as-prerequisites-in-a-load-bearing-order.md) makes
`hack/demo.sh` install three upstream charts, which means `make demo` needs `helm`. That is a new
binary for this repository, and [ADR-0003](0003-go-tool-directives-for-tooling.md) already settled how
binaries are acquired here: declared in go.mod `tool` directives, resolved by the module graph,
`go.sum`-verified, invoked as `go tool <name>` (`go.mod:274-278` — controller-gen, golangci-lint,
setup-envtest). Its stated ambition is the portfolio convention that *a checkout plus the language
toolchain is enough to build*, and it named exactly one exception: envtest's `etcd` and
`kube-apiserver` assets, which are not Go modules and cannot come from the module graph.

Helm is not that kind of exception. `helm.sh/helm/v3/cmd/helm` is an ordinary Go main package and a
`tool` directive for it would work. The question is what it would cost, and the answer is not about
the binary — it is about the graph. **A `tool` directive is a real module requirement**, so Helm's
entire dependency tree enters bosun's, and Helm depends on `k8s.io/client-go`, `k8s.io/apimachinery`
and friends at its own versions. Minimal version selection would then raise the Kubernetes libraries
the *controller* compiles against, to satisfy a binary one shell script runs three times. The exact
bumps were not measured, because the mechanism alone is disqualifying: a tool has no business moving
the versions of the API types the reconciler is written to.

## Decision
**Helm is an external prerequisite, checked at runtime and absent from go.mod.** `hack/demo.sh`
verifies it with the same fail-closed `command -v` as every other tool it needs
(`demo.sh:170-181`), and its message names the fix — `demo: helm not found on PATH (see
https://helm.sh/docs/intro/install/)` — because helm and `kind` are the two most likely to be
installed but missing from a non-interactive shell's PATH.

The dependency is scoped as narrowly as it can be stated: **demo-only**. Nothing else in this
repository uses Helm — not the build, not `make test`, not `preview-e2e`, not `chaos-e2e`, not the
GitOps layer, which renders with kustomize. The README says so where a reader meets it
(`README.md:684-686`: "Two prerequisites beyond the Quickstart's: `helm` and `jq`. Both are
demo-only"), and `Makefile:90` repeats it in the target's own `##` line. This follows the precedent
`kind`, `kubectl`, `curl` and `jq` already set: cluster-and-network tooling lives on the developer's
PATH, and the Go module graph is for what bosun compiles.

## Alternatives considered
- **A `tool helm.sh/helm/v3/cmd/helm` directive.** Rejected on the graph argument above. It is the
  option [ADR-0003](0003-go-tool-directives-for-tooling.md) would seem to mandate, which is why the
  scoping is written down rather than left as an omission.
- **Download a pinned helm binary into `bin/` from the Makefile.** Rejected: this is precisely the
  `$(LOCALBIN)/tool-$(VERSION)` download-and-symlink dance ADR-0003 deleted, re-introduced for one
  tool. It also adds a checksum policy and a per-OS/arch URL table to a repository that has neither.
- **Commit `helm template` output and apply it with `kubectl -k`.** Rejected: three charts render to
  tens of thousands of lines that go stale on the first pin bump, and the artifact under review would
  no longer be the chart the version number names. It also loses `--wait`, which is what makes each
  install step an assertion rather than a submission.
- **Run helm from a container image.** Rejected: it moves the dependency from `helm` to a working
  container runtime *plus* a kubeconfig mount into a rootless podman container, which is more moving
  parts than the thing it replaces.
- **Skip the chart installs when helm is missing and run a reduced demo.** Rejected on this
  repository's standing shell convention: a missing tool is an error, never a skip. A demo that
  quietly asserts less is the failure mode the whole script is built to avoid.

## Consequences
One target in this repository is no longer satisfied by a checkout plus the Go toolchain, and that is
now a recorded exception rather than a surprise at minute two of a four-minute run — the preflight
fails in the first second, before the budget clock means anything. Helm's version is deliberately
*not* pinned; the chart versions are
([ADR-0062](0062-the-demo-installs-three-operators-as-prerequisites-in-a-load-bearing-order.md)), and
those are what determine what gets installed. Any helm 3 that can `install --repo --version --wait`
is fine.

> **Re-open trigger:** a second consumer needs Helm — CI, or a non-demo target. A tool used once by
> one script is a prerequisite; a tool on the critical path of the build is a dependency, and would
> deserve the pinning question asked again.
