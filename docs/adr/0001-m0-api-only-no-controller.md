# ADR-0001: M0 ships the API with no controller, and therefore no deployment config

- **Status:** Accepted · Superseded in part by [ADR-0006](0006-out-of-cluster-run-target-no-rbac-markers.md) (the M1 clause in Consequences)
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context

The PRD draws the line itself: M0's learning objectives are "code generation,
deepcopy, scheme/`runtime.Object` machinery"; the "reconcile loop model" belongs
to M1 (PRD §8). `kubebuilder init` does not respect that line — it scaffolds a
manager Deployment, RBAC, a Dockerfile, cert-manager and Prometheus overlays, and
a controller package, all of which describe an operator that reconciles
something. Shipping that with an empty `Reconcile` returning `ctrl.Result{}` is
precisely the "phase 2 stub" the engineering standards forbid, and it produces
config that is worse than absent: RBAC granting permissions nothing uses.

## Decision

M0 ships the `ManagedApp` API and nothing that reconciles it. `cmd/main.go`
starts a controller-runtime manager, registers the scheme, serves metrics and
health probes, and registers **zero** reconcilers. Every scaffolded artefact that
only makes sense once a controller exists was deleted rather than stubbed:
`config/{manager,default,rbac,prometheus,network-policy}`, `Dockerfile`,
`.dockerignore`, `test/`, `.devcontainer/`, `AGENTS.md`, `.custom-gcl.yml`.

Two files inside the surviving `config/crd` went with them.
`config/crd/kustomizeconfig.yaml` was deleted: it is a `nameReference`/
`varReference` map pointing at the conversion-webhook `Service` and the
cert-manager CA-injection annotation, and with `config/{default,webhook,
certmanager}` gone there is no patch to apply and no var to resolve — config that
can never be read. `config/crd/kustomization.yaml` was rewritten down to three
lines listing the one CRD base, for the same reason.

`PROJECT` is retained. It is kubebuilder's project metadata, not deployment
config, and `kubebuilder create api` in M1 reads it.

## Alternatives considered

- **Keep the scaffold, add an empty `Reconcile`.** Rejected: a no-op reconciler
  that logs and returns is indistinguishable from a broken one, and the standards
  name this shape directly.
- **Keep the config, delete only the controller.** Rejected: RBAC rules and a
  manager Deployment are claims about what the operator does. Untested and
  unexercised, they rot between M0 and M1 and get copied forward unread.
- **Delay M0 until the controller exists.** Rejected: it collapses two milestones
  and loses M0's generated-machinery learning objective.

## Consequences

The tree is honest at a glance: no Dockerfile means no image, no RBAC means no
in-cluster identity, and the only way to run the manager is out-of-cluster
against a kubeconfig (`make dev-run`).

The manager's flags go with it. `--leader-elect`, `--metrics-secure`, the
certificate paths and `--enable-http2` are all absent, because each configures
machinery M0 does not have — leader election coordinates reconcilers, and the
TLS/authn options guard endpoints reachable only through the Service and
ServiceAccount that were deleted. The metrics and probe addresses are `const` on
`127.0.0.1` instead: correct for out-of-cluster dev, wrong in-cluster where
kubelet probes the pod IP. Restoring them as flags is M1 work, tracked in the
README. M1 therefore reintroduces config sized to what the reconciler needs,
rather than inheriting a scaffold nobody re-read.

`cmd/main.go` keeps kubebuilder's log-and-`os.Exit(1)` idiom, a deliberate
deviation from the sibling repo `payment-rail`'s `run() error` plus wrapped
`fmt.Errorf` convention. Each of `main`'s four failure paths already logs a
distinct, operation-specific message, so nothing is swallowed; the usual argument
for `run() error` is that `os.Exit` skips deferred cleanup, and `main` has zero
defers; and a returned error chain would have to be printed by `main`, putting a
non-JSON line into the stream ADR-0004 promises is uniformly JSON. Revisit at the
first `defer` in `main` (metrics or trace provider shutdown, a pprof file) or the
first flag-parsing failure — both are expected in M1.
