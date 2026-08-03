# ADR-0046: Grafana dashboards are delivered by the controller, as an owned labelled ConfigMap

- **Status:** Accepted · extends [ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md) · leaves [ADR-0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md) untouched
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
PRD F8 wants a dashboard *per `ManagedApp`*, generated from that CR's spec, that dies with the CR.
Bosun has two delivery mechanisms — a git tree Argo CD syncs
([ADR-0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md)) and the reconcile loop —
and only one can produce an artifact whose existence and count are decided at runtime.

## Decision
The dashboard is an owned core-`v1` `ConfigMap`, applied from `ensureOwnedObjects` on the typed
apply-configuration path ([ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md)),
named `<app>-dashboard`, labelled `grafana_dashboard: "1"` (what a Grafana dashboard-loading sidecar
watches for), one controller owner reference, `data: {"<name>.json": <rendered>}`.

The name is suffixed rather than reusing `app.Name` as the Deployment and Service do: a ConfigMap at
the app's own name is the likeliest pre-existing collision in a namespace, and bosun applies with
`ForceOwnership` — it would seize it silently. **Nothing lands in `config/gitops/`.**

## Alternatives considered
- **A `config/gitops/dashboards/` tree, imitating ADR-0034's un-synced `secrets/`.** Rejected: static
  YAML cannot be per-CR, and nothing would ever delete the dashboard of a deleted app.
- **A Grafana Operator `GrafanaDashboard` CR.** Rejected: a vendored CRD
  ([ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)) and a second
  unstructured kind ([ADR-0022](0022-unstructured-apply-for-kinds-without-apply-configurations.md))
  for an artifact a labelled ConfigMap already delivers.

## Consequences
The artifact lands in the shape its consumer reads — the same test
[ADR-0053](0053-the-collector-config-lives-in-the-crs-spec-config.md) applies to the collector and
answers the opposite way. No Grafana runs here, so the ConfigMap is correct, owned, and read by
nobody until one is installed.
