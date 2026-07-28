# ADR-0003: Developer tooling via go.mod `tool` directives, with one named exception

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context

`kubebuilder init` ships its own tool management: a `bin/` directory, version
variables at the top of the Makefile, and a `$(LOCALBIN)/tool-$(VERSION)`
download-and-symlink dance for controller-gen, kustomize, golangci-lint and
setup-envtest. It predates Go 1.24's `tool` directive, which does the same job in
`go.mod` — versions resolved by the module graph, `go.sum`-verified, invoked as
`go tool <name>`. Two mechanisms for pinning the same four binaries is one too
many, and they disagree silently: the Makefile variable and the module graph can
drift apart, and only one is checked by `go mod verify`. The portfolio convention
is that a checkout plus the language toolchain is enough to build.

## Decision

Tooling is declared in go.mod `tool` directives and invoked as `go tool <name>`.
Three tools are declared, resolving through the module graph to controller-tools
v0.21.0 (controller-gen), golangci-lint v2.12.2, and setup-envtest v0.24.1 — the
last unpinned in the directive and resolved to the version matching
controller-runtime v0.24.1. The `bin/` downloader and its version variables are
deleted; `bin/` now holds only build output and envtest assets, is `.gitignore`d,
and is removed by `make clean`.

kustomize is deleted outright rather than moved: `kubectl` v1.36.3 embeds
kustomize v5.8.1, so `kubectl apply -k config/crd` needs no separate binary.

**The one exception is named on purpose.** envtest's *Kubernetes* binaries —
`etcd` and `kube-apiserver` — are not Go modules and cannot come from the module
graph. `make test` shells out to `go tool setup-envtest use $(ENVTEST_K8S_VERSION)
--bin-dir $(LOCALBIN) -p path` and exports the result as `KUBEBUILDER_ASSETS`.
The *downloader* is pinned by the module graph; the *assets* are pinned by
`ENVTEST_K8S_VERSION` in the Makefile, bumped alongside `k8s.io/api` so tests run
against the API server they compile for.

## Alternatives considered

- **Keep kubebuilder's `bin/` downloader.** Rejected: a second pinning mechanism
  that drifts from the module graph and is unverified by `go.sum`.
- **A `tools.go` file with blank imports.** Rejected: the pre-1.24 idiom `tool`
  directives exist to replace; it needs a build tag and still requires
  `go install` to produce a binary.
- **Keep kustomize as a fourth tool.** Rejected: `kubectl` embeds it, so the
  directive would pin a second copy of code that never runs.

## Consequences

A fresh checkout needs only the Go toolchain to run `build`, `generate`,
`manifests`, `vet` and `lint`, and a version bump is an ordinary dependency bump
reviewable in the diff. `make test` is the one target with a network-fetch step
that is not `go`'s own — worth knowing offline or on a locked-down runner.
`make dev-*` still needs `kind` and `kubectl` on `PATH`; those manage a cluster
rather than build the module, so they are prerequisites, not tools.
