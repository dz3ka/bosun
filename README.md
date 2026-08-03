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

**M1 (controller + status), M2 (server-side apply), M3a (finalizer + teardown),
M3b (`PaymentStack` composition), M4a (GitOps delivery) and M4b (secrets as
references) complete — a `ManagedApp` now runs something, cleans up after itself
when deleted, composes into a stack, and is delivered per environment from this
repository. M4b adds an External Secrets pair that holds references and no
credential; it renders and is admitted by an API server in envtest, and it is
synced by nothing (see the rotation runbook below). M6 adds the observability
golden path: every `ManagedApp` now owns four more objects that say how it is to
be watched — a `ServiceMonitor`, a `PrometheusRule` of burn-rate alerts, an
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
| `api/v1alpha1/` | present | `ManagedApp` types, validation markers, scheme registration, generated deepcopy |
| `cmd/` | present | manager binary: logging, scheme, controller registration, metrics and health probes |
| `config/crd/` | present | generated CRD manifest + kustomize overlay applied by `make dev-install` |
| `config/crd/vendor/` | present | third-party CRDs vendored verbatim for envtest (CNPG, Redpanda, Argo CD `Application`, External Secrets, prometheus-operator, OpenTelemetry Operator) — deliberately not in the overlay |
| `config/gitops/` | present | GitOps delivery: environment-neutral base, `envs/dev` and `envs/stage` overlays, Argo CD app-of-apps |
| `config/samples/` | present | one `ManagedApp` that exercises server-side defaulting |
| `internal/controller/` | present | `ManagedApp` reconciler: server-side apply of the owned Deployment/Service, Ready/Progressing conditions, events |
| `hack/` | present | the GitOps render gate and the image-promotion script, both cluster-free |
| `docs/learning/` | present | per-milestone Go/Kubernetes lessons written after each shipped milestone |
| `cmd/bosunctl/` | *planned (M6+)* | operator CLI: scaffold, render/dry-run, stack status |

Logging is `log/slog` bridged into logr rather than zap, so the JSON handler the
rest of the portfolio uses is the one controller-runtime logs through
([ADR-0004](docs/adr/0004-slog-bridged-into-logr.md)). Developer tooling —
controller-gen, golangci-lint, setup-envtest — is pinned by go.mod `tool`
directives, so `make build` and `make lint` need nothing on `PATH` but the Go
toolchain ([ADR-0003](docs/adr/0003-go-tool-directives-for-tooling.md)).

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
the M3b `PaymentStack` controller: the manager watches only bosun's own kinds
(`For(&PaymentStack{}).Owns(&ManagedApp{})`), so it starts cleanly against a
cluster that has never heard of CloudNativePG or Redpanda. Applying a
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

Fourteen scenarios, each reporting independently: an owned `Deployment` and
`Service` deleted out from under a running manager; a foreign server-side apply
that mutates a field bosun owns; a child `ManagedApp` deleted under its
`PaymentStack` and a child `PaymentStack` deleted under its `PreviewEnvironment`;
the manager `SIGKILL`ed mid-reconcile; and an object deleted while the manager is
down, repaired by the LIST its cache does at startup. Measured on the run that
accepted it: watched children came back in **~1–2 s** against a 120 s budget,
child custom resources in **1–2 s** against 180 s, and **no `DATA RACE` appeared
in any of the seven manager logs**.

- **Known limit — six owned kinds are watched by nothing, and a deleted one
  stays deleted indefinitely.** `SetupWithManager` `Owns()` only the `Deployment`
  and the `Service`; the `ServiceMonitor`, `PrometheusRule`,
  `OpenTelemetryCollector`, `<app>-dashboard` `ConfigMap`, CloudNativePG
  `Cluster` and Redpanda `Topic` are applied on **every** reconcile pass but
  trigger none, and there is **no periodic resync anywhere in this operator**.
  Deleting one is therefore not self-healed at all — not slowly, not eventually —
  until something unrelated reconciles the parent. That is
  [ADR-0055](docs/adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)'s
  price, paid knowingly, and the suite encodes it as six **positive conformance
  cases** rather than skipping it: all six are deleted together, asserted still
  absent through a shared 10 s quiet window, and then asserted back within 30 s
  once the parent is touched. A future watch that closed the gap would fail the
  first half — which is the point of writing the contract down as a test.
- **Known limit:** a `PaymentStack` never reaches `Ready` here either, for the
  same reason it does not under `make preview-e2e` — nothing reconciles the CNPG
  `Cluster` or the `Topic`s its readiness folds in. Every stack scenario asserts
  on child objects existing, which is a fact about what bosun wrote.

## Demo — RUN

The capstone (PRD F9), and the only thing in this repository that installs
somebody else's operators. One command takes a machine with no cluster to a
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
  v1alpha1/     ManagedApp types, scheme, generated deepcopy, tests
cmd/
  main.go       manager entrypoint (kubebuilder's enforced path for the main binary)
config/
  crd/bases/    generated CRD manifest
  crd/          kustomize overlay applied by `make dev-install`
  crd/vendor/   third-party CRDs vendored verbatim for envtest, outside the overlay
  gitops/       delivery: base CRs, envs/dev + envs/stage overlays, ArgoCD app-of-apps, unsynced secrets root
  samples/      example ManagedApp custom resource
  demo/         the PaymentStack, Redpanda cluster and Helm values `make demo` applies
internal/
  controller/   ManagedApp reconciler, owned-object builders, condition derivation
  chaos/        the conformance suite; every file is a _test.go behind `//go:build chaos`
hack/           gitops-render.sh + promote-image.sh (cluster-free), preview-up.sh + preview-e2e.sh + chaos-e2e.sh + demo.sh (not)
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
| **M5** | Preview environments per PR + TTL garbage collection |
| **M6** | Observability golden path (auto dashboards, SLO burn-rate alerts) |
| **M7** | Chaos/e2e conformance suite + full-ecosystem demo + capstone writeup |

## License

[MIT](LICENSE).
