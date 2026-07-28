# ADR-0006: M1 runs out-of-cluster, so there is no RBAC and no deployment config

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context
ADR-0001 deleted `config/{manager,rbac,default,…}` and the `Dockerfile` because an
operator with no controller needs no in-cluster identity. M1 adds the controller —
the thing those artefacts describe — so the question re-opens. kubebuilder's idiom
is `+kubebuilder:rbac` markers on `Reconcile` feeding a generated
`config/rbac/role.yaml`. But M1's run target is still `make dev-run`: the manager
runs on the developer's machine against kind, as the developer's kubeconfig user.

## Decision
M1 keeps the out-of-cluster run target. No `Dockerfile`, no `config/manager`, no
`config/rbac`, no `make deploy`, and no RBAC markers on `ManagedAppReconciler`.
Out-of-cluster means there is no in-cluster identity to describe, so generated
RBAC would be exactly the unused `role.yaml` ADR-0001 deleted. The trigger to add
all of it is the first in-cluster deployment, M2+.

## Alternatives considered
- **Markers as documentation of intended permissions.** Rejected: a comment no tool
  reads and no cluster enforces — dead code that drifts silently.
- **Extend `make manifests` with an `rbac:roleName` path.** Rejected: it resurrects
  `config/rbac` to serve a run mode that does not exist yet.

## Consequences
**This supersedes ADR-0001's M1 clause.** ADR-0001 called restoring
`--metrics-bind-address`/`--health-probe-bind-address` as flags "M1 work". It did
not happen: the `127.0.0.1` consts in `cmd/main.go` stay and the flag conversion
moves to M2+, because out-of-cluster has no kubelet probing a pod IP, so nothing
yet forces a flag. The price is that the reconciler runs with the developer's
permissions — no RBAC mistake can surface before M2, so the first in-cluster run
is an untested access path, not a packaging step.
