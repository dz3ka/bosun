# Capstone — what M0 through M7b add up to

Twelve milestones, M0 through M7b, produced one Go module: three CRDs in
`api/v1alpha1/` — `ManagedApp`, `PaymentStack`, `PreviewEnvironment` — and three
reconcilers in the one package `internal/controller/`. The `ManagedApp` spec is
still three fields, `image`, `replicas` and `port`, because the API grew a field
only at the milestone that honoured it: a field the operator would merely store
is a promise it does not keep, and `Degraded` never arrived at all for the same
reason, since nothing here reads the Deployment condition that would justify it.
The operator installs nothing: `hack/demo.sh` Helm-installs three other
operators as prerequisites and is the only thing in the tree that installs
anybody
([ADR-0062](adr/0062-the-demo-installs-three-operators-as-prerequisites-in-a-load-bearing-order.md)).

## What PRD §9 asked for, and what it got

| PRD §9 metric | Verdict | Evidence |
|---|---|---|
| Fresh kind cluster → `make demo` → working, observable stack in ≤ 15 minutes, no manual steps | **Met** | Measured at 4m22s–4m30s against a ceiling `hack/demo.sh` asserts at **900 s** and fails past. The run installs three operators, applies `config/demo/paymentstack.yaml`, then asserts `Ready=True` on the stack, Prometheus answering `up == 1` for both apps with the generated rule groups loaded, and Grafana serving each dashboard by the uid the controller wrote. |
| Chaos suite green: a deleted *watched* owned resource converges to `Ready` within 2 minutes | **Met, with the exception written down as a test** | Eleven scenarios on a kind cluster of their own, manager built under the race detector: watched children back in **~1–2 s** against a 120 s budget, child custom resources in **1–2 s** against 180 s, and no `DATA RACE` in any of the seven manager logs. The four kinds nothing watches are asserted against their real contract instead of against convergence — still absent through a 10 s quiet window, back within 30 s once the parent is touched ([ADR-0055](adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)). |
| A PR to payment-rail produces a preview environment automatically; closing the PR removes it completely | **Partially met — and both halves fall short** | No repository is wired to this operator: `payment-rail` exists in this tree only as an app name in `config/demo/paymentstack.yaml`, and `.github/workflows/preview-environment.yml` has never been called by a caller repository. Teardown is TTL-only — closing or merging the pull request deletes nothing, the deadline does. What *is* proven is the mechanism, generically: `make preview-e2e` runs a one-minute TTL out on a real cluster and watches the environment and its child stack delete themselves. |
| ≥ 8 ADRs, runbooks, C4 diagrams and a `docs/learning/` journal; repo reads as a platform team's reference implementation | **Met** | **75** ADRs in `docs/adr/`, **13** milestone lessons plus an `INDEX.md` in `docs/learning/`, the three C4 diagrams in [`docs/architecture.md`](architecture.md), and three runbooks: the app-of-apps acceptance and the secret rotation in [`docs/runbooks.md`](runbooks.md), both labelled DOCUMENTED, NOT RUN, plus the README's burn-rate section that is the `runbook_url` both alert rules point at. |

The preview row is the one to read twice: it is the metric this repository did
not close. The reusable workflow, `cmd/preview-manifest`, `hack/preview-up.sh`
and `hack/preview-e2e.sh` are all real and all exercised — the last on a live
cluster against a real minute of wall clock — but exercised by this repository
against itself, so the per-PR flow is proven in the abstract and never end to
end. Closing it takes one thing: a pull-request job in one real repository
calling `dz3ka/bosun/.github/workflows/preview-environment.yml` with a
kubeconfig for a cluster that outlives the job. The metric's second half — the
PR closing removing the environment — takes more, since nothing here reacts to a
`closed` event; a TTL is a deadline, not a watch.

## Three decisions that shaped everything else

**The request body is the ownership claim.** M2 replaced read-modify-write with
server-side apply under the field manager `bosun-managedapp-controller`, so the
API server records field by field what bosun claims and everything unclaimed
survives every reconcile
([ADR-0013](adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md),
scoped by [ADR-0022](adr/0022-unstructured-apply-for-kinds-without-apply-configurations.md)
for the kinds with no apply-configuration types). It also bought the one
exception in the tree: `spec.ports` is a list-map, so apply alone cannot evict a
foreign port, and the exclusive claim needs a second write — a `$patch: replace`
prune — plus a permanently unnamed port to stay self-enforcing. The full
mechanics are in [`docs/architecture.md`](architecture.md).

**Level-triggered, with no periodic resync anywhere.** Nothing in this operator
asks for a timed requeue; a write converges because an event on the object wakes
the loop. The price is that an object nothing watches is not repaired until the
parent reconciles for an unrelated reason, which ADR-0055 named and paid
knowingly. `make demo` then disproved half of it on a real cluster: the CNPG
`Cluster` went Ready 33 s after the last thing that woke the loop, and the stack
sat at `Ready=False` with every child healthy. `PaymentStackReconciler` now owns
and watches the `Cluster` and the `Topic` wherever the cluster serves their CRDs
([ADR-0066](adr/0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md)),
which took the list of unwatched kinds from six to four.

**Composition over ownership.** A `PaymentStack` orchestrates other operators'
custom resources and installs none of them: third-party CRDs are vendored under
`config/crd/vendor/` for envtest and deliberately kept out of the kustomize
overlay ([ADR-0023](adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)).
That is why a `ManagedApp` still reaches `Ready=True` on a bare kind cluster and
why a `PaymentStack` does not.

## What this repository does not do

- **No image, no RBAC, no in-cluster deployment.** There is no `Dockerfile`; the
  manager runs out-of-cluster under the developer's own kubeconfig, so there is
  no in-cluster identity for a `Role` to grant
  ([ADR-0001](adr/0001-m0-api-only-no-controller.md),
  [ADR-0006](adr/0006-out-of-cluster-run-target-no-rbac-markers.md)).
- **Argo CD and secret rotation are rendered, not run.** Both are schema-checked
  — the app-of-apps by the render gate, the External Secrets pair by an API
  server in envtest — and neither has ever been executed.
- **No `Degraded` condition** ([ADR-0010](adr/0010-no-degraded-condition-in-m1.md)),
  and `cmd/bosunctl/` does not exist.
- **No NetworkPolicies, no mesh, no portal.** PRD §4's core flow has the
  operator creating NetworkPolicies and PRD §6 asks for them default-deny
  between stacks; the tree contains none. The mesh and the Backstage-style
  portal are PRD §3 non-goals.
- **No HPA and no PDB.** PRD F1 asks the `ManagedApp` controller to generate
  them beside the Deployment, Service and `ServiceMonitor`; it generates the
  three it was asked for and neither of these. An HPA appears in this tree only
  as a *foreign* writer of `spec.replicas` that server-side apply concedes to
  ([ADR-0013](adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)) —
  something bosun avoids fighting, never something it creates.
- **A `PaymentStack` composes no Redis.** PRD F2 lists it beside Postgres and
  the topics. M3b cut it deliberately and wrote down why — no operator chosen,
  no consumer, no signal to derive its readiness from
  ([ADR-0024](adr/0024-flat-app-list-with-deterministic-child-names.md)) —
  and no milestone since has re-opened it.
- **No Terraform.** PRD F10 asks for a bootstrap module for the managed cluster
  and its Argo CD install; there is no `.tf` file anywhere in the tree. Every
  cluster this repository has ever run against is a kind cluster a `hack/`
  script created.
- **Four owned kinds are watched by nothing,** and one deleted out of band stays
  deleted indefinitely — not slowly, indefinitely.
- **A `PaymentStack` never reaches `Ready` under `make preview-e2e` or
  `make chaos-e2e`,** because nothing on those clusters reconciles the CNPG
  `Cluster` or the `Topic`s its readiness folds in.
- **The demo's two "services" are `prom/node-exporter:v1.9.1` stand-ins,** not
  payment-rail and Tollgate: `ManagedAppSpec` carries no `args`, `env` or
  `command`, so only an image serving exposition on its default port is scrapable.
- **The performance NFR is exported and never measured.** PRD §6 asks for a
  reconcile-loop p99 under 500 ms and work-queue metrics, *verified via
  controller-runtime metrics in CI e2e*. controller-runtime serves those series
  on `127.0.0.1:8080` and the Quickstart tells a human to curl them, which is
  the whole of it: no job scrapes that endpoint, no test asserts a latency or a
  queue depth, and no p99 has been measured here. The only wall clock this
  repository asserts is the demo's 900-second ceiling.
- **Nothing is signed and there is no `v1beta1`.** PRD §6 asks for cosign in the
  promotion pipeline; `hack/promote-image.sh` rewrites a tag in an overlay and
  signs nothing, and `cosign` appears nowhere in this tree but the PRD. The same
  section's upgrade-safety requirement is equally untouched: `api/v1alpha1/` is
  the only version, there is no conversion-webhook stub — `config/crd/` says so
  in a comment rather than shipping one — and no v1alpha1 → v1beta1 path is
  written down anywhere.

## What a next milestone would take on, in order

Every item below is a re-open trigger already recorded somewhere in this tree,
not a new idea:

1. **Read `ProgressDeadlineExceeded` and raise `Degraded`** — the one named
   trigger for the condition PRD F4 asks for and M1 declined to guess at.
2. **Install a telemetry backend** and point the generated collector's pipeline
   at an OTLP endpoint instead of the debug exporter
   ([ADR-0052](adr/0052-no-new-managedapp-field-the-pipeline-exports-to-the-debug-exporter.md)).
3. **Wire one real repository to the preview workflow** — the only work that
   closes PRD §9's preview metric.
4. **Give the operator its own image, RBAC and in-cluster deployment**, which is
   what turns ADR-0001's deliberate absence into a supported thing.
5. **Claim the container-port list** the day a probe, a scraper or an HPA
   resolves a container port by name (ADR-0013).

This operator converges, and every claim in this repository is a number someone
measured or a file someone can open. It is not production ready, nothing here
routes an alert or serves real traffic, and where a metric fell short the row
above says so before it says anything else. That is the whole claim.
