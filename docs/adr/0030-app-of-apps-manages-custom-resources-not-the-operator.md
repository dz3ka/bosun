# ADR-0030: The app-of-apps delivers per-environment custom resources, and deliberately not the operator

- **Status:** Accepted
- **Date:** 2026-07-31
- **Deciders:** Bogdan Dzekic

## Context
M4a adds GitOps delivery: a root Argo CD `Application` (`config/gitops/argocd/root-app.yaml`)
pointing at a directory of per-environment children (`argocd/apps/`). The first question an
app-of-apps forces is what falls inside its boundary, and Argo CD's house answer is
"everything" — operator, CRDs and workloads all reconciled from git.

Bosun cannot give that answer cheaply. The manager still runs out-of-cluster under
`make dev-run`, and [ADR-0006](0006-out-of-cluster-run-target-no-rbac-markers.md) named the
trigger for changing that: *the first in-cluster deployment*. Firing it pulls in a
`Dockerfile`, `config/manager`, `config/rbac` and the RBAC markers 0006 refused, plus turning
`cmd/main.go`'s `127.0.0.1` constants into flags — work 0006 already deferred once and that
still has not happened. That is a milestone of its own, not a step inside a delivery milestone.

## Decision
The app-of-apps manages **per-environment custom resources and nothing else**. Its blast
radius is exactly two child `Application`s — `bosun-env-dev` and `bosun-env-stage` — each
delivering the `ManagedApp` and `PaymentStack` rendered from one `envs/` overlay into one
namespace. The operator is not deployed, packaged or referenced by any object in this tree.

Three shapes follow from that scope:

- **Two environments, `dev` and `stage`** (the PRD's spelling; not `staging`), both on
  `targetRevision: main`. Dev carries `syncPolicy.automated` with `prune` and `selfHeal`;
  stage carries no `automated` block at all. **That asymmetry is the semantic content of
  promotion** — dev's contract is "main is what is running", and stage moves only when a human
  syncs it, so Argo reporting stage `OutOfSync` *is* the ready-to-promote signal.
- **CRDs stay outside.** An `app-crds` Application was cut: CRDs are cluster-scoped and
  installed once by `make dev-install`, so syncing them here would split ownership of the
  control plane between Argo and make — inconsistently, since the operator is already outside
  Argo — and would add a CRD-before-CR ordering hazard that only sync waves paper over.
- **No `resources-finalizer.argocd.argoproj.io` on the root.** Evaluated and not taken: it
  turns `kubectl delete application bosun-root` into a cascade delete of both children and
  every workload they own. That is a blast-radius decision, not a default to inherit.

## Alternatives considered
- **Deliver the operator through Argo too.** Rejected: it fires ADR-0006's trigger as a side
  effect of a GitOps milestone, which is how a scoped step becomes an unscoped one.
- **A `prod` overlay alongside `dev` and `stage`.** Rejected: this repo is local-kind-only and
  runs no production traffic, so a prod overlay would name a `destination.server` that cannot
  exist and encode promotion rules nobody can execute. **Re-open trigger:** PRD F10 lands (a
  Terraform-provisioned managed cluster), or the repo ever targets a non-kind cluster.
- **A dedicated `AppProject` instead of `default`.** Rejected for M4a — see below.

## Consequences
**[ADR-0006](0006-out-of-cluster-run-target-no-rbac-markers.md) remains Accepted and
unamended.** Its trigger was evaluated here and deliberately left unfired; this ADR neither
supersedes nor narrows it. In-cluster operator packaging — image, RBAC, `config/manager`, flag
conversion — is named as a later milestone, and it is the milestone that will fire 0006.

The honest cost is that delivery is half-automated: a demo needs `make dev-run` in a terminal
beside a cluster Argo is syncing. The custom resources arrive from git; the thing that
reconciles them arrives from a laptop.

**Residual risk, stated rather than fixed:** all three Applications use `spec.project:
default`, so they inherit that project's unrestricted source and destination allowlists —
nothing stops a future Application in this tree from targeting any repo or any namespace. A
dedicated `AppProject` narrowing `sourceRepos` and `destinations` is out of scope for M4a and
is the natural first tightening when this tree stops being a single-owner demo.

Deleting the root Application leaves both children (and their workloads) running, by the
finalizer decision above. Cleaning up is therefore two deletes, not one — accepted, because
the failure mode it trades away is the unrecoverable one.
