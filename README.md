# Bosun

*A Kubernetes operator and internal developer platform in miniature — opinionated
CRDs and a golden path that turn "I want this environment" into a reconciled,
observable reality. Written in Go.*

> ⚠️ **Portfolio & learning project.** Bosun is a Go-learning and portfolio
> project. It targets a **local kind cluster**, runs **no production traffic**,
> and is **not a supported operator** — do not install it on a cluster you care
> about. Its purpose is to demonstrate platform-engineering practice: CRD design,
> level-triggered reconciliation, GitOps delivery, and honest operational docs.

## Status

**M0 (API + scaffold) complete — there is no controller yet.** What ships is the
`ManagedApp` API and the machinery around it: the Go types with kubebuilder
validation markers, generated `DeepCopy` methods, scheme registration, the
generated CRD manifest, a sample custom resource, and a `cmd/main.go` that starts
a controller-runtime manager with **zero reconcilers registered**. Running the
manager therefore proves exactly one thing — that it reached the API server and
synced its cache, which is what `/readyz` reports — and nothing more. Nothing
watches `ManagedApp` objects and nothing is created in response to one.

That line is drawn on purpose rather than papered over with an empty `Reconcile`
that returns `ctrl.Result{}` ([ADR-0001](docs/adr/0001-m0-api-only-no-controller.md)).
The consequence is visible in the tree: there is no `Dockerfile`, no RBAC, and no
manager deployment config, because an operator with no controller needs no
ServiceAccount and no in-cluster identity.

The API is desired state only. `ManagedAppStatus` — `observedGeneration` plus
`Ready`/`Progressing`/`Degraded` conditions on a status subresource (PRD F4) —
arrives with the reconciler in M1, as does the `Port` spec field.

Behaviour is covered by stdlib `testing` against a real API server via `envtest`
([ADR-0002](docs/adr/0002-stdlib-testing-no-ginkgo.md)): defaulting, round-trip
fidelity, and schema rejection are asserted the way a client would see them, not
against Go structs.

See [`docs/adr/`](docs/adr/) for the decisions behind M0.

## Architecture at a glance

One Go module, kubebuilder layout, group `platform.bosun.dev/v1alpha1`. The
`ManagedApp` spec is deliberately two fields at M0 — `image` (required,
non-empty) and `replicas` (defaulted to `1`, explicit `0` preserved) — because a
field with no reconciler to honour it is a promise the operator does not keep.

| Path | Status | Purpose |
|------|--------|---------|
| `api/v1alpha1/` | present | `ManagedApp` types, validation markers, scheme registration, generated deepcopy |
| `cmd/` | present | manager binary: logging, scheme, metrics and health probes |
| `config/crd/` | present | generated CRD manifest + kustomize overlay applied by `make dev-install` |
| `config/samples/` | present | one `ManagedApp` that exercises server-side defaulting |
| `internal/controller/` | *planned (M1)* | `ManagedApp` reconciler: Deployment/Service, conditions |
| `internal/builders/` | *planned (M2)* | owned-object construction for server-side apply |
| `cmd/bosunctl/` | *planned (M6+)* | operator CLI: scaffold, render/dry-run, stack status |

Logging is `log/slog` bridged into logr rather than zap, so the JSON handler the
rest of the portfolio uses is the one controller-runtime logs through
([ADR-0004](docs/adr/0004-slog-bridged-into-logr.md)). Developer tooling —
controller-gen, golangci-lint, setup-envtest — is pinned by go.mod `tool`
directives, so `make build` and `make lint` need nothing on `PATH` but the Go
toolchain ([ADR-0003](docs/adr/0003-go-tool-directives-for-tooling.md)).

## Quickstart

**Prerequisites:** Go 1.26+, `make`, `kind`, `kubectl`, and a container engine.
This host runs **rootless podman 5.8.4 with no docker daemon**, and kind works
against it with no cgroup-delegation tuning; the Makefile exports
`KIND_EXPERIMENTAL_PROVIDER=podman` itself, so it is not something you have to
remember. Everything else — controller-gen, golangci-lint, setup-envtest — comes
from the module and is fetched on first use.

```bash
# 1. Create the local kind cluster (measured: ~46 s on this host).
make dev-up

# 2. Install the ManagedApp CRD into the current kubectl context.
make dev-install

# 3. Run the manager out-of-cluster, in the foreground (Ctrl-C to stop).
make dev-run
```

With the manager running, from a second shell:

```bash
# 4. Readiness: the manager reached the API server and synced its cache.
curl -sf localhost:8081/readyz          # -> ok

# 5. Metrics: controller-runtime's own instrumentation is already exported.
curl -s localhost:8080/metrics | grep controller_runtime_

# 6. Create a ManagedApp and read back what the API server stored.
kubectl apply -f config/samples/platform_v1alpha1_managedapp.yaml
kubectl get managedapp managedapp-sample -o yaml
```

Step 6 is where M0's scope becomes concrete: the object is accepted, `replicas`
comes back defaulted to `1` even though the sample omits it — and then nothing
happens, because there is no reconciler. An empty `image` or a negative
`replicas` is rejected by the API server, not by the operator.

```bash
# 7. Tear the cluster down.
make dev-down
```

Both endpoints bind to `127.0.0.1`, which is M0's access control: nothing off-host
can reach them, and filtering would need the RBAC an operator with no reconciler
does not ship. `--metrics-bind-address` and `--health-probe-bind-address` flags —
required before this ever runs in-cluster, where kubelet probes the pod IP —
land in M1, along with `--log-level`.

The rest of the loop:

```bash
make test       # go test -race ./... with envtest assets fetched by setup-envtest
make lint       # golangci-lint (see .golangci.yml)
make vet build  # go vet ./... ; compile the manager into ./bin
make generate   # regenerate DeepCopy methods
make manifests  # regenerate the CRD YAML from the API types
```

`generate` and `manifests` are deliberately *not* prerequisites of `build` or
`test`: generation is explicit, and generated-code drift is a CI failure rather
than something a local build silently repairs. There are 13 targets and no `help`
target — read the Makefile, it is short and each target carries a comment.

## Repository layout

```
Makefile        build / codegen / test / lint / dev-cluster targets
go.mod          module + pinned tool directives (controller-gen, golangci-lint, setup-envtest)
PROJECT         kubebuilder project metadata; retained so `kubebuilder create api` still works
api/
  v1alpha1/     ManagedApp types, scheme, generated deepcopy, tests
cmd/
  main.go       manager entrypoint (kubebuilder's enforced path for the main binary)
config/
  crd/bases/    generated CRD manifest
  crd/          kustomize overlay applied by `make dev-install`
  samples/      example ManagedApp custom resource
docs/
  adr/          architecture decision records
.github/
  workflows/    CI (build, vet, lint, codegen-drift, race tests)
```

`cmd/main.go` sits at the path the kubebuilder layout enforces rather than in a
per-binary `cmd/<name>/` directory as the sibling repos use: `kubebuilder create
api` in M1 writes into that layout, and a scaffolder that fights the tree is a
worse trade than one uncommon path.

## Roadmap

Milestone titles from PRD §8. Each milestone is one `/ship` cycle.

| Milestone | Scope |
|-----------|-------|
| **M0** ✅ | `ManagedApp` API, kind dev env, CI with envtest, first ADRs |
| **M1** | `ManagedApp` controller (Deployment/Service) with status conditions |
| **M2** | Server-side apply, owner refs, finalizers, ordered teardown |
| **M3** | `PaymentStack` composing ManagedApps + CloudNativePG + Redpanda topics |
| **M4** | GitOps (ArgoCD app-of-apps) + secrets (External Secrets Operator) |
| **M5** | Preview environments per PR + TTL garbage collection |
| **M6** | Observability golden path (auto dashboards, SLO burn-rate alerts) |
| **M7** | Chaos/e2e conformance suite + full-ecosystem demo + capstone writeup |

## License

[MIT](LICENSE).
