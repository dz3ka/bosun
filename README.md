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

**Twelve `/ship` cycles are complete, M0 through M7b — the last two prove
convergence on a real cluster with a chaos conformance suite (M7a) and bring an
observable `PaymentStack` up on a fresh cluster with one command (M7b); what the
twelve add up to is the capstone chapter at the end of this document. M1
(controller + status), M2 (server-side apply), M3a (finalizer + teardown), M3b
(`PaymentStack` composition), M4a (GitOps delivery) and M4b (secrets as
references) are why a `ManagedApp` now runs something, cleans up after itself
when deleted, composes into a stack, and is delivered per environment from this
repository. M4b adds an External Secrets pair that holds references and no
credential; it renders and is admitted by an API server in envtest, and it is
synced by nothing (see the rotation runbook below). M5a expires a
`PreviewEnvironment` on a timer and adopts no stack it did not create; M5b
templates one per pull request from CI. M6 adds the observability golden path:
every `ManagedApp` now owns four more objects that say how it is to be watched —
a `ServiceMonitor`, a `PrometheusRule` of burn-rate alerts, an
`OpenTelemetryCollector` sidecar and a generated Grafana dashboard `ConfigMap`.**
Applying one produces those six objects, all owned by the CR, and the CR
reports back what became of the workload: `observedGeneration` plus `Ready` and
`Progressing` conditions on the status subresource (PRD F4) — read off the
Deployment alone, because none of the other five carries a status there would be
anything to aggregate from — with Events on the transitions worth reading in
`kubectl describe`: `Created` for the Deployment and the Service,
`Available` whenever it reaches its desired replicas, `ReconcileFailed` when a
write does not land, and `Deleted` per owned object during teardown. The `Port`
spec field arrived with them, since a Service has to publish something.

Three of the four observability objects are also the three bosun will not insist
a cluster serves — every one of them CRD-backed, which the dashboard `ConfigMap`
is not. Nothing here installs prometheus-operator or the OpenTelemetry Operator,
so on a cluster without their CRDs those three third-party kinds are skipped
rather than failed — one Info log line per skipped object per reconcile pass, which
stops the day the operator is installed. A `ManagedApp` on a bare kind cluster
therefore still reaches `Ready=True`.

What "owns" means here is per-field, and narrower than it sounds. Every write to
an owned object is a server-side apply under the field manager
`bosun-managedapp-controller` — with one deliberate exception, the Service port
prune described below — so the API server records exactly which fields
bosun claims — read them back yourself with `kubectl get deploy <name> -o yaml`
and look at `.metadata.managedFields`. The name is spelled out in full because
those entries are cluster-global: a bare `managedapp-controller` would collide
with another vendor's kind-named controller, and a bare `bosun` could not
attribute ownership once a second Bosun controller exists. It is effectively
immutable — renaming it strands the entries already recorded under it.

The claim, field for field. On the Deployment: `metadata.name`,
`metadata.namespace`, the two `app.kubernetes.io/*` labels (`name` and
`managed-by`), one controller owner reference, `spec.replicas`,
`spec.selector.matchLabels` and `spec.template.metadata.labels` — those same two
labels — and one container, the entry named `app`, and within it only `name`,
`image` and a single `ports` entry of `containerPort` and `protocol: TCP`; plus,
since M6, one annotation on the pod template, `sidecar.opentelemetry.io/inject`,
naming the collector below. On the Service: `metadata.name`,
`metadata.namespace`, the same two labels, one
owner reference, `spec.selector` (the same two labels again) and one `spec.ports`
entry of `port`, `targetPort` and `protocol: TCP`. Nothing else is claimed — no
`strategy`, no `resources`, no `restartPolicy`, no `spec.type`, no `clusterIP`.

The four observability objects are claimed differently, and more simply: bosun
writes them **whole**. The `ServiceMonitor`, the `PrometheusRule` and the
`OpenTelemetryCollector` sit at the CR's own name; the dashboard `ConfigMap` sits
at `<name>-dashboard`, because a ConfigMap at the app's own name is the likeliest
collision in a namespace and force-ownership would seize it silently. Each
carries the same two labels — the ConfigMap a third, `grafana_dashboard: "1"`,
which is what a Grafana sidecar picks up on — one controller owner reference, and
every field of its spec: bosun generates all of it, so there is no field on them
a human is expected to set and none to leave alone.

Bosun *forces* ownership of everything on that list, so a competing manager's
edit to a claimed field is reverted on the next reconcile. That is the drift
correction this operator exists to perform, and its known cost is that bosun will
fight an HPA over `spec.replicas`. Everything off the list is left where it was:
a `command`, `args`, an `env` entry, `resources`, a `volumeMount`, the Service's
`type` and `clusterIP`, and every server-assigned default survive every
reconcile — with one exception, a `nodePort` on a `type: NodePort` Service, which
the port prune below reallocates whenever it fires.

The claim is narrower still on list membership. `containers` and both `ports`
lists are `listType=map` in the Kubernetes API, so apply merges them by key
rather than replacing them: a mesh-injected sidecar container survives, where
M1's setters truncated the container slice to a single element and would have
fought an injector forever. Pod-template labels merge key by key for the same
reason, so foreign labels on the template survive too. Neither narrowing is
expressible any other way — apply has no way to say "and no other containers"
about a built-in list-map.

The Service's port list is the one list bosun claims **exclusively**, and it
takes a second write to do it. Immediately before the apply — and only when the
live list is not already a single entry carrying bosun's `{port, protocol}` — the
reconciler issues a
strategic-merge patch carrying `$patch: replace`, which is the one directive that
says "this list is mine and nothing else belongs in it".

Apply genuinely cannot do that alone, which is why the extra write earns its
keep. Under server-side apply `spec.ports` is a list-map keyed on `{port,
protocol}`, and a manager owns only the entries under keys it wrote. So when
another manager changes the port *number* — a plain `kubectl edit`, an
Update-operation manager — bosun's old key ceases to exist, and its next apply
does not correct the drift: it *adds its port back* beside the edited one. The
result is a two-port Service, and a multi-port Service requires a `name` on every
port, so from that moment the API server rejects every reconcile forever with
`spec.ports[0].name: Required value` — `Ready=False`, a Warning event per pass,
and the Service stuck at the hand-edited port. `ForceOwnership` does not rescue
it: force can only take fields it *conflicts* on, and an apply that replays the
live list verbatim modifies nothing, so there is no conflict to force. Against an
Update-operation manager, apply has no eviction path at any number of applies.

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
prune replaces the list wholesale with an entry carrying no `nodePort`, firing it
against a `type: NodePort` Service frees the allocated node port and the API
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
`ContainerPort.Name` is unconditionally optional, so a stray extra container port
is a **valid** Deployment that keeps reconciling green, and bosun targets its
Service's `targetPort` by port *number*, never by port name, so nothing bosun
writes resolves through a container port name. The trigger to re-open it is named
rather than left to judgement: the first consumer that resolves a container port
— a named `targetPort`, a probe or a scraper referring to a port by name, or an
HPA reading one.

The loop is level-triggered rather than polled: `Owns()` watches the Deployment
and the Service and maps their events back to the owner, which is the signal a
`RequeueAfter` would otherwise be guessing at, so the controller never asks for a
timed requeue. Deletion is the one place it does not simply watch and converge:
the CR carries a `platform.bosun.dev/managedapp-teardown` finalizer, so a delete
blocks until bosun has torn the owned objects down itself. Owner references
would already have the garbage collector remove them, and the explicit deletes
duplicate that on purpose — the duplication is what makes teardown observable
(a log line and a `Deleted` event per object, which outlive the CR) and it is
the seam a future stack-level resource needs in order to tear its members down
in a chosen order.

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
in-cluster identity for a `Role` to grant. Finalizers were deliberately
descoped from M2 — which claimed server-side apply alone — and landed in M3a:
deleting a `ManagedApp` now blocks on bosun's own finalizer while it tears down
the Deployment and Service explicitly, instead of leaving both to the API
server's garbage collector. No teardown *ordering* is claimed, and none is
needed: a Service selects Pods by label, so there is no reference relationship
between the two. Ordering becomes a real question only in M3b, where a
`PaymentStack` composes resources that genuinely depend on one another.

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
| `api/v1alpha1/` | present | `ManagedApp`, `PaymentStack` and `PreviewEnvironment` types, validation markers, scheme registration, generated deepcopy |
| `cmd/` | present | manager binary: logging, scheme, controller registration, metrics and health probes |
| `config/crd/` | present | generated CRD manifest + kustomize overlay applied by `make dev-install` |
| `config/crd/vendor/` | present | third-party CRDs vendored verbatim for envtest (CNPG, Redpanda, Argo CD `Application`, External Secrets, prometheus-operator, OpenTelemetry Operator) — deliberately not in the overlay |
| `config/gitops/` | present | GitOps delivery: environment-neutral base, `envs/dev` and `envs/stage` overlays, Argo CD app-of-apps |
| `config/samples/` | present | one `ManagedApp` that exercises server-side defaulting |
| `internal/controller/` | present | the three reconcilers: server-side apply of the owned objects, Ready/Progressing/Degraded conditions, events |
| `internal/chaos/` | present | the chaos conformance suite: eleven scenarios against a kind cluster of their own |
| `config/demo/` | present | the `make demo` inputs: one `PaymentStack`, a Redpanda cluster, kube-prometheus-stack values |
| `hack/` | present | six scripts: `gitops-render.sh` and `promote-image.sh` are cluster-free; `demo.sh`, `chaos-e2e.sh`, `preview-up.sh` and `preview-e2e.sh` each stand up a kind cluster |
| `docs/learning/` | present | per-milestone Go/Kubernetes lessons written after each shipped milestone |
| `cmd/bosunctl/` | *not built* | operator CLI (PRD F9, a P2): scaffold, render/dry-run, stack status — no milestone claimed it |

Logging is `log/slog` bridged into logr rather than zap, so the JSON handler the
rest of the portfolio uses is the one controller-runtime logs through
([ADR-0004](docs/adr/0004-slog-bridged-into-logr.md)). Developer tooling —
controller-gen, golangci-lint, setup-envtest — is pinned by go.mod `tool`
directives, so `make build` and `make lint` need nothing on `PATH` but the Go
toolchain ([ADR-0003](docs/adr/0003-go-tool-directives-for-tooling.md)).

The three diagrams below are the same tree at three zoom levels, and they share
one convention: **a dotted edge is a path this repository draws and nothing here
closes.** What would close it differs by level — at L1 and L2, something that
executes the path; at L3, a watch that turns a write back into an event. Every
dotted edge says in its own label which is missing, and each diagram's legend
says what a solid edge means there. No colour or styling carries meaning — the
diagrams read the same in GitHub's light and dark themes.

### L1 — System context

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
([ADR-0055](docs/adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md));
Argo CD, the External Secrets pair and `preview-environment.yml` are rendered
whole here and started by nothing — the workflow is `workflow_call:`-only and no
caller repository has ever invoked it; payment-rail / Tollgate are portfolio
context, with no repo wired to this operator. `make demo` stands its two apps
up as `prom/node-exporter:v1.9.1` stand-ins, since only an image serving
Prometheus exposition on its default port can be scraped at all.*

### L2 — Containers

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

### L3 — Components inside the manager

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
([ADR-0066](docs/adr/0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md)).
Dotted: bosun applies it on every pass and watches nothing about it
([ADR-0055](docs/adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)),
so one deleted out of band stays deleted until the parent reconciles for some
unrelated reason — there is no periodic resync anywhere in this operator.*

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

Before step 3, check that no earlier manager is still holding the ports — **by
port, not by name**:

```bash
ss -ltnp | grep -E ':8080|:8081'        # should print nothing; kill by PID if it does
```

`make dev-run` is `go run ./cmd`, which compiles to a binary under
`~/.cache/go-build/` and execs it, so a name-based check like `pgrep -af exe/cmd`
misses the orphan and `pkill -f 'go run ./cmd'` kills only the wrapper while the
compiled child keeps the ports. A survivor looks exactly like a working manager
and will happily reconcile against the code you just changed away from — this
repo has been bitten by it twice.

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

# 9b. Teardown: the delete blocks on bosun's finalizer, not on the GC.
kubectl get managedapp managedapp-sample -o jsonpath='{.metadata.finalizers}'
kubectl delete managedapp managedapp-sample     # returns once teardown completes
kubectl get managedapp,deploy,svc               # CR and both owned objects gone
kubectl get events --field-selector reason=Deleted
```

Step 6 is where the API's own behaviour is visible: the object is accepted and
`replicas` comes back defaulted to `1` even though the sample omits it. An empty
`image`, a negative `replicas` or a port outside 1-65535 is rejected by the API
server, not by the operator. Steps 7-9 are the operator's half — the Deployment
and Service carry an owner reference back to the CR, which is the backstop that
would take them with it. Step 9b is the mechanism that actually runs: bosun's
finalizer holds the delete open while the controller removes both objects
itself, so the teardown is something you can watch rather than infer.

A bare kind cluster needs **no third-party CRDs** for any of the above, including
the M3b `PaymentStack` controller: the manager always watches bosun's own kinds
(`For(&PaymentStack{}).Owns(&ManagedApp{})`) and adds the CloudNativePG `Cluster`
and Redpanda `Topic` watches only where a boot-time `ownsIfServed` probe finds
the cluster actually serving those CRDs
([ADR-0066](docs/adr/0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md)),
so it starts cleanly against a cluster that has never heard of CloudNativePG or
Redpanda. Applying a
`PaymentStack` is the other half of that story — it creates a CloudNativePG
`Cluster` and one Redpanda `Topic` per topic, and the API server rejects those
until each operator's CRDs are installed. The vendored copies under
`config/crd/vendor/` exist for envtest and are deliberately not installed by
`make dev-install` ([ADR-0023](docs/adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)).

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
than something a local build silently repairs. There are 18 targets and no `help`
target — read the Makefile, it is short and each target carries a comment.

**`make lint` is only trustworthy on a cold cache.** golangci-lint caches
results per file, and a cached entry survives a linter *set* changing — so a
warm local cache reports `0 issues` on code that CI, which always starts cold,
fails. That is not hypothetical: the `lint` job was red on every push to `main`
from M0 to M7c — twelve pushes — on a `staticcheck SA1019` deprecation that no
local run ever showed. Before believing a green lint locally:

```bash
go tool golangci-lint cache clean && go tool golangci-lint run
```

The deprecation itself is fixed
([ADR-0072](docs/adr/0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md));
the cache behaviour is not a bug and will hide the next one the same way.

## GitOps delivery

`config/gitops/` is what each environment runs, held in git. It is three layers:

```
config/gitops/
  base/            the environment-neutral CRs: one ManagedApp, one PaymentStack
  envs/dev/        base + namespace bosun-dev + the image tag dev runs
  envs/stage/      base + namespace bosun-stage + the image tag stage runs
  argocd/          root-app.yaml (applied by hand) -> apps/ (one Application per env)
  secrets/         the SecretStore + ExternalSecret pair — rendered, synced by nothing
```

The base carries no namespace and no real tag; overlays add both, and nothing
else — no patches, because a patch is exactly what the images fieldSpec exists to
avoid ([ADR-0031](docs/adr/0031-promotion-rewrites-workload-images-via-an-images-transformer.md)).
The app-of-apps delivers **only** those custom resources: not the operator, which
still runs out-of-cluster under `make dev-run`, and not the CRDs, which
`make dev-install` owns
([ADR-0030](docs/adr/0030-app-of-apps-manages-custom-resources-not-the-operator.md)).

Nothing in this tree is compiled or unit-tested, so a typo in an overlay would
otherwise surface when Argo CD tries to sync it. The render gate is the check:

```bash
make gitops-render      # renders all 5 kustomize roots; one "ok <root> (N docs)" line each
```

It runs in CI on every push to `main` and on every pull request, and needs
`kubectl` but **no cluster** — it never
opens a kubeconfig. It fails on a render error *and* on a root that renders zero
documents, since `kubectl kustomize` happily exits 0 for a kustomization whose
`resources:` was emptied or misspelled.

### Promoting an image

Dev is deliberately **ahead** of stage: base and `envs/stage` sit at
`1.27-alpine`, `envs/dev` at `1.29-alpine`. A tag that is higher in dev is the
steady state, not drift — promotion is the act that moves stage *up to* what dev
already proved.

```bash
# 1. Rewrite one newTag line in the stage overlay (re-renders it before returning).
hack/promote-image.sh stage nginx 1.29-alpine

# 2. Read the diff. It must be exactly one line.
git diff config/gitops/envs/stage/kustomization.yaml

# 3. Commit and open a PR — that is the whole promotion.
git commit -am 'promote nginx 1.29-alpine to stage'
```

**A promotion is a git commit and never a cluster write.** The script has no
`kubectl apply`, no patch and no kubeconfig; pushing a tag straight at the API
server would put running state ahead of the repository, which is the one failure
GitOps exists to prevent. The cluster catches up when Argo syncs — automatically
in dev, on request in stage, and that asymmetry *is* the promotion boundary.

There is no bosun image in any of this. The repo has no `Dockerfile` and CI
builds no image; what a promotion moves is the workload image inside the CRs.

### Live acceptance of the app-of-apps — DOCUMENTED, NOT RUN

> ⚠️ **The procedure below has never been executed.** Neither `kind` nor Argo CD
> is installed on the development host, so this is a written procedure, not a
> verified one. Everything above it *is* verified — the render gate runs in CI,
> and the three Application manifests are admitted by a real API server in
> envtest against Argo CD's own vendored CRD. What is unproven is only the last
> mile: that a live Argo CD does with them what they say.

Against a kind cluster with Argo CD already installed in namespace `argocd`:

```bash
# 1. Apply the one object a human applies by hand.
kubectl apply -f config/gitops/argocd/root-app.yaml

# 2. The root should produce two children, in argocd, not in the workload namespaces.
kubectl -n argocd get applications

# 3. Dev syncs itself (automated + prune + selfHeal); stage waits for a human.
kubectl -n argocd get application bosun-env-dev   -o jsonpath='{.status.sync.status}'
kubectl -n argocd get application bosun-env-stage -o jsonpath='{.status.sync.status}'

# 4. The delivered custom resources, one namespace per environment.
kubectl -n bosun-dev get managedapp,paymentstack

# 5. Promote stage by syncing it, once its overlay holds the tag you want.
#    This step is the one that needs the Argo CD CLI as an extra prerequisite;
#    everything above it is plain kubectl.
argocd app sync bosun-env-stage
```

Three things to expect rather than debug:

- **The `PaymentStack` will sit Degraded on a bare kind cluster.** It creates a
  CloudNativePG `Cluster` and Redpanda `Topic`s, and the API server rejects those
  until each operator's CRDs are installed. That is the documented behaviour of
  the manual flow above, unchanged by delivering it through Argo — expected, not
  a regression.
- **A live cluster shows `replicas: 1` where the render shows nothing.**
  `storefront` and `ledger` omit `replicas`, so the API server defaults it. A
  server-added default that the render does not contain is not drift.
- **`hack/` is GNU-only.** Between them the two scripts use `chmod --reference`
  and `find -printf`, which are fine on Fedora and on `ubuntu-latest` and would
  break on macOS or BSD userland.

Nothing under `config/gitops/` contains a Secret, a `secretGenerator`, or any
credential — by construction, and it is meant to stay that way. That now includes
`config/gitops/secrets/`, which holds only *references*: a Vault server URL, a KV
mount, a role name, a remote key and a property name. The credential itself is a
projected ServiceAccount token the External Secrets controller presents to Vault,
so no byte of it is expressible in this tree. The choice of External Secrets over
SOPS+age — which would have put encrypted ciphertext in git history permanently —
is [ADR-0034](docs/adr/0034-eso-vs-sops-age.md); rotating one of those secrets is
the runbook below.

### Rotating a secret — DOCUMENTED, NOT RUN

> ⚠️ **The procedure below has never been executed.** There is no External
> Secrets controller, no Vault and no cluster on this development host, so none
> of these commands has been run and nothing here has ever synced a secret. What
> *is* verified: `config/gitops/secrets/` renders under the gate above, and its
> exact bytes are admitted by a real API server in envtest against External
> Secrets' own vendored CRDs, with every asserted field surviving the round-trip.
> That proves the manifests are well-formed. It proves nothing about what a live
> controller does with them.

The pair is one `SecretStore` (`bosun-vault`) and one `ExternalSecret`
(`checkout-payment-gateway`) in namespace `bosun-secrets`. Rotation happens in
Vault; the cluster catches up on the next refresh.

```bash
# 1. Write the new version in Vault. This is the whole rotation — git is untouched.
#    The trailing `-` reads the value from stdin. Passing it as an argument would
#    leave the credential in the shell history and in /proc/<pid>/cmdline, which
#    is the one place this mechanism is not supposed to put it.
vault kv put secret/payments/checkout gateway_api_key=-

# 2. Force an early sync rather than waiting out refreshInterval (1h).
kubectl -n bosun-secrets annotate externalsecret checkout-payment-gateway \
  force-sync="$(date +%s)" --overwrite

# 3. Confirm the ExternalSecret is Ready and refreshed just now.
kubectl -n bosun-secrets get externalsecret checkout-payment-gateway \
  -o jsonpath="{.status.conditions[?(@.type=='Ready')].status}{'\n'}{.status.refreshTime}{'\n'}"

# 4. Restart whatever mounted the old value — a Secret update is not a rollout.
kubectl -n bosun-secrets rollout restart deployment/<consumer>

# 5. Only once step 4 is healthy: revoke the previous version in Vault.
#    `metadata get` lists the versions; destroy the one step 1 superseded and only
#    that one. Deleting the key's metadata would take the new version with it, and
#    the next refresh would replace a working Secret with a 404.
vault kv metadata get secret/payments/checkout
vault kv destroy -versions=<previous-version> secret/payments/checkout
```

**Nothing consumes this Secret yet.** `ManagedApp` has no field that projects one
into a container, so step 4 has no target today and the pair is deliberately
synced by no Argo CD `Application` — see ADR-0034 for the trigger that wires it
in. And note what step 1 is *not*: rotation touches no git object at all, because
git holds a reference and never a value. That is the property the whole mechanism
was chosen for.

## Preview environments

A `PreviewEnvironment` is a `PaymentStack` that expires. CI renders one per pull
request from a checked-in template, applies it, and the operator deletes it —
and its child stack — when the TTL runs out
([ADR-0035](docs/adr/0035-a-deadline-is-a-timer-not-a-watch.md),
[ADR-0036](docs/adr/0036-inline-paymentstackspec-template-and-a-ttl-in-whole-minutes.md)).

`.github/workflows/preview-environment.yml` is a **reusable** workflow. Another
repository's pull-request job calls it:

```yaml
jobs:
  preview:
    uses: dz3ka/bosun/.github/workflows/preview-environment.yml@main
    with:
      pull-request-number: ${{ github.event.pull_request.number }}   # required, number
      head-sha: ${{ github.event.pull_request.head.sha }}            # required, string
      template-path: config/samples/platform_v1alpha1_paymentstack.yaml  # required, in *your* checkout
      namespace: previews                                           # required, string
      ttl-minutes: 60                                               # optional, default 60
      images: nginx=1.29-alpine                                     # optional, comma-separated name=tag
    secrets:
      kubeconfig: ${{ secrets.PREVIEW_KUBECONFIG }}                 # required
```

It returns two outputs, `environment-name` and `namespace`. The name is derived,
not chosen — `trunc(slug(repo), 30)-sha256(repo)[:8]-pr-N`, so the same pull
request always renders the same object and a second push is an *update*. The
repository and the head SHA travel as the annotations
`platform.bosun.dev/repository` and `platform.bosun.dev/head-sha`; the CRD has no
pull-request field ([ADR-0041](docs/adr/0041-pull-request-identity-is-the-name-and-two-annotations.md)).
The same bytes run locally:

```bash
hack/preview-up.sh --repository owner/name --pull-request 7 \
  --head-sha "$(git rev-parse HEAD)" \
  --template config/samples/platform_v1alpha1_paymentstack.yaml \
  --namespace previews --ttl-minutes 60 --image nginx=1.29-alpine
```

A preview is **applied straight at the API server** and is deliberately absent
from `config/gitops/`: committed under an Argo CD `Application` with `selfHeal`,
it would be recreated the instant the TTL deleted it — an endless create/expire
loop ([ADR-0040](docs/adr/0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md)).

### What to know before you call it

- **`repository: dz3ka/bosun` is hardcoded** in the reusable workflow, and cannot
  be otherwise: inside a called workflow `github.repository` resolves to the *caller's*
  repository, so an input for it could only ever disagree with the checkout the
  caller's token performed. The consequence is a real constraint — if bosun is private, a
  caller's default `GITHUB_TOKEN` cannot check it out, and the contract has no
  token input. Callers need bosun public, or a fork plus a PAT.
- **`kubectl` is assumed already on the runner.** True of GitHub-hosted
  `ubuntu-latest`; a **self-hosted runner must install it itself**. No
  setup-kubectl action was added rather than take on an unsanctioned dependency.
- **The workflow is not runnable standalone.** It pins its own checkout to
  `github.job_workflow_sha`, which is populated only inside a *called* workflow.
  By design: the tooling that runs is the tooling that was called.
- **Fork pull requests do not work, and this is not papered over.**
  `secrets.kubeconfig` is empty for a fork-originated `pull_request` event, so
  the apply fails — at the caller, where the trigger choice actually lives.
- **Teardown is TTL-only.** Closing or merging the pull request deletes nothing;
  the deadline does, up to a week later if a caller passes the maximum.
- **Known limit:** `imageName` splits an override on the **last** `:`, so a
  digest reference (`img@sha256:…`) or a registry port with no tag
  (`reg:5000/nginx`) is mis-parsed. Out of scope, and it mirrors exactly what the
  kustomize `images:` transformer does with the same input.
- **There is no reachable shared cluster today.** Bosun's clusters are local
  kind, so the workflow's apply path is first exercised end to end by the kind
  e2e below rather than by a real deployment.
- `actionlint` reports one finding on this workflow — `property
  "job_workflow_sha" is not defined` — which is its `github` context type being
  stale, not a defect.

### Live acceptance — RUN

Unlike the two procedures above, this one has been **executed**, and it is the
first live acceptance run in this repository
([ADR-0042](docs/adr/0042-the-ttl-and-the-adoption-refusal-are-proven-on-a-live-cluster.md)):

```bash
make preview-e2e     # its own kind cluster, deleted on exit; minutes, not seconds
```

It creates a cluster of its own (never the `dev-*` one), installs bosun's three
CRDs, runs the manager out-of-cluster against it, and proves three claims —
the first two of which envtest structurally cannot make, because envtest starts
no controller-manager and its clock is a field a test writes:

1. a one-minute TTL **actually elapses**, the environment deletes itself, its
   child `PaymentStack` goes with it, and an `Expired` event is left behind;
2. a foreign `PaymentStack` already sitting at the derived child name is
   **refused, not adopted** — `Ready=False`, a `ReconcileFailed` event, and the
   foreign object's `.spec` and `.ownerReferences` byte-identical afterwards
   ([ADR-0037](docs/adr/0037-the-preview-environments-stack-is-never-adopted.md)).
   Deleting the guard branch was checked to make this scenario fail.
3. a `ManagedApp` really does own its **four** observability objects on a cluster
   that serves their kinds: the three vendored CRDs are installed *after* the two
   scenarios above — by file, never through the kustomize overlay (ADR-0023) —
   and a `ManagedApp` applied then produces a `ServiceMonitor`, a
   `PrometheusRule`, an `OpenTelemetryCollector` and a dashboard `ConfigMap`,
   each carrying the CR's own UID as its controlling owner, all four gone once
   the CR is deleted. That ordering is not cosmetic: scenarios 1 and 2 spend a
   whole run applying and tearing down `ManagedApp`s on a cluster that has never
   heard of those kinds, which exercises the missing-CRD tolerance at no extra
   cost — and proves its teardown half outright, since a `DELETE` of an unserved
   kind treated as an error would wedge every app in `Terminating` and time
   scenario 1 out.

Nothing in scenario 3 asserts that telemetry *flowed*, and nothing can: no
Prometheus, no Grafana and no OpenTelemetry Operator is installed, so the bar is
that the objects are created, owned and torn down correctly.

Expect `Progressing=True` / `Ready=False` throughout scenarios 1 and 2, and do
not debug it: only bosun's CRDs are installed there, so the stack's CloudNativePG
and Redpanda children have nowhere to go ([ADR-0023](docs/adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)).
The e2e waits out a real minute of wall clock, which is a **knowing exception**
to this repo's no-sleeps-in-tests rule, scoped to acceptance runs only — a fake
clock cannot prove a deadline fires in a real cluster.

## Chaos conformance suite — RUN

The tier above both of those (PRD F11). It is a Go test package behind a `chaos`
build tag, not a script
([ADR-0060](docs/adr/0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md)),
and it drives the operator through failures on a cluster of its own with the
manager built under the **race detector**:

```bash
make chaos-e2e       # its own kind cluster, deleted on exit; ~1m25s measured
```

Eleven scenarios, each reporting independently: an owned `Deployment` and
`Service` deleted out from under a running manager; a foreign server-side apply
that mutates a field bosun owns; a child `ManagedApp` deleted under its
`PaymentStack` and a child `PaymentStack` deleted under its `PreviewEnvironment`;
the manager `SIGKILL`ed mid-reconcile; an object deleted while the manager is
down, repaired by the LIST its cache does at startup; and the four unwatched
kinds of the known limit below, deleted together. Measured on the run that
accepted it: watched children came back in **~1–2 s** against a 120 s budget,
child custom resources in **1–2 s** against 180 s, and **no `DATA RACE` appeared
in any of the seven manager logs**.

- **Known limit — four owned kinds are watched by nothing, and a deleted one
  stays deleted indefinitely.** `SetupWithManager` `Owns()` only the `Deployment`
  and the `Service`; the `ServiceMonitor`, `PrometheusRule`,
  `OpenTelemetryCollector` and `<app>-dashboard` `ConfigMap` are applied on
  **every** reconcile pass but trigger none, and there is **no periodic resync
  anywhere in this operator**.
  Deleting one is therefore not self-healed at all — not slowly, not eventually —
  until something unrelated reconciles the parent. That is
  [ADR-0055](docs/adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)'s
  price, paid knowingly, and the suite encodes it as four **positive conformance
  cases** rather than skipping it: all four are deleted together, asserted still
  absent through a shared 10 s quiet window, and then asserted back within 30 s
  once the parent is touched. A future watch that closed the gap would fail the
  first half — which is the point of writing the contract down as a test. The
  CloudNativePG `Cluster` and the Redpanda `Topic` were on this list and left it
  under
  [ADR-0066](docs/adr/0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md),
  which has the `PaymentStack` reconciler own and watch both wherever the cluster
  serves their CRDs.
- **Known limit:** a `PaymentStack` never reaches `Ready` here either, for the
  same reason it does not under `make preview-e2e` — nothing reconciles the CNPG
  `Cluster` or the `Topic`s its readiness folds in. Every stack scenario asserts
  on child objects existing, which is a fact about what bosun wrote.

## Demo — RUN

The capstone (PRD §9's first success metric), and the only thing in this
repository that installs somebody else's operators. One command takes a machine
with no cluster to a
`PaymentStack` running on a real CloudNativePG database and a real Redpanda
broker, with Prometheus scraping both of its apps and Grafana serving the
dashboards bosun generated for them — **zero manual steps**:

```bash
make demo            # its own kind cluster, left running on success; 4m22s-4m30s measured
```

**Two prerequisites beyond the Quickstart's:** `helm` and `jq`. Both are
demo-only — nothing else here needs either — and both are checked, with `kind`,
`kubectl`, `curl` and `go`, before anything can be mistaken for a result.

It creates the kind cluster `bosun-demo` (never the `dev-*` one), Helm-installs
kube-prometheus-stack, CloudNativePG and the Redpanda operator at exact pinned
versions, brings up a single-broker Redpanda cluster for the stack's topics to
point at, applies bosun's CRDs, runs the manager out-of-cluster against it and
applies `config/demo/paymentstack.yaml`. Then it asserts — each failure naming
its own remedy:

1. the `PaymentStack` reports **`Ready=True`**, which is one assertion covering
   every child: `deriveStackConditions` flips it only once both `ManagedApp`s,
   the CloudNativePG `Cluster` and both `Topic`s say so about themselves, each
   read off the API server. Nothing in the script writes a status.
2. Prometheus answers `up{namespace="bosun-demo", service="<app>"} == 1` for
   each app and has **loaded the rule groups** off each generated
   `PrometheusRule`. The two `…SelectorNilUsesHelmValues: false` settings in
   `config/demo/values-kube-prometheus-stack.yaml` are what make either true —
   without them Prometheus ignores everything bosun writes, in silence, because
   the generated objects carry no `release:` label.
3. Grafana serves each dashboard **by the uid the controller generated** — read
   off the `ConfigMap`, never recomputed here, since a second `sha256sum` in a
   shell script would agree with a wrong controller as happily as with a right
   one — and answers a query lifted out of that dashboard's own `Up` panel
   through its datasource proxy.

The cluster is the deliverable, so a **passing run leaves it up** and prints the
`KUBECONFIG`, port-forward and Grafana-password lines a human needs; only the
manager and the two port-forwards are stopped. A **failing run deletes it** —
a half-built cluster is worse than none — after printing the tail of the manager
and port-forward logs.

```bash
make demo-down       # delete the cluster and bin/demo/
```

- **The fifteen minutes are asserted, not asserted about.** The run fails if it
  exceeds **900 s**, and prints its elapsed total on every path it can leave by,
  passing or not.
- **`make demo` takes no arguments**, like every target here. Teardown is
  `make demo-down`, not a flag.
- **Two host preflights run before the cluster does**, because discovering
  either after four minutes is the annoying way to learn it: ports `8080`,
  `8081`, `9090` and `3000` must be free, and `MemAvailable` must be at least
  6 GiB. The second is a *host* property no kind config can fix — a kind node is
  a container with no memory limit under podman or docker, and the stack it has
  to hold comes to roughly 3 GB.
- **The stand-in image is `prom/node-exporter:v1.9.1` on port 9100**, forced
  rather than preferred: `ManagedAppSpec` carries no `args`, `env` or `command`,
  so only an image that serves Prometheus exposition on its *default* port can
  be scraped at all. The samples' `nginx` would 404 `/metrics`, `up` would read
  0, and every panel and both burn-rate alerts would render as a total outage.
- **No OpenTelemetry Operator is installed**, and its absence costs nothing a
  human would see: the generated collector is a logged no-op on a cluster that
  does not serve the kind
  ([ADR-0048](docs/adr/0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md)),
  and what this demo renders is metrics and dashboards. Installing it would cost
  cert-manager, a fourth chart and the memory for both.
- **This is what found the watch gap.** On the first full run every child of the
  stack converged and the stack still sat at `Ready=False`: the CNPG `Cluster`
  went Ready 33 s after the last `ManagedApp` status event, and that event was
  the last thing to wake the loop. `PaymentStackReconciler` now `Owns()` the
  `Cluster` and the `Topic` as well, each registered only where the cluster
  serves the kind — so a bare cluster still boots.

## SLO burn-rate alerts

Every `ManagedApp` owns a `PrometheusRule` carrying two multi-window burn-rate
alerts against a **99.5% availability objective** (an error budget of 0.005), in
the Google SRE workbook's standard shape.
`BosunManagedAppErrorBudgetFastBurn` is `severity: page` and fires when the
budget burns at over **14.4×** on *both* the 1h and the 5m window;
`BosunManagedAppErrorBudgetSlowBurn` is `severity: ticket`, at over **3×** on
*both* the 1d and the 2h window. The second window in each pair is what tells a
real incident — where both windows agree — from a blip the long window alone
would drag an alert through for hours after it had passed.

What the two measure is narrower than "availability", deliberately: both are
built from `up{namespace=…, service=…}`, which is *target up* and not request
success. A `ManagedApp` emits no request metrics for bosun to divide, and an SLO
computed from a metric the application does not produce would be a number rather
than a measurement. That series' label pair is produced by prometheus-operator's
own relabeling of the owned `ServiceMonitor` and is **unverified** — no
Prometheus runs anywhere in this repository to confirm it.

**Nothing routes these alerts.** There is no Alertmanager here, no receiver and
no silence policy, so an alert that fires is visible in a Prometheus UI and
nowhere else, and `severity: page` labels a rule for a routing layer this
repository does not have. This section is the `runbook_url` both rules point at,
and the whole of that runbook today is: the target stopped answering `/metrics`
on the port the `ManagedApp` publishes — look at the Deployment and the Service
the same CR owns, in that order. The first query to run is the series both
alerts are built from, `up{namespace="<namespace>", service="<name>"}`: a `0`
says the target is scraped and down, while no series at all says nothing is
scraping it, which is a `ServiceMonitor` question rather than an outage. The
escalation path is out of band — with nothing here routing anything, it is
whoever owns the cluster.

## Repository layout

```
Makefile        build / codegen / test / lint / dev-cluster targets
go.mod          module + pinned tool directives (controller-gen, golangci-lint, setup-envtest)
PROJECT         kubebuilder project metadata; retained so `kubebuilder create api` still works
api/
  v1alpha1/     ManagedApp, PaymentStack and PreviewEnvironment types, scheme, generated deepcopy, tests
cmd/
  main.go       manager entrypoint (kubebuilder's enforced path for the main binary)
  preview-manifest/
                the second binary: the command half of internal/preview, flags in and one
                YAML document on stdout for `kubectl apply -f -`; opens no kubeconfig
config/
  crd/bases/    generated CRD manifest
  crd/          kustomize overlay applied by `make dev-install`
  crd/vendor/   third-party CRDs vendored verbatim for envtest, outside the overlay
  gitops/       delivery: base CRs, envs/dev + envs/stage overlays, ArgoCD app-of-apps, unsynced secrets root
  samples/      example ManagedApp custom resource
  demo/         the PaymentStack, Redpanda cluster and Helm values `make demo` applies
internal/
  controller/   the ManagedApp, PaymentStack and PreviewEnvironment reconcilers in one
                package, owned-object builders, condition derivation
  preview/      the PreviewEnvironment renderer: a PaymentStack manifest as the template,
                a pull request's identity stamped onto it, YAML back — cluster-free
  chaos/        the conformance suite; every file is a _test.go behind `//go:build chaos`
hack/           gitops-render.sh + promote-image.sh (cluster-free), preview-up.sh +
                preview-e2e.sh + chaos-e2e.sh + demo.sh (each needs a live cluster:
                preview-up.sh applies to one you already have, preview-e2e.sh and
                chaos-e2e.sh delete the kind cluster they create, demo.sh leaves its
                cluster running because the cluster is the deliverable)
docs/
  adr/          architecture decision records
  learning/     per-milestone Go/Kubernetes lessons
.github/
  workflows/    CI (build, vet, lint, codegen-drift, race tests, gitops render, live e2e: preview + chaos)
                plus preview-environment.yml, the reusable per-PR preview workflow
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
| **M2** ✅ | Server-side apply under a dedicated field manager, owner refs |
| **M3a** ✅ | Finalizer on `ManagedApp` + explicit single-pass teardown of its owned Deployment/Service |
| **M3b** ✅ | `PaymentStack` composing ManagedApps + CloudNativePG + Redpanda topics |
| **M4a** ✅ | GitOps delivery: kustomize base + dev/stage overlays, ArgoCD app-of-apps, image promotion |
| **M4b** ✅ | Secrets: External Secrets manifests holding references only, vendored ESO CRDs + envtest admission, rotation runbook — rendered, synced by nothing |
| **M5a** ✅ | `PreviewEnvironment` controller: TTL expiry on a timer, and no adoption of a stack it did not create |
| **M5b** ✅ | A `PreviewEnvironment` templated per pull request from CI by `cmd/preview-manifest` |
| **M6** ✅ | Observability golden path (auto dashboards, SLO burn-rate alerts) |
| **M7a** ✅ | Chaos conformance suite: the manager killed, restarted and raced against a real kind cluster |
| **M7b** ✅ | Full-ecosystem demo: one command brings an observable `PaymentStack` up on a fresh cluster |
| **M7c** ✅ | Capstone writeup: C4 diagrams, PRD §9 verdicts, and what the twelve cycles add up to |

## Capstone — what M0 through M7b add up to

Twelve `/ship` cycles, M0 through M7b, produced one Go module: three CRDs in
`api/v1alpha1/` — `ManagedApp`, `PaymentStack`, `PreviewEnvironment` — and three
reconcilers in the one package `internal/controller/`. The `ManagedApp` spec is
still three fields, `image`, `replicas` and `port`, because the API grew a field
only at the milestone that honoured it: a field the operator would merely store
is a promise it does not keep, and `Degraded` never arrived at all for the same
reason, since nothing here reads the Deployment condition that would justify it.
The operator installs nothing: `hack/demo.sh` Helm-installs three other
operators as prerequisites and is the only thing in the tree that installs
anybody
([ADR-0062](docs/adr/0062-the-demo-installs-three-operators-as-prerequisites-in-a-load-bearing-order.md)).

### What PRD §9 asked for, and what it got

| PRD §9 metric | Verdict | Evidence |
|---|---|---|
| Fresh kind cluster → `make demo` → working, observable stack in ≤ 15 minutes, no manual steps | **Met** | Measured at 4m22s–4m30s against a ceiling `hack/demo.sh` asserts at **900 s** and fails past. The run installs three operators, applies `config/demo/paymentstack.yaml`, then asserts `Ready=True` on the stack, Prometheus answering `up == 1` for both apps with the generated rule groups loaded, and Grafana serving each dashboard by the uid the controller wrote — see Demo, above. |
| Chaos suite green: a deleted *watched* owned resource converges to `Ready` within 2 minutes | **Met, with the exception written down as a test** | Eleven scenarios on a kind cluster of their own, manager built under the race detector: watched children back in **~1–2 s** against a 120 s budget, child custom resources in **1–2 s** against 180 s, and no `DATA RACE` in any of the seven manager logs. The four kinds nothing watches are asserted against their real contract instead of against convergence — still absent through a 10 s quiet window, back within 30 s once the parent is touched ([ADR-0055](docs/adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)). |
| A PR to payment-rail produces a preview environment automatically; closing the PR removes it completely | **Partially met — and both halves fall short** | No repository is wired to this operator: `payment-rail` exists in this tree only as an app name in `config/demo/paymentstack.yaml`, and `.github/workflows/preview-environment.yml` has never been called by a caller repository. Teardown is TTL-only — closing or merging the pull request deletes nothing, the deadline does. What *is* proven is the mechanism, generically: `make preview-e2e` runs a one-minute TTL out on a real cluster and watches the environment and its child stack delete themselves. |
| ≥ 8 ADRs, runbooks, C4 diagrams and a `docs/learning/` journal; repo reads as a platform team's reference implementation | **Met** | **75** ADRs in `docs/adr/`, **13** milestone lessons plus an `INDEX.md` in `docs/learning/`, the three C4 diagrams in Architecture at a glance, and three runbooks: the app-of-apps acceptance and the secret rotation, both labelled DOCUMENTED, NOT RUN, plus the burn-rate section that is the `runbook_url` both alert rules point at. |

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

### Three decisions that shaped everything else

**The request body is the ownership claim.** M2 replaced read-modify-write with
server-side apply under the field manager `bosun-managedapp-controller`, so the
API server records field by field what bosun claims and everything unclaimed
survives every reconcile
([ADR-0013](docs/adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md),
scoped by [ADR-0022](docs/adr/0022-unstructured-apply-for-kinds-without-apply-configurations.md)
for the kinds with no apply-configuration types). It also bought the one
exception in the tree: `spec.ports` is a list-map, so apply alone cannot evict a
foreign port, and the exclusive claim needs a second write — a `$patch: replace`
prune — plus a permanently unnamed port to stay self-enforcing.

**Level-triggered, with no periodic resync anywhere.** Nothing in this operator
asks for a timed requeue; a write converges because an event on the object wakes
the loop. The price is that an object nothing watches is not repaired until the
parent reconciles for an unrelated reason, which ADR-0055 named and paid
knowingly. `make demo` then disproved half of it on a real cluster: the CNPG
`Cluster` went Ready 33 s after the last thing that woke the loop, and the stack
sat at `Ready=False` with every child healthy. `PaymentStackReconciler` now owns
and watches the `Cluster` and the `Topic` wherever the cluster serves their CRDs
([ADR-0066](docs/adr/0066-a-third-party-child-is-watched-if-and-only-if-the-cluster-serves-its-crd.md)),
which took the list of unwatched kinds from six to four.

**Composition over ownership.** A `PaymentStack` orchestrates other operators'
custom resources and installs none of them: third-party CRDs are vendored under
`config/crd/vendor/` for envtest and deliberately kept out of the kustomize
overlay ([ADR-0023](docs/adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)).
That is why a `ManagedApp` still reaches `Ready=True` on a bare kind cluster and
why a `PaymentStack` does not.

### What this repository does not do

- **No image, no RBAC, no in-cluster deployment.** There is no `Dockerfile`; the
  manager runs out-of-cluster under the developer's own kubeconfig, so there is
  no in-cluster identity for a `Role` to grant
  ([ADR-0001](docs/adr/0001-m0-api-only-no-controller.md),
  [ADR-0006](docs/adr/0006-out-of-cluster-run-target-no-rbac-markers.md)).
- **Argo CD and secret rotation are rendered, not run.** Both are schema-checked
  — the app-of-apps by the render gate, the External Secrets pair by an API
  server in envtest — and neither has ever been executed.
- **No `Degraded` condition** ([ADR-0010](docs/adr/0010-no-degraded-condition-in-m1.md)),
  and `cmd/bosunctl/` does not exist.
- **No NetworkPolicies, no mesh, no portal.** PRD §4's core flow has the
  operator creating NetworkPolicies and PRD §6 asks for them default-deny
  between stacks; the tree contains none. The mesh and the Backstage-style
  portal are PRD §3 non-goals.
- **No HPA and no PDB.** PRD F1 asks the `ManagedApp` controller to generate
  them beside the Deployment, Service and `ServiceMonitor`; it generates the
  three it was asked for and neither of these. An HPA appears in this tree only
  as a *foreign* writer of `spec.replicas` that server-side apply concedes to
  ([ADR-0013](docs/adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)) —
  something bosun avoids fighting, never something it creates.
- **A `PaymentStack` composes no Redis.** PRD F2 lists it beside Postgres and
  the topics. M3b cut it deliberately and wrote down why — no operator chosen,
  no consumer, no signal to derive its readiness from
  ([ADR-0024](docs/adr/0024-flat-app-list-with-deterministic-child-names.md)) —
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
  on `127.0.0.1:8080` and Quickstart tells a human to curl them, which is the
  whole of it: no job scrapes that endpoint, no test asserts a latency or a
  queue depth, and no p99 has been measured here. The only wall clock this
  repository asserts is the demo's 900-second ceiling.
- **Nothing is signed and there is no `v1beta1`.** PRD §6 asks for cosign in the
  promotion pipeline; `hack/promote-image.sh` rewrites a tag in an overlay and
  signs nothing, and `cosign` appears nowhere in this tree but the PRD. The same
  section's upgrade-safety requirement is equally untouched: `api/v1alpha1/` is
  the only version, there is no conversion-webhook stub — `config/crd/` says so
  in a comment rather than shipping one — and no v1alpha1 → v1beta1 path is
  written down anywhere.

### What a next milestone would take on, in order

Every item below is a re-open trigger already recorded somewhere in this tree,
not a new idea:

1. **Read `ProgressDeadlineExceeded` and raise `Degraded`** — the one named
   trigger for the condition PRD F4 asks for and M1 declined to guess at.
2. **Install a telemetry backend** and point the generated collector's pipeline
   at an OTLP endpoint instead of the debug exporter
   ([ADR-0052](docs/adr/0052-no-new-managedapp-field-the-pipeline-exports-to-the-debug-exporter.md)).
3. **Wire one real repository to the preview workflow** — the only work that
   closes PRD §9's preview metric.
4. **Give the operator its own image, RBAC and in-cluster deployment**, which is
   what turns ADR-0001's deliberate absence into a supported thing.
5. **Claim the container-port list** the day a probe, a scraper or an HPA
   resolves a container port by name (ADR-0013).

This operator converges, and every claim in this file is a number someone
measured or a file someone can open. It is not production ready, nothing here
routes an alert or serves real traffic, and where a metric fell short the row
above says so before it says anything else. That is the whole claim.

## License

[MIT](LICENSE).
