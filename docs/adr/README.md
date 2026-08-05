# Architecture Decision Records

Each ADR captures one decision a competent reviewer would ask "why?" about:
the context, the choice, the alternatives weighed, and the consequences. ADRs
are immutable once accepted — to change a decision, add a new ADR that
**supersedes** the old one (and mark the old one Superseded).

Numbering is sequential at creation (`NNNN-kebab-title.md`). Status is one of:
`Proposed` · `Accepted` · `Superseded by ADR-XXXX` · `Deprecated`.

> Note: the PRD sketches decision *seeds* with informal numbers (e.g. Redpanda
> vs Strimzi as "0004", preview-env ownership as "0007"). Numbers here are
> assigned when an ADR is actually written, so those decisions will take their
> numbers at the milestone whose code forces them (M3/M5), not before.

## Template

```markdown
# ADR-NNNN: <title>

- **Status:** Accepted
- **Date:** YYYY-MM-DD
- **Deciders:** <who>

## Context
<the forces at play: requirements, constraints, what makes this non-obvious>

## Decision
<the choice, stated plainly>

## Alternatives considered
<each rejected option and why it lost>

## Consequences
<what becomes easier, what becomes harder, follow-ups triggered>
```

## Index

| ADR | Title | Status |
|-----|-------|--------|
| [0001](0001-m0-api-only-no-controller.md) | M0 ships the API with no controller, and therefore no deployment config | Accepted · superseded in part by 0006 |
| [0002](0002-stdlib-testing-no-ginkgo.md) | Tests are stdlib `testing`; the Ginkgo/Gomega scaffold is deleted | Accepted |
| [0003](0003-go-tool-directives-for-tooling.md) | Developer tooling via go.mod `tool` directives, with one named exception | Accepted |
| [0004](0004-slog-bridged-into-logr.md) | Logging is `log/slog` bridged into logr, not zap | Accepted |
| [0005](0005-internal-controller-package-layout.md) | The reconciler lives in `internal/controller/`, not the PRD's `controllers/` | Accepted |
| [0006](0006-out-of-cluster-run-target-no-rbac-markers.md) | M1 runs out-of-cluster, so there is no RBAC and no deployment config | Accepted |
| [0007](0007-per-package-envtest-testmain.md) | Each envtest package owns its own control plane, with no shared testenv | Accepted |
| [0008](0008-conditions-derived-from-rollout-state.md) | `Ready` and `Progressing` are derived from rollout state, not object existence | Accepted · narrowed in part by 0035 |
| [0009](0009-createorupdate-now-server-side-apply-in-m2.md) | Owned objects use `CreateOrUpdate`; server-side apply waits for M2 | Superseded by 0013 |
| [0010](0010-no-degraded-condition-in-m1.md) | No `Degraded` condition in M1, deferred behind a named trigger | Accepted |
| [0011](0011-mid-phase-context-self-estimation.md) | The agent pipeline self-estimates context mid-phase rather than waiting for the guard | Accepted |
| [0012](0012-design-flaws-route-back-through-design.md) | A design-traced review finding goes back through design, never a hand-authored fix | Accepted |
| [0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md) | Owned objects are server-side applied, with an exclusive Service port claim | Accepted · supersedes 0009 |
| [0014](0014-status-stays-a-status-update-not-an-apply.md) | `ManagedApp.status` stays a `Status().Update`, not an apply | Accepted |
| [0015](0015-deferred-map-refresh-warns-in-the-artifact.md) | A deliberately deferred map refresh warns in the map itself, not in every brief | Accepted |
| [0016](0016-single-pass-teardown-behind-a-finalizer.md) | Teardown is a single pass, gated by a finalizer | Accepted · superseded for `PaymentStack` by 0026 |
| [0017](0017-teardown-is-reported-with-events-not-only-logs.md) | Teardown is reported with Events, including a Warning on its failure paths | Accepted |
| [0018](0018-finalizer-written-with-a-guarded-metadata-update.md) | The finalizer is written with a guarded metadata `Update`, a third write idiom | Accepted |
| [0019](0019-no-condition-and-no-status-write-while-terminating.md) | No condition and no status write while a `ManagedApp` is terminating | Accepted |
| [0020](0020-notfound-on-the-finalizer-add-is-swallowed-at-the-call-site.md) | A `NotFound` on the finalizer add is swallowed at the call site, not inside the helper | Accepted |
| [0021](0021-baseline-claims-are-verified-against-history.md) | A carried baseline or delta claim is verified against git history, not the current tree | Accepted |
| [0022](0022-unstructured-apply-for-kinds-without-apply-configurations.md) | Kinds with no generated apply configuration are applied unstructured | Accepted · scopes 0013 in part |
| [0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md) | Third-party CRDs are vendored verbatim, and deliberately kept out of the kustomize overlay | Accepted |
| [0024](0024-flat-app-list-with-deterministic-child-names.md) | A `PaymentStack` is a flat app list plus required database and messaging blocks, with derived child names | Accepted · amended in part by 0028 · narrowed in part by 0037 |
| [0025](0025-topic-object-names-keep-the-stack-prefix.md) | Topic object names keep the stack prefix; the Kafka name travels in `spec.overwriteTopicName` | Accepted |
| [0026](0026-two-phase-ordered-teardown-for-paymentstack.md) | `PaymentStack` teardown is two-phase and ordered, superseding ADR-0016 for this kind only | Accepted · supersedes 0016 for `PaymentStack` · narrowed in part by 0028 |
| [0027](0027-stack-status-is-two-state-conditions-and-no-counts.md) | `PaymentStack.status` is `observedGeneration` plus two-state conditions, and nothing else | Accepted |
| [0028](0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md) | Orphaned children are reaped from an owner-UID-scoped list, and only `ManagedApp`s | Accepted · amends 0024 in part · narrows 0026 in part |
| [0029](0029-name-uniqueness-by-cel-not-listtype-map.md) | Name uniqueness in a stack spec is a CEL rule, because declaration order is load-bearing | Accepted |
| [0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md) | The app-of-apps delivers per-environment custom resources, and deliberately not the operator | Accepted |
| [0031](0031-promotion-rewrites-workload-images-via-an-images-transformer.md) | Promotion rewrites workload images through a kustomize `images:` transformer over a CRD fieldSpec | Accepted · narrowed in part by 0040 |
| [0032](0032-adr-0029-holds-and-atomic-lists-are-not-patched.md) | ADR-0029's re-open trigger has not fired, and atomic lists may not be patched per entry | Accepted · confirms 0029 |
| [0033](0033-the-context-guard-warns-at-half-the-budget.md) | The context guard's warn tier fires at half the budget, not two-thirds | Accepted · extends 0011 |
| [0034](0034-eso-vs-sops-age.md) | Secrets arrive through External Secrets, not SOPS+age, and the pair ships un-synced | Accepted · confirms 0024's deferral · extends 0023 |
| [0035](0035-a-deadline-is-a-timer-not-a-watch.md) | A deadline is a timer, not a watch — `PreviewEnvironment` requeues on time and deletes itself at expiry | Accepted · narrows 0008 in part |
| [0036](0036-inline-paymentstackspec-template-and-a-ttl-in-whole-minutes.md) | A `PreviewEnvironment` carries a whole `PaymentStackSpec` inline, and a TTL in whole minutes | Accepted |
| [0037](0037-the-preview-environments-stack-is-never-adopted.md) | The preview environment's stack is named `<env>--stack`, and is never adopted | Accepted · narrows 0024 in part |
| [0038](0038-the-hard-tier-says-whether-a-warn-preceded-it.md) | The context guard's hard tier says whether a warn preceded it | Accepted · extends 0033 and 0011 |
| [0039](0039-a-map-cap-breach-escalates-at-the-third-refresh.md) | A codebase-map cap breach escalates to a trim work package at the third refresh | Accepted · amended in part by 0045 |
| [0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md) | A preview environment is applied directly by CI, and never committed to `config/gitops` | Accepted · narrows 0031 in part |
| [0041](0041-pull-request-identity-is-the-name-and-two-annotations.md) | A pull request's identity lives in the preview's name and two annotations, not in the CRD | Accepted · upholds 0036 |
| [0042](0042-the-ttl-and-the-adoption-refusal-are-proven-on-a-live-cluster.md) | Preview environments are verified in two tiers, and the second one is a live kind cluster | Accepted · confirms 0035 and 0037 live |
| [0043](0043-the-untrusted-checkout-is-never-an-ancestor-of-bosuns-module-root.md) | The untrusted checkout is never an ancestor of bosun's module root | Accepted |
| [0044](0044-the-render-disables-go-workspace-mode.md) | The render disables Go workspace mode | Accepted · extends 0043 |
| [0045](0045-the-map-cap-moves-to-575-lines.md) | The codebase-map cap moves to ~575 lines, and ADR-0039's mechanism is untouched | Accepted · amends 0039 in part · amended in part by 0067 |
| [0046](0046-dashboards-are-delivered-by-the-controller-as-an-owned-labelled-configmap.md) | Grafana dashboards are delivered by the controller, as an owned labelled ConfigMap | Accepted · extends 0013 |
| [0047](0047-managedapp-status-keeps-its-shape-because-the-new-objects-carry-none.md) | `ManagedApp.status` keeps its exact shape, because the four new objects carry no status | Accepted · upholds 0008 and 0010 |
| [0048](0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md) | A kind the cluster does not serve is success, on the apply and on the delete alike | Accepted |
| [0049](0049-the-sli-is-scrape-availability-with-two-multi-window-burn-rate-alerts.md) | The SLI is scrape availability, alerted on by two multi-window burn-rate rules | Accepted |
| [0050](0050-the-dashboard-is-rendered-by-a-json-round-trip-over-an-embedded-file.md) | The dashboard is rendered by a JSON round-trip over an embedded file, not by templating | Accepted |
| [0051](0051-the-collector-is-a-sidecar-the-otel-operator-injects.md) | The OTel collector is a sidecar the OpenTelemetry Operator injects, not a container bosun writes | Accepted |
| [0052](0052-no-new-managedapp-field-the-pipeline-exports-to-the-debug-exporter.md) | No new `ManagedApp` field — the collector pipeline exports to `debug` | Accepted |
| [0053](0053-the-collector-config-lives-in-the-crs-spec-config.md) | The collector config lives in `OpenTelemetryCollector.spec.config`, not a ConfigMap | Accepted · extends 0046 |
| [0054](0054-the-otel-half-adds-one-vendored-crd-applied-unstructured-and-unwatched.md) | The OTel half adds exactly one vendored CRD, applied unstructured and never watched | Accepted · applies 0022 and 0023 unchanged |
| [0055](0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md) | An owned object is pre-read only if the controller already `Owns()` it | Accepted · extends 0022 · Consequences amended by 0066 |
| [0056](0056-a-fact-you-author-into-a-brief-is-checked-like-a-fact-you-inherit.md) | A fact you author into a brief is checked like a fact you inherit | Accepted · extends 0021 |
| [0057](0057-the-hard-tiers-message-points-at-the-resolved-handoffs-directory.md) | The context guard's hard tier points at the resolved handoffs directory | Accepted · edits 0038's message · third decision on the hook tuned by 0033 |
| [0058](0058-the-house-adr-length-overrides-the-kits-generic-figure.md) | The house ADR length overrides the kit's generic ≤30-line figure | Accepted |
| [0059](0059-the-handoff-quotes-the-context-guard-firing-verbatim.md) | The handoff doc quotes the `[context-guard]` firing verbatim | Accepted · extends 0038 |
| [0060](0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md) | The chaos suite is a Go package behind a `chaos` build tag, not a third bash script | Accepted · applies 0002 · adds a tier above 0042 |
| [0061](0061-a-negative-assertion-settles-on-quiescence-not-readiness.md) | A negative assertion settles on quiescence, not on readiness | Accepted · constrains 0060 · reads on 0055 |
| [0062](0062-the-demo-installs-three-operators-as-prerequisites-in-a-load-bearing-order.md) | The demo installs three operators as prerequisites, in an order the apply path depends on | Accepted · extends 0023 · reads on 0048 |
| [0063](0063-helm-is-a-demo-only-tool-dependency-outside-the-module-graph.md) | Helm is a demo-only tool dependency, kept outside the module graph | Accepted · scopes 0003 |
| [0064](0064-the-demo-cluster-is-the-deliverable-so-it-is-durable-read-back-from-and-rarely-deleted.md) | The demo cluster is the deliverable, so it is durable, read back from, and deleted only when unfinished | Accepted |
| [0065](0065-an-alerts-labels-are-prometheus-label-names-so-only-severity-belongs-there.md) | An alert's `labels` are Prometheus label names, so only `severity` belongs there | Accepted · corrects 0049's generated object |
| [0066](0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md) | A third-party child is watched if and only if the cluster serves its CRD | Accepted · amends 0055's Consequences · extends 0048 · constrains 0060 and 0061 |
| [0067](0067-the-map-cap-moves-to-635-lines-and-the-decision-index-stays-whole.md) | The codebase-map cap moves to ~635 lines, and the Decision index stays whole | Accepted · amends 0045 in part |
| [0068](0068-a-verifier-never-ends-its-turn-on-a-command-still-in-flight.md) | A verifier never ends its turn on a command still in flight | Accepted · extends the `verifier` agent's Do-list |
| [0069](0069-a-carried-fact-is-re-checked-before-it-is-restated-anywhere-not-just-in-a-brief.md) | A carried fact is re-checked before it is restated anywhere, not just in a brief | Accepted · widens `/ship`'s resume-mode fact-check |
| [0070](0070-the-c4-diagrams-are-mermaid-flowcharts-not-mermaids-c4-blocks.md) | The C4 diagrams are Mermaid flowcharts, not Mermaid's C4 blocks | Accepted · fixes the README's diagram notation |
| [0071](0071-a-dotted-edge-is-a-path-nothing-here-closes-at-l3-that-means-no-watch.md) | A dotted edge is a path nothing here closes; at L3 that means no watch | Accepted · reads on [0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md), [0055](0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md), [0066](0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md) |
| [0072](0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md) | A deprecation is migrated, not suppressed — and this one swaps the interface | Accepted · amends [0017](0017-teardown-is-reported-with-events-not-only-logs.md)'s Consequences with three observable deltas |
| [0073](0073-related-stays-nil-because-involvedobject-is-the-contract-0017-pins.md) | `related` stays nil, because `involvedObject` is the contract 0017 pins | Accepted · constrains 0072 · applies [0017](0017-teardown-is-reported-with-events-not-only-logs.md) |
| [0074](0074-action-names-the-reconcile-exit-not-the-reason.md) | `action` names the reconcile exit, not the reason | Accepted · constrains 0072 · applies [0017](0017-teardown-is-reported-with-events-not-only-logs.md) |
| [0075](0075-an-event-note-is-truncated-to-1024-bytes-because-eventtime-armed-the-strict-branch.md) | An event note is truncated to 1024 bytes, because `EventTime` armed the strict branch | Accepted · closes a contract break introduced by 0072 · protects [0017](0017-teardown-is-reported-with-events-not-only-logs.md) |
| [0076](0076-the-front-door-is-a-contract-so-its-order-vocabulary-and-claims-are-fixed.md) | The front door is a contract, so its order, its vocabulary and its claims are fixed | Accepted · governs `README.md` and `PRD.md` · extends [0021](0021-baseline-claims-are-verified-against-history.md) from claims in commits to claims in documents |
