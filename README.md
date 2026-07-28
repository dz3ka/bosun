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

**M1 (controller + status) complete — a `ManagedApp` now runs something.**
Applying one produces a Deployment and a Service the operator owns, and the CR
reports back what became of them: `observedGeneration` plus `Ready` and
`Progressing` conditions on the status subresource (PRD F4), with Events on the
transitions worth reading in `kubectl describe` — `Created` per owned object,
`Available` whenever it reaches its desired replicas, `ReconcileFailed` when a
write does not land. The `Port` spec field arrived with them, since a
Service has to publish something.

What "owns" means here is narrower than it sounds, and deliberately so. Bosun
asserts the fields it sets — the two `app.kubernetes.io` labels on each owned
object, `spec.replicas`, the selector and pod-template labels, the single
container's name, image and ports, and the Service's port, targetPort and
protocol — and puts those back whenever they drift. Fields it does not set are
left as it found them: a `command`, an `env` entry or a resource limit added to
the owned Deployment by hand survives every reconcile. Reverting those needs
per-field ownership, which is what server-side apply gives you and what M2 is
for; a hand-maintained list of fields to blank would be the wrong mechanism and
would be deleted again next milestone.

The loop is level-triggered rather than polled: `Owns()` watches the Deployment
and the Service and maps their events back to the owner, which is the signal a
`RequeueAfter` would otherwise be guessing at, so the controller never asks for a
timed requeue. Nor does it take a finalizer — owner references let the API
server's garbage collector remove the owned objects, and a deletion hook that
duplicates the platform's own cleanup is a hook that can only fail.

`Degraded`, listed in PRD F4 alongside `Ready` and `Progressing`, did not ship.
It is a statement about the *workload* — the rollout is not merely slow, it is
stuck — and M1 has no signal that tells those two apart: distinguishing them
needs the Deployment's own `ProgressDeadlineExceeded` condition, which nothing
here reads yet. That is the named trigger for adding `Degraded`; until it is
wired through, the condition could only be raised on guesswork or on facts
`Ready=False` already carries.

What is still absent is unchanged from M0 and still deliberate: no `Dockerfile`,
no RBAC, no manager deployment config
([ADR-0001](docs/adr/0001-m0-api-only-no-controller.md)). The manager's run
target is out-of-cluster, under the developer's own kubeconfig, so there is no
in-cluster identity for a `Role` to grant. Server-side apply, finalizers and
ordered teardown are M2's scope, not omissions.

Behaviour is covered by stdlib `testing`
([ADR-0002](docs/adr/0002-stdlib-testing-no-ginkgo.md)). The parts with no
control plane in them — what the owned objects should look like, what the
conditions should say — are tested as the pure functions they are; everything
else runs against a real API server via `envtest`, because defaulting, owner
references, the status subresource and resourceVersion churn are API-server
behaviour and asserting them against Go structs would prove nothing. envtest
starts etcd and kube-apiserver and nothing else, so no Deployment ever becomes
available on its own; the one test that needs an available one writes that
status itself.

See [`docs/adr/`](docs/adr/) for the decisions this tree rests on.

## Architecture at a glance

One Go module, kubebuilder layout, group `platform.bosun.dev/v1alpha1`. The
`ManagedApp` spec is deliberately three fields — `image` (required, non-empty),
`replicas` (defaulted to `1`, explicit `0` preserved) and `port` (defaulted to
`8080`, bounded to the TCP range) — and each one is there because the reconciler
reads it. A field the operator would only store is a promise it does not keep,
so the spec grows a field at the milestone that honours it, not before.

| Path | Status | Purpose |
|------|--------|---------|
| `api/v1alpha1/` | present | `ManagedApp` types, validation markers, scheme registration, generated deepcopy |
| `cmd/` | present | manager binary: logging, scheme, controller registration, metrics and health probes |
| `config/crd/` | present | generated CRD manifest + kustomize overlay applied by `make dev-install` |
| `config/samples/` | present | one `ManagedApp` that exercises server-side defaulting |
| `internal/controller/` | present | `ManagedApp` reconciler: owned Deployment/Service, Ready/Progressing conditions, events |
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

# 7. The reconciler's half: a Deployment and a Service named after the CR,
#    and Ready flipping to True once the rollout lands.
kubectl get deploy,svc managedapp-sample
kubectl get managedapp managedapp-sample        # -> READY True

# 8. The narration, where a human would look for it.
kubectl describe managedapp managedapp-sample   # conditions + Created/Available events

# 9. Level-triggered, not one-shot: delete an owned object and it is rebuilt.
kubectl delete deploy managedapp-sample
kubectl get deploy managedapp-sample            # recreated by the next reconcile
```

Step 6 is where the API's own behaviour is visible: the object is accepted and
`replicas` comes back defaulted to `1` even though the sample omits it. An empty
`image`, a negative `replicas` or a port outside 1-65535 is rejected by the API
server, not by the operator. Steps 7-9 are the operator's half — the Deployment
and Service carry an owner reference back to the CR, which is also why deleting
the `ManagedApp` takes them with it, with no finalizer involved.

```bash
# 10. Tear the cluster down.
make dev-down
```

Both endpoints bind to `127.0.0.1`, which is the access control: nothing off-host
can reach them, and an authn/authz filter would need RBAC that an operator with
no in-cluster identity has none of — the manager runs out-of-cluster, under the
kubeconfig of whoever typed `make dev-run`. The addresses stay compile-time
constants for the same reason. `--metrics-bind-address`,
`--health-probe-bind-address` and `--log-level` land in **M2+**, when the manager
first runs in a pod: that is the point where a kubelet has to probe a pod IP that
loopback cannot serve, and a flag nothing yet needs is wiring that only reads as
live. M1's run target being out-of-cluster is a deliberate choice, not a gap the
flags would close.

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
internal/
  controller/   ManagedApp reconciler, owned-object builders, condition derivation
docs/
  adr/          architecture decision records
.github/
  workflows/    CI (build, vet, lint, codegen-drift, race tests)
```

`cmd/main.go` sits at the path the kubebuilder layout enforces rather than in a
per-binary `cmd/<name>/` directory as the sibling repos use: `kubebuilder create
api` writes into that layout, and a scaffolder that fights the tree is a worse
trade than one uncommon path.

## Roadmap

Milestone titles from PRD §8. Each milestone is one `/ship` cycle.

| Milestone | Scope |
|-----------|-------|
| **M0** ✅ | `ManagedApp` API, kind dev env, CI with envtest, first ADRs |
| **M1** ✅ | `ManagedApp` controller (Deployment/Service) with status conditions |
| **M2** | Server-side apply, owner refs, finalizers, ordered teardown |
| **M3** | `PaymentStack` composing ManagedApps + CloudNativePG + Redpanda topics |
| **M4** | GitOps (ArgoCD app-of-apps) + secrets (External Secrets Operator) |
| **M5** | Preview environments per PR + TTL garbage collection |
| **M6** | Observability golden path (auto dashboards, SLO burn-rate alerts) |
| **M7** | Chaos/e2e conformance suite + full-ecosystem demo + capstone writeup |

## License

[MIT](LICENSE).
