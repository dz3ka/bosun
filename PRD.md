# PRD — Bosun: Kubernetes Operator & Internal Developer Platform

| | |
|---|---|
| **Status** | v1.0 — implemented through M7c; see the README capstone for what was and was not delivered |
| **Language / stack** | Go 1.24+, kubebuilder/controller-runtime, Helm, ArgoCD, Terraform (bootstrap), OpenTelemetry/Prometheus/Grafana |
| **Repo** | `bosun` |
| **Portfolio role** | Platform-engineering / solutions-architect capstone; deployment backbone for payment-rail and Tollgate |
| **Learning role** | Advanced Go (controller-runtime, reconcile loops) + infrastructure-as-code discipline |

## 1. Problem statement

The portfolio's payment stack (payment-rail, Tollgate) involves multiple services, Postgres, Kafka/Redpanda, Redis, secrets, chain RPC configuration, and an observability stack. Deploying that by hand-written YAML is error-prone and demonstrates nothing. Real platform teams solve this with golden paths: a small set of custom resources and GitOps automation that turn "I want a payment stack in this environment" into a declarative, reconciled, observable reality.

Bosun is that platform in miniature: a Kubernetes operator exposing opinionated CRDs, plus the GitOps, secrets, and observability scaffolding around it. Its acceptance test is blunt: `kubectl apply -f demo/paymentstack.yaml` on a fresh cluster produces a working, observable payment-rail + Tollgate environment with zero manual steps.

## 2. Goals

1. Define and reconcile a `PaymentStack` CRD that provisions a complete environment: payment-rail services, Tollgate services, their datastores, topics, secrets wiring, network policies, and dashboards.
2. Define a generic `ManagedApp` CRD (image, resources, HTTP/gRPC probes, scaling hints) used by `PaymentStack` internally — the golden path for any future service.
3. Implement correct reconciliation: idempotent, level-triggered, status conditions per convention, finalizers for ordered teardown, exponential backoff on errors.
4. GitOps delivery: ArgoCD app-of-apps; environments (dev/stage) as directories; image promotion via PR.
5. Secrets: External Secrets Operator (or SOPS+age fallback) so no secret ever lands in Git; document the trade-off as an ADR.
6. Preview environments: a `PaymentStack` per pull request on the payment-rail repo, created and destroyed automatically.
7. Observability golden path: every `ManagedApp` automatically gets OTel collection, RED dashboards, and default SLO alert rules.

## 3. Non-goals (v1)

- Multi-cloud portability claims (target: local k3d/kind + one managed cluster, e.g. a small GKE/EKS spot cluster; Terraform bootstrap included but minimal).
- Multi-tenant hard isolation, service mesh, or policy engines (OPA/Kyverno) beyond NetworkPolicies — listed as documented future work.
- A web portal UI (Backstage-style). The "portal" is CRDs + `bosunctl` CLI + README golden paths.
- Operating real production traffic. This is a reference implementation with production-shaped practices.

## 4. Users and primary flows

**Persona A — Application developer** (the payment-rail/Tollgate repos): adds a 20-line `ManagedApp`/`PaymentStack` manifest, pushes a PR, gets a preview environment link and dashboards without touching Kubernetes internals.

**Persona B — Platform operator**: upgrades the operator, rotates secrets, adjusts environment defaults in one place, watches conditions/events for drift or failure.

Core flow: PR opened → CI builds images → preview `PaymentStack` applied → operator reconciles (creates namespaces, Postgres via CloudNativePG, Redpanda topics, Deployments, Services, NetworkPolicies, ExternalSecrets, ServiceMonitors, dashboards) → status becomes `Ready` → e2e smoke test runs against the preview → PR merge promotes via GitOps → preview garbage-collected by finalizer.

## 5. Functional requirements

| ID | Requirement | Priority |
|----|-------------|----------|
| F1 | `ManagedApp` CRD + controller: Deployment/Service/HPA/PDB/ServiceMonitor generation, probes, resource defaults, rollout status surfaced in conditions | P0 |
| F2 | `PaymentStack` CRD + controller: composes ManagedApps + Postgres (CloudNativePG) + Redpanda topics + Redis + config/secrets wiring for payment-rail and Tollgate | P0 |
| F3 | Reconciliation correctness: idempotent creates/updates via server-side apply, owner references, finalizers with ordered teardown (apps → topics → databases) | P0 |
| F4 | Status API: `Ready/Progressing/Degraded` conditions, observedGeneration handling, Kubernetes Events for every meaningful transition | P0 |
| F5 | GitOps: ArgoCD app-of-apps, env overlays (Kustomize), image promotion flow documented and scripted | P1 |
| F6 | Secrets: External Secrets Operator integration; nothing sensitive in Git; rotation runbook | P1 |
| F7 | Preview environments per PR via CI + `PaymentStack` templating; TTL-based garbage collection | P1 |
| F8 | Observability golden path: auto OTel sidecar/collector config, generated Grafana dashboards, default SLO burn-rate alerts per ManagedApp | P1 |
| F9 | `bosunctl` CLI: scaffold manifests, render/dry-run, environment diff, stack status | P2 |
| F10 | Terraform bootstrap module for the managed cluster + ArgoCD install | P2 |
| F11 | Conformance/e2e suite with envtest + kind: full PaymentStack lifecycle including failure injection (kill Postgres, delete a Deployment, verify self-heal) | P1 |

## 6. Non-functional requirements

- **Reconcile discipline**: no imperative one-shot logic; controllers must converge from any observed state; chaos test deletes owned resources and asserts convergence < 2 min for the *watched* ones, and the documented contract (deleted until the parent is next reconciled, ADR-0055) for the four kinds nothing watches (ADR-0066 moved the CNPG `Cluster` and the Redpanda `Topic` off that list).
- **Performance**: reconcile loop p99 < 500 ms without external waits; work-queue metrics exported; no hot-looping (verified via controller-runtime metrics in CI e2e).
- **Upgrade safety**: CRD versioning strategy documented (v1alpha1 → v1beta1 path with conversion webhook stub); operator upgrades must not orphan resources.
- **Security posture**: least-privilege RBAC per controller, NetworkPolicies default-deny between stacks, signed images (cosign) in the promotion pipeline — each with a short ADR.
- **Docs as a product**: golden-path tutorials ("deploy your first stack in 10 minutes"), runbooks (secret rotation, failed rollout), architecture C4 diagrams.

## 7. Architecture overview

Single Go module, kubebuilder layout: `api/` (CRD types), `internal/controller/` (ManagedApp, PaymentStack), `internal/builders` (object construction), `internal/conditions`, `cmd/bosunctl`. Dependencies deliberately boring and industry-standard: controller-runtime, CloudNativePG for Postgres, Redpanda operator or topic controller, External Secrets Operator, ArgoCD, kube-prometheus-stack.

Design tension to showcase (and write up): composing third-party operators vs. owning resources directly — `PaymentStack` orchestrates other operators' CRDs, which is exactly how real platforms are built.

ADR seeds: CRD granularity (one fat CRD vs. composition), server-side apply vs. create/update, secrets approach, preview-env lifecycle ownership (CI vs. controller), why level-triggered reconciliation.

## 8. Milestones (each = one /ship cycle; mentor lesson mandatory per milestone)

| # | Milestone | Key Go learning objectives |
|---|-----------|---------------------------|
| M0 | kubebuilder scaffold, kind/k3d dev env, CI with envtest, first ADRs | Code generation, deepcopy, scheme/runtime.Object machinery |
| M1 | `ManagedApp` controller (Deployment/Service) with conditions | Reconcile loop model, client-go caching/informers via controller-runtime, error semantics driving requeues |
| M2 | Server-side apply, owner refs, finalizers, ordered teardown | Structs vs. unstructured, apply-configuration types, defer patterns in teardown |
| M3 | `PaymentStack` composing ManagedApps + CloudNativePG + Redpanda topics | Composing external CRDs, watch mappings (`Owns`/`Watches`), cross-resource status aggregation |
| M4 | GitOps (ArgoCD app-of-apps) + secrets (ESO) | Declarative delivery discipline; minimal Go, maximal ADR writing |
| M5 | Preview environments per PR + TTL GC | Controller-driven lifecycle, time-based reconciliation, CI integration |
| M6 | Observability golden path (auto dashboards, SLO alerts) | Templating/generation, Prometheus rule generation, exemplars |
| M7 | Chaos/e2e conformance suite + full-ecosystem demo (payment-rail + Tollgate up via one manifest) + capstone writeup | envtest vs. kind trade-offs, failure injection, race detector on controllers |

## 9. Success metrics

- Fresh kind cluster → `make demo` → working payment-rail + Tollgate with dashboards in ≤ 15 minutes, no manual steps.
- Chaos suite green: deletion of a *watched* owned resource converges to `Ready` within 2 minutes; the four unwatched kinds (ADR-0055; ADR-0066 moved the CNPG `Cluster` and the Redpanda `Topic` off that list) are asserted against their real contract — absent until the parent reconciles again — rather than against convergence.
- A PR to payment-rail produces a preview environment automatically; closing the PR removes it completely.
- ≥ 8 ADRs, runbooks, C4 diagrams, and the mentor-generated `docs/learning/` journal; repo reads as a platform team's reference implementation.

## 10. Risks and open questions

- **Third-party operator churn** (CloudNativePG/Redpanda versions) → pin versions, renovate-bot config, compatibility matrix in docs.
- **Cloud cost** for the managed-cluster showcase → default to local kind; managed cluster is optional and torn down by Terraform destroy; document costs honestly.
- **Scope gravity** (mesh, Backstage, multi-tenancy) → non-goals are the contract; each rejected feature gets one paragraph in `docs/known-limitations.md` explaining the production path.
- Open: Redpanda operator vs. Strimzi (leaning Redpanda for dev-weight, ADR-0004); preview envs owned by CI or by a `PreviewEnvironment` CRD (leaning CRD — better story, ADR-0007).
