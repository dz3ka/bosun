# Bosun

*A Kubernetes operator and internal developer platform in miniature — opinionated
CRDs and a golden path that turn "I want this environment" into a reconciled,
observable reality. Written in Go.*

[![CI](https://github.com/dz3ka/bosun/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/dz3ka/bosun/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

> ⚠️ **Not a supported operator.** Bosun targets a **local kind cluster** and
> runs **no production traffic** — do not install it on a cluster you care
> about. It exists to demonstrate platform-engineering practice: CRD design,
> level-triggered reconciliation, GitOps delivery, and honest operational docs.

## Status

**Feature-complete.** Bosun takes a three-field `ManagedApp` from
`kubectl apply` to a reconciled Deployment, Service and four observability
objects, all owned per-field via server-side apply; composes apps, a
CloudNativePG database and Redpanda topics into a `PaymentStack`; expires a
`PreviewEnvironment` on a TTL; is delivered per environment from this
repository via kustomize overlays and an Argo CD app-of-apps; and proves
convergence with a chaos conformance suite and a one-command full-ecosystem
demo, both run against real kind clusters.

## Features

- **Controller + status**: Deployment and Service reconciled
  level-triggered, `Ready`/`Progressing` conditions and Events on the CR.
- **Server-side apply**: per-field ownership under the field manager
  `bosun-managedapp-controller`; everything unclaimed survives every reconcile,
  and the Service port list is claimed exclusively via a `$patch: replace`
  prune — the one write apply cannot express.
- **Finalizer teardown**: deletion blocks on bosun's own finalizer while
  it tears owned objects down observably, instead of leaving them to the GC.
- **`PaymentStack` composition**: apps + CloudNativePG `Cluster` +
  Redpanda `Topic`s, third-party children watched only where the cluster
  serves their CRDs — a bare cluster still boots.
- **GitOps delivery + secrets as references**: base + dev/stage
  overlays, app-of-apps, one-line image promotion; an External Secrets pair
  holding references and no credential — rendered and admitted in envtest,
  synced by nothing.
- **Preview environments**: a `PaymentStack` that expires on a TTL,
  templated per pull request by a reusable CI workflow.
- **Observability golden path**: every `ManagedApp` owns a
  `ServiceMonitor`, SLO burn-rate alerts, an OpenTelemetry collector sidecar
  config and a generated Grafana dashboard.
- **Reliability evidence**: an eleven-scenario chaos suite with the
  manager race-built and `SIGKILL`ed mid-reconcile, and `make demo` — a fresh
  cluster to an observable stack in under five measured minutes.

Two properties shape everything and are worth knowing up front. The loop is
**level-triggered with no periodic resync anywhere** — four owned kinds are
watched by nothing, so one deleted out of band stays deleted until the parent
reconciles for an unrelated reason. And **missing optional CRDs are skipped,
not failed** — a `ManagedApp` reaches `Ready=True` on a bare kind cluster; a
`PaymentStack` does not, because its database and topics need their operators.

See [`docs/architecture.md`](docs/architecture.md) for the C4 diagrams and the
field-by-field ownership contract, [`docs/adr/`](docs/adr/) for the decision
records, and [`docs/capstone.md`](docs/capstone.md) for the [PRD §9](PRD.md#9-success-metrics) verdicts —
including, explicitly, what this repository does **not** do.

## Architecture at a glance

One Go module, kubebuilder layout, group `platform.bosun.dev/v1alpha1`. Three
CRDs, three reconcilers in one package. The `ManagedApp` spec is deliberately
three fields — `image`, `replicas`, `port` — because a field the operator would
only store is a promise it does not keep.

| Path | Status | Purpose |
|------|--------|---------|
| `api/v1alpha1/` | present | `ManagedApp`, `PaymentStack` and `PreviewEnvironment` types, validation, generated deepcopy |
| `cmd/` | present | manager binary + `preview-manifest`, the cluster-free per-PR renderer |
| `config/crd/` | present | generated CRD manifest + overlay applied by `make dev-install`; `vendor/` holds third-party CRDs for envtest only |
| `config/gitops/` | present | GitOps delivery: base, `envs/dev` + `envs/stage` overlays, Argo CD app-of-apps, unsynced secrets root |
| `config/demo/` | present | the `make demo` inputs: one `PaymentStack`, a Redpanda cluster, kube-prometheus-stack values |
| `internal/controller/` | present | the three reconcilers: server-side apply, conditions, events, teardown |
| `internal/chaos/` | present | chaos conformance suite behind `//go:build chaos`, against a kind cluster of its own |
| `hack/` | present | six scripts: two cluster-free (render gate, promotion), four that stand up kind clusters |
| `docs/learning/` | present | Go/Kubernetes design notes, per subsystem |
| `cmd/bosunctl/` | *not built* | operator CLI — out of scope, with its reasons in [`docs/capstone.md`](docs/capstone.md) |

Logging is `log/slog` bridged into logr
([ADR-0004](docs/adr/0004-slog-bridged-into-logr.md)); developer tooling is
pinned by go.mod `tool` directives, so `make build` and `make lint` need
nothing on `PATH` but the Go toolchain
([ADR-0003](docs/adr/0003-go-tool-directives-for-tooling.md)).

## Quickstart

**Prerequisites:** Go 1.26+, `make`, `kind`, `kubectl`, and a container engine
(rootless podman works; the Makefile exports `KIND_EXPERIMENTAL_PROVIDER=podman`
itself). Everything else is fetched from the module on first use.

```bash
# 1. Create the local kind cluster (measured: ~46 s on this host).
make dev-up

# 2. Install the CRDs into the current kubectl context.
make dev-install

# 3. Run the manager out-of-cluster, in the foreground (Ctrl-C to stop).
make dev-run
```

Before step 3, check no earlier manager still holds the ports — **by port, not
by name** (`make dev-run` is `go run ./cmd`, so `pkill -f 'go run ./cmd'` kills
only the wrapper while the compiled child keeps the ports):

```bash
ss -ltnp | grep -E ':8080|:8081'        # should print nothing; kill by PID if it does
```

With the manager running, from a second shell:

```bash
curl -sf localhost:8081/readyz                                   # readiness
kubectl apply -f config/samples/platform_v1alpha1_managedapp.yaml
kubectl get managedapp managedapp-sample                          # -> READY True
kubectl describe managedapp managedapp-sample                     # conditions + events
kubectl delete deploy managedapp-sample && kubectl get deploy     # rebuilt: level-triggered
kubectl delete managedapp managedapp-sample                       # blocks on the finalizer
make dev-down
```

Validation (`image` non-empty, `replicas` non-negative, `port` in 1–65535) and
defaulting are the API server's, not the operator's. A bare cluster needs no
third-party CRDs for any of this, including the `PaymentStack` controller —
its CNPG/Redpanda children are simply rejected until those operators' CRDs are
installed; the vendored copies under `config/crd/vendor/` are for envtest and
deliberately not installed by `make dev-install`
([ADR-0023](docs/adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)).
The metrics and health endpoints bind to `127.0.0.1` on purpose — the manager
runs out-of-cluster under your kubeconfig, and loopback is the access control.

The rest of the loop:

```bash
make test       # go test -race ./... with envtest assets fetched by setup-envtest
make lint       # golangci-lint (see .golangci.yml)
make vet build  # go vet ./... ; compile the manager into ./bin
make generate manifests  # regenerate deepcopy + CRD YAML (explicit; drift is a CI failure)
```

**`make lint` is only trustworthy on a cold cache** — golangci-lint's per-file
cache survives a linter-set change, so a warm cache can report `0 issues` on
code CI fails. Before believing a green local lint:

```bash
go tool golangci-lint cache clean && go tool golangci-lint run
```

## GitOps delivery

`config/gitops/` is what each environment runs, held in git: an
environment-neutral `base/`, `envs/dev` and `envs/stage` overlays adding only a
namespace and an image tag, and `argocd/` — a root app-of-apps that delivers
**only** the custom resources: not the operator, not the CRDs
([ADR-0030](docs/adr/0030-app-of-apps-manages-custom-resources-not-the-operator.md)).
The render gate is the check, in CI on every push and PR, no cluster needed:

```bash
make gitops-render      # renders all 5 kustomize roots; fails on errors and on zero-doc renders
```

Promotion is one rewritten line, reviewed as a diff:

```bash
hack/promote-image.sh stage nginx 1.29-alpine
git diff config/gitops/envs/stage/kustomization.yaml   # must be exactly one line
```

**A promotion is a git commit and never a cluster write** — the script has no
kubectl and no kubeconfig; the cluster catches up when Argo syncs
(automatically in dev, on request in stage). Dev sitting on a newer tag than
stage is the steady state, not drift. There is no bosun image anywhere in this:
the repo has no `Dockerfile`, and what a promotion moves is the workload image
inside the CRs.

Nothing under `config/gitops/` contains a Secret or any credential — including
`config/gitops/secrets/`, an External Secrets pair holding only *references*
(ADR-0034 records the choice over SOPS+age). The app-of-apps live acceptance
and the secret rotation procedure are written down in
[`docs/runbooks.md`](docs/runbooks.md) — both clearly labelled **DOCUMENTED,
NOT RUN**, since no Argo CD and no Vault exist on this host.

## Preview environments

A `PreviewEnvironment` is a `PaymentStack` that expires: CI renders one per
pull request from a checked-in template, applies it straight at the API server
(never committed to gitops — under `selfHeal` it would be recreated the instant
the TTL deleted it, [ADR-0040](docs/adr/0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md)),
and the operator deletes it when the TTL runs out.

`.github/workflows/preview-environment.yml` is a **reusable** workflow; another
repository's pull-request job calls it:

```yaml
jobs:
  preview:
    uses: dz3ka/bosun/.github/workflows/preview-environment.yml@main
    with:
      pull-request-number: ${{ github.event.pull_request.number }}
      head-sha: ${{ github.event.pull_request.head.sha }}
      template-path: config/samples/platform_v1alpha1_paymentstack.yaml  # in *your* checkout
      namespace: previews
      ttl-minutes: 60                    # optional, default 60
      images: nginx=1.29-alpine          # optional
    secrets:
      kubeconfig: ${{ secrets.PREVIEW_KUBECONFIG }}
```

The environment name is derived from the repository and PR number, so a second
push is an *update*. Caveats a caller should know: the workflow checks out
`dz3ka/bosun` (hardcoded of necessity — bosun must be public for a caller's
token), `kubectl` must already be on the runner, fork PRs fail at the apply
(their `secrets.kubeconfig` is empty), and **teardown is TTL-only** — closing
the PR deletes nothing. The same bytes run locally via `hack/preview-up.sh`.

The mechanism is proven live:

```bash
make preview-e2e     # its own kind cluster, deleted on exit; minutes, not seconds
```

It runs a real three-minute TTL out (the environment and its child stack delete
themselves, an `Expired` event left behind), proves a foreign `PaymentStack`
at the derived child name is **refused, not adopted**
([ADR-0037](docs/adr/0037-the-preview-environments-stack-is-never-adopted.md)),
and proves a `ManagedApp` owns its four observability objects on a cluster
that serves their kinds.

## Chaos conformance suite

A Go test package behind a `chaos` build tag
([ADR-0060](docs/adr/0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md))
that drives the operator through failures on a cluster of its own, the manager
built under the **race detector**:

```bash
make chaos-e2e       # its own kind cluster, deleted on exit; ~1m25s measured
```

Eleven scenarios: owned objects deleted under a running manager, a foreign
apply mutating an owned field, children deleted under their parents, the
manager `SIGKILL`ed mid-reconcile, deletion repaired by the startup LIST, and
the four unwatched kinds deleted together. Measured: watched children back in
**~1–2 s** against a 120 s budget, child CRs in **1–2 s** against 180 s, no
`DATA RACE` in any manager log. The known limit — the four kinds nothing
watches stay deleted until the parent is touched — is encoded as **positive
conformance cases**, so a future watch that closes the gap fails the test and
announces itself ([ADR-0055](docs/adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)).

## Demo

The capstone ([PRD §9](PRD.md#9-success-metrics)'s first success metric), and the only thing in this
repository that installs somebody else's operators. One command takes a machine
with no cluster to a `PaymentStack` on a real CloudNativePG database and a real
Redpanda broker, with Prometheus scraping both apps and Grafana serving the
dashboards bosun generated — zero manual steps:

```bash
make demo            # its own kind cluster, left running on success; 4m22s–4m30s measured
make demo-down       # delete the cluster and bin/demo/
```

Two extra prerequisites, both demo-only: `helm` and `jq`. It Helm-installs
kube-prometheus-stack, CloudNativePG and the Redpanda operator at pinned
versions, then asserts three things: the stack reports **`Ready=True`** (read
off the API server — nothing in the script writes a status), Prometheus answers
`up == 1` for both apps with the generated rule groups loaded, and Grafana
serves each dashboard by the uid the controller generated. The run fails past
**900 s** and prints its elapsed time on every exit path; a passing run leaves
the cluster up (the cluster is the deliverable), a failing run deletes it. The
two "services" are `prom/node-exporter:v1.9.1` stand-ins — `ManagedAppSpec`
carries no `args` or `command`, so only an image serving Prometheus exposition
on its default port can be scraped at all.

## SLO burn-rate alerts

Every `ManagedApp` owns a `PrometheusRule` carrying two multi-window burn-rate
alerts against a **99.5% availability objective**, in the Google SRE workbook's
standard shape: `BosunManagedAppErrorBudgetFastBurn` (`severity: page`) fires
at over **14.4×** burn on *both* the 1h and 5m windows;
`BosunManagedAppErrorBudgetSlowBurn` (`severity: ticket`) at over **3×** on
*both* the 1d and 2h windows. Both are built from
`up{namespace=…, service=…}` — *target up*, not request success, because a
`ManagedApp` emits no request metrics for bosun to divide.

**Nothing routes these alerts** — there is no Alertmanager here, so a firing
alert is visible in a Prometheus UI and nowhere else. This section is the
`runbook_url` both rules point at, and the runbook is: the target stopped
answering `/metrics` on the port the `ManagedApp` publishes — look at the
Deployment, then the Service, both owned by the same CR. First query:
`up{namespace="<namespace>", service="<name>"}` — a `0` means scraped and
down; no series at all means nothing is scraping it, which is a
`ServiceMonitor` question rather than an outage. Escalation is out of band:
with nothing here routing anything, it is whoever owns the cluster.

## Repository layout

```
Makefile        build / codegen / test / lint / dev-cluster / e2e / demo targets
go.mod          module + pinned tool directives
api/v1alpha1/   the three CRD types, scheme, generated deepcopy, tests
cmd/            main.go (manager) + preview-manifest/ (cluster-free renderer)
config/
  crd/          generated manifest + overlay; vendor/ holds envtest-only third-party CRDs
  gitops/       base, envs/dev + envs/stage, argocd/ app-of-apps, secrets/ (unsynced)
  samples/      example ManagedApp
  demo/         the PaymentStack and Helm values `make demo` applies
internal/
  controller/   the three reconcilers, owned-object builders, condition derivation
  preview/      the PreviewEnvironment renderer (cluster-free)
  chaos/        the conformance suite, behind //go:build chaos
hack/           gitops-render.sh, promote-image.sh, preview-up.sh, preview-e2e.sh,
                chaos-e2e.sh, demo.sh
docs/
  architecture.md  C4 diagrams + the field-by-field ownership contract
  capstone.md      PRD §9 verdicts and what is deliberately not built
  runbooks.md      app-of-apps acceptance + secret rotation (DOCUMENTED, NOT RUN)
  adr/             architecture decision records
  learning/        Go/Kubernetes design notes, per subsystem
.github/workflows/  CI + preview-environment.yml (reusable per-PR preview)
```

## Scope & limitations

**Feature-complete for its stated scope.** What is deliberately *not* built — no
operator image or RBAC, no `Degraded` condition, no NetworkPolicies, no HPA/PDB,
no Terraform, no cosign, no `v1beta1` — is inventoried with its reasons and
re-open triggers in [`docs/capstone.md`](docs/capstone.md).

## License

[MIT](LICENSE).
