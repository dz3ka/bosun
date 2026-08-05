# Architecture

One Go module, kubebuilder layout, group `platform.bosun.dev/v1alpha1`. The
`ManagedApp` spec is deliberately three fields — `image` (required, non-empty),
`replicas` (defaulted to `1`, explicit `0` preserved) and `port` (defaulted to
`8080`, bounded to the TCP range) — and each one is there because the reconciler
reads it. A field the operator would only store is a promise it does not keep,
so the spec grows a field at the milestone that honours it, not before.

The three diagrams below are the same tree at three zoom levels, and they share
one convention: **a dotted edge is a path this repository draws and nothing here
closes.** What would close it differs by level — at L1 and L2, something that
executes the path; at L3, a watch that turns a write back into an event. Every
dotted edge says in its own label which is missing, and each diagram's legend
says what a solid edge means there. No colour or styling carries meaning — the
diagrams read the same in GitHub's light and dark themes.

## L1 — System context

Who talks to bosun, and what bosun needs from the cluster around it.

```mermaid
flowchart TB
  dev["Application developer (Persona A) [Person]"]
  op["Platform operator (Persona B) [Person]"]
  bosun["Bosun - operator + golden path [Software System]"]
  api["Kubernetes API server [External]"]
  ci["GitHub Actions (preview-environment.yml) [External]"]
  cnpg["CloudNativePG operator [External]"]
  redpanda["Redpanda operator [External]"]
  promop["prometheus-operator [External]"]
  otelop["OpenTelemetry Operator [External]"]
  grafana["Grafana (demo only) [External]"]
  argocd["Argo CD [External]"]
  eso["External Secrets Operator + Vault [External]"]
  repos["payment-rail / Tollgate repos [Portfolio context]"]

  dev -->|"declares ManagedApp / PaymentStack"| bosun
  op -->|"reads conditions, events, runbooks"| bosun
  bosun -->|"server-side applies + watches"| api
  ci -. "would render and kubectl apply a PreviewEnvironment; no caller repository invokes this workflow" .-> api
  api -->|"required: a missing CRD is ReconcileFailed"| cnpg
  api -->|"required: a missing CRD is ReconcileFailed"| redpanda
  api -->|"optional: a missing CRD is skipped (ADR-0048)"| promop
  api -. "optional: a missing CRD is skipped (ADR-0048); nothing here installs the operator, only its vendored CRD" .-> otelop
  bosun -. "dashboard ConfigMap, grafana_dashboard=1, watched by nothing (ADR-0055)" .-> grafana
  bosun -. "rendered and schema-checked here, never executed" .-> argocd
  bosun -. "manifests hold references only; synced by nothing" .-> eso
  repos -. "portfolio context; no repo is wired to this operator" .-> dev
```

*Solid: an interaction that really occurs when this repository is run — a person
declaring or reading, a process applying, or a dependency bosun's own reconcile
result turns on. Dotted: a path drawn here that nothing here closes — bosun
writes the dashboard `ConfigMap` a Grafana sidecar picks up and no event on it
ever wakes the loop
([ADR-0055](adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md));
Argo CD, the External Secrets pair and `preview-environment.yml` are rendered
whole here and started by nothing — the workflow is `workflow_call:`-only and no
caller repository has ever invoked it; payment-rail / Tollgate are portfolio
context, with no repo wired to this operator. `make demo` stands its two apps
up as `prom/node-exporter:v1.9.1` stand-ins, since only an image serving
Prometheus exposition on its default port can be scraped at all.*

## L2 — Containers

What is actually deployable or runnable here, and what runs it.

```mermaid
flowchart TB
  subgraph repo["Bosun repository"]
    manager["manager [Go binary, cmd/main.go, runs out-of-cluster]"]
    prevman["preview-manifest [Go binary, cmd/preview-manifest, cluster-free renderer]"]
    crds["CRDs: ManagedApp, PaymentStack, PreviewEnvironment [platform.bosun.dev/v1alpha1]"]
    gitops["config/gitops/ [kustomize: base, envs/dev, envs/stage, argocd/root-app.yaml]"]
    secrets["config/gitops/secrets/ [rendered, synced by nothing]"]
    scripts["hack/*.sh [demo, preview-up, preview-e2e, chaos-e2e, gitops-render, promote-image]"]
    chaos["internal/chaos [//go:build chaos, every file a _test.go]"]
    envtests["*_envtest_test.go [api/v1alpha1 + internal/controller]"]
  end

  api["Kubernetes API server"]
  argocd["Argo CD"]
  ci["GitHub Actions [.github/workflows/preview-environment.yml]"]
  chaoscluster["kind cluster bosun-chaos-e2e [the manager as a real, race-built process]"]
  envtestcp["envtest: etcd + kube-apiserver [no kubelet, no controller-manager]"]

  manager -->|"watch + server-side apply"| api
  crds -->|"admitted by"| api
  scripts -->|"hack/preview-up.sh and hack/preview-e2e.sh: go run ./cmd/preview-manifest"| prevman
  prevman -. "one YAML document on stdout, for a CI job no caller ever starts" .-> ci
  ci -. "would kubectl apply it, never committing it (ADR-0040); no caller repository invokes this workflow" .-> api
  scripts -->|"hack/demo.sh: helm-installs three operators, then runs the manager"| api
  scripts -->|"hack/gitops-render.sh: render gate"| gitops
  chaos -->|"drives, kills and restarts the manager"| chaoscluster
  envtests -->|"runs against"| envtestcp
  gitops -. "app-of-apps documented, not run" .-> argocd
  secrets -. "referenced by no Application" .-> argocd
```

*Solid: something in this repository executes the path — a binary, a `hack/`
script, or the API server admitting a manifest `make dev-install` applies.
Dotted: this repository renders the path and nothing here ever executes it — no
Argo CD instance syncs `config/gitops/`, no `Application` names the secrets root,
and `preview-environment.yml` is `workflow_call:`-only, so both the render it
would consume and the apply it would perform wait on a caller that has never
called it. Which of the manager's writes are watched, and which are not, is L3's
subject.*

## L3 — Components inside the manager

Three reconcilers in one Go package, and the difference between what they own and
what they merely write.

```mermaid
flowchart LR
  subgraph ma["ManagedAppReconciler [internal/controller/managedapp_controller.go]"]
    mar["ManagedAppReconciler.Reconcile"]
    marb["desiredDeployment, desiredService, desiredServiceMonitor, desiredPrometheusRule, desiredOTelCollector, desiredDashboardConfigMap"]
    marc["deriveConditions"]
    mart["tearDown"]
    mar --> marb
    mar --> marc
    mar --> mart
  end

  subgraph ps["PaymentStackReconciler [internal/controller/paymentstack_controller.go]"]
    psr["PaymentStackReconciler.Reconcile"]
    pssm["PaymentStackReconciler.SetupWithManager"]
    psrb["desiredManagedApp, desiredCNPGCluster, desiredTopic"]
    psrc["deriveStackConditions"]
    psrt["tearDownOrdered"]
    psro["ownsIfServed [one RESTMapper probe at manager start]"]
    psr --> psrb
    psr --> psrc
    psr --> psrt
    pssm --> psro
  end

  subgraph pe["PreviewEnvironmentReconciler [internal/controller/previewenvironment_controller.go]"]
    per["PreviewEnvironmentReconciler.Reconcile"]
    perb["desiredPaymentStack"]
    perc["derivePreviewEnvironmentConditions"]
    pert["tearDownStack"]
    per --> perb
    per --> perc
    per --> pert
  end

  dep["Deployment [apps/v1]"]
  svc["Service [core/v1]"]
  childapp["child ManagedApp [platform.bosun.dev/v1alpha1]"]
  childstack["child PaymentStack [platform.bosun.dev/v1alpha1]"]
  pgcluster["Cluster [postgresql.cnpg.io/v1]"]
  topic["Topic [cluster.redpanda.com/v1alpha2]"]
  smon["ServiceMonitor [monitoring.coreos.com/v1]"]
  prule["PrometheusRule [monitoring.coreos.com/v1]"]
  otelc["OpenTelemetryCollector [opentelemetry.io/v1beta1]"]
  dashcm["dashboard ConfigMap at name-dashboard [core/v1]"]

  marb -->|"owns + watches"| dep
  marb -->|"owns + watches"| svc
  psrb -->|"owns + watches"| childapp
  childapp -->|"For(): an event on it wakes this loop"| mar
  perb -->|"owns + watches"| childstack
  childstack -->|"For(): an event on it wakes this loop"| psr
  psrb -->|"owns + watches only where the cluster serves the CRD (ADR-0066)"| pgcluster
  psrb -->|"owns + watches only where the cluster serves the CRD (ADR-0066)"| topic
  marb -. "applied every pass, watched by nothing (ADR-0055)" .-> smon
  marb -. "applied every pass, watched by nothing (ADR-0055)" .-> prule
  marb -. "applied every pass, watched by nothing (ADR-0055)" .-> otelc
  marb -. "applied every pass, watched by nothing (ADR-0055)" .-> dashcm
```

*Inside a reconciler's box an arrow is a call the box at its tail makes,
directly or one unshown step down: every helper hangs off `Reconcile` except
`ownsIfServed`, which only `SetupWithManager` calls, once, at manager start.
Between a box and a cluster object it is a write and the wake it produces, and
there the line style is the convergence claim. Solid: bosun writes the object
and an event on it wakes the loop — for the CNPG `Cluster` and the Redpanda
`Topic` only where the cluster serves the CRD
([ADR-0066](adr/0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md)).
Dotted: bosun applies it on every pass and watches nothing about it
([ADR-0055](adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)),
so one deleted out of band stays deleted until the parent reconciles for some
unrelated reason — there is no periodic resync anywhere in this operator.*

## Ownership, field by field

What "owns" means here is per-field, and narrower than it sounds. Every write to
an owned object is a server-side apply under the field manager
`bosun-managedapp-controller` — with one deliberate exception, the Service port
prune described below — so the API server records exactly which fields bosun
claims; read them back with `kubectl get deploy <name> -o yaml` and look at
`.metadata.managedFields`. The name is spelled out in full because those entries
are cluster-global: a bare `managedapp-controller` would collide with another
vendor's kind-named controller, and a bare `bosun` could not attribute ownership
once a second Bosun controller exists. It is effectively immutable — renaming it
strands the entries already recorded under it.

The claim, field for field. On the Deployment: `metadata.name`,
`metadata.namespace`, the two `app.kubernetes.io/*` labels (`name` and
`managed-by`), one controller owner reference, `spec.replicas`,
`spec.selector.matchLabels` and `spec.template.metadata.labels` — those same two
labels — and one container, the entry named `app`, and within it only `name`,
`image` and a single `ports` entry of `containerPort` and `protocol: TCP`; plus,
since M6, one annotation on the pod template, `sidecar.opentelemetry.io/inject`,
naming the collector. On the Service: `metadata.name`, `metadata.namespace`, the
same two labels, one owner reference, `spec.selector` (the same two labels
again) and one `spec.ports` entry of `port`, `targetPort` and `protocol: TCP`.
Nothing else is claimed — no `strategy`, no `resources`, no `restartPolicy`, no
`spec.type`, no `clusterIP`.

The four observability objects are claimed differently, and more simply: bosun
writes them **whole**. The `ServiceMonitor`, the `PrometheusRule` and the
`OpenTelemetryCollector` sit at the CR's own name; the dashboard `ConfigMap`
sits at `<name>-dashboard`, because a ConfigMap at the app's own name is the
likeliest collision in a namespace and force-ownership would seize it silently.
Each carries the same two labels — the ConfigMap a third,
`grafana_dashboard: "1"`, which is what a Grafana sidecar picks up on — one
controller owner reference, and every field of its spec: bosun generates all of
it, so there is no field on them a human is expected to set and none to leave
alone.

Bosun *forces* ownership of everything on that list, so a competing manager's
edit to a claimed field is reverted on the next reconcile. That is the drift
correction this operator exists to perform, and its known cost is that bosun
will fight an HPA over `spec.replicas`. Everything off the list is left where it
was: a `command`, `args`, an `env` entry, `resources`, a `volumeMount`, the
Service's `type` and `clusterIP`, and every server-assigned default survive
every reconcile — with one exception, a `nodePort` on a `type: NodePort`
Service, which the port prune below reallocates whenever it fires.

The claim is narrower still on list membership. `containers` and both `ports`
lists are `listType=map` in the Kubernetes API, so apply merges them by key
rather than replacing them: a mesh-injected sidecar container survives, where
M1's setters truncated the container slice to a single element and would have
fought an injector forever. Pod-template labels merge key by key for the same
reason, so foreign labels on the template survive too. Neither narrowing is
expressible any other way — apply has no way to say "and no other containers"
about a built-in list-map.

### The exclusive Service port claim

The Service's port list is the one list bosun claims **exclusively**, and it
takes a second write to do it. Immediately before the apply — and only when the
live list is not already a single entry carrying bosun's `{port, protocol}` —
the reconciler issues a strategic-merge patch carrying `$patch: replace`, which
is the one directive that says "this list is mine and nothing else belongs in
it".

Apply genuinely cannot do that alone, which is why the extra write earns its
keep. Under server-side apply `spec.ports` is a list-map keyed on `{port,
protocol}`, and a manager owns only the entries under keys it wrote. So when
another manager changes the port *number* — a plain `kubectl edit`, an
Update-operation manager — bosun's old key ceases to exist, and its next apply
does not correct the drift: it *adds its port back* beside the edited one. The
result is a two-port Service, and a multi-port Service requires a `name` on
every port, so from that moment the API server rejects every reconcile forever
with `spec.ports[0].name: Required value` — `Ready=False`, a Warning event per
pass, and the Service stuck at the hand-edited port. `ForceOwnership` does not
rescue it: force can only take fields it *conflicts* on, and an apply that
replays the live list verbatim modifies nothing, so there is no conflict to
force. Against an Update-operation manager, apply has no eviction path at any
number of applies.

Bosun's applied port is deliberately **unnamed**. With the list claimed
exclusively a name buys no validity, and leaving it off makes the claim
self-enforcing: a Service with two ports needs a name on *both*, and bosun's has
none, so the API server rejects a foreign apply that tries to add a second port
at the source rather than after the fact.

Two things that claim does **not** cover, both consequences of the prune
triggering on `{port, protocol}` alone. A `name` added to bosun's own port by
another manager does not trigger it, and the apply cannot remove a field bosun
never claimed — so the name is permanent, and the self-enforcement above is
disarmed from that moment: a second port can then be added and is only corrected
after the fact by the next prune, not rejected at the source. And because the
prune replaces the list wholesale with an entry carrying no `nodePort`, firing
it against a `type: NodePort` Service frees the allocated node port and the API
server assigns a fresh one. Re-open both when bosun claims `Service.type`, or
when it starts naming its port.

One thing this leaves behind in `kubectl get svc -o yaml` looks like a symptom
and is not. The prune patch goes out under the same field manager name as the
apply, and structured-merge-diff keys managers by name *and* operation — so a
second `managedFields` entry for `bosun-managedapp-controller` appears with
`operation: Update` alongside the `Apply` one, and it is permanent. Expected.
The alternative was a second cluster-global, effectively immutable identity
bought for tidiness alone.

The Deployment's `containers[].ports` list, by contrast, is **not** claimed
exclusively: a container port changed by another manager is not corrected, and
both entries persist. The asymmetry with Services is the point rather than an
oversight. `ServicePort.Name` is optional *only* when a single port is defined,
which is what makes a shared Service port list a permanent wedge —
`ContainerPort.Name` is unconditionally optional, so a stray extra container
port is a **valid** Deployment that keeps reconciling green, and bosun targets
its Service's `targetPort` by port *number*, never by port name, so nothing
bosun writes resolves through a container port name. The trigger to re-open it
is named rather than left to judgement: the first consumer that resolves a
container port — a named `targetPort`, a probe or a scraper referring to a port
by name, or an HPA reading one.

## Level-triggered, teardown, and the conditions

The loop is level-triggered rather than polled: `Owns()` watches the Deployment
and the Service and maps their events back to the owner, which is the signal a
`RequeueAfter` would otherwise be guessing at, so the controller never asks for
a timed requeue. Deletion is the one place it does not simply watch and
converge: the CR carries a `platform.bosun.dev/managedapp-teardown` finalizer,
so a delete blocks until bosun has torn the owned objects down itself. Owner
references would already have the garbage collector remove them, and the
explicit deletes duplicate that on purpose — the duplication is what makes
teardown observable (a log line and a `Deleted` event per object, which outlive
the CR) and it is the seam a stack-level resource needs in order to tear its
members down in a chosen order.

The CR reports back what became of the workload: `observedGeneration` plus
`Ready` and `Progressing` conditions on the status subresource (PRD F4) — read
off the Deployment alone, because none of the other owned objects carries a
status there would be anything to aggregate from — with Events on the
transitions worth reading in `kubectl describe`: `Created` for the Deployment
and the Service, `Available` whenever it reaches its desired replicas,
`ReconcileFailed` when a write does not land, and `Deleted` per owned object
during teardown.

`Degraded`, listed in PRD F4 alongside `Ready` and `Progressing`, did not ship.
It is a statement about the *workload* — the rollout is not merely slow, it is
stuck — and nothing here reads the Deployment's own `ProgressDeadlineExceeded`
condition that would tell those two apart. That is the named trigger for adding
it; until it is wired through, the condition could only be raised on guesswork
or on facts `Ready=False` already carries
([ADR-0010](adr/0010-no-degraded-condition-in-m1.md)).

Three of the four observability objects are also the three bosun will not
insist a cluster serves — every one of them CRD-backed, which the dashboard
`ConfigMap` is not. Nothing here installs prometheus-operator or the
OpenTelemetry Operator, so on a cluster without their CRDs those three
third-party kinds are skipped rather than failed
([ADR-0048](adr/0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md))
— one Info log line per skipped object per reconcile pass, which stops the day
the operator is installed. A `ManagedApp` on a bare kind cluster therefore
still reaches `Ready=True`.

## Testing shape

Behaviour is covered by stdlib `testing`
([ADR-0002](adr/0002-stdlib-testing-no-ginkgo.md)). The parts with no control
plane in them — what the owned objects should look like, what the conditions
should say — are tested as the pure functions they are; everything else runs
against a real API server via `envtest`, because defaulting, owner references,
the status subresource and resourceVersion churn are API-server behaviour and
asserting them against Go structs would prove nothing. envtest starts etcd and
kube-apiserver and nothing else, so no Deployment ever becomes available on its
own; the one test that needs an available one writes that status itself.
