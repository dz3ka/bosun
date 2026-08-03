# Lesson 0010: A watch is a read budget

- **Milestone:** M6 — PRD F8, the observability golden path. Every `ManagedApp`
  now owns four more objects derived from the spec it already had: a
  `ServiceMonitor`, a `PrometheusRule` of SLO burn-rate alerts, an
  `OpenTelemetryCollector` in sidecar mode (plus the pod-template annotation that
  gets it injected), and a generated Grafana dashboard `ConfigMap`. Six owned
  objects per CR, created, owned and torn down with it, validated in envtest
  against three newly vendored CRDs, with no real Prometheus, Grafana or
  OpenTelemetry Operator installed anywhere.
- **Language:** Go 1.26, controller-runtime v0.24, apimachinery v0.36. ~530 new
  lines of package code, ~1,350 of test, one embedded JSON file, three vendored
  upstream CRD manifests.
- **Reading order:** `ensureOwnedObjects` in `managedapp_controller.go`, from the
  Service apply to the end — the `applyUnstructured` closure and the ConfigMap
  block are 80 lines of which 50 are the argument → then
  `cachedResourceVersion`'s doc comment, which is now a **contract on its
  callers** rather than a description of itself → then
  `TestReconcileDoesNotPreReadUnwatchedObjects`, which is the only test in this
  repository that asserts an absence of *cost* → then `desiredServiceMonitor` and
  `renderDashboard` in `managedapp_objects.go` → then
  `checkStoredDocument` in the envtest, and one golden document under it.

Line numbers below are against the uncommitted M6 tree at `d871c91`+dirty;
locate by symbol, because the file moved under every reference.

---

**Three ideas, and the first one is the milestone.**

The first: **`Owns()` is a subscription, and a subscription is also a read
budget.** The builder API presents `Owns(&appsv1.Deployment{})` as a statement
about the object graph — *this controller owns Deployments* — and it is not. It
starts an informer, and the informer is simultaneously what re-triggers your
reconcile *and* what makes `client.Get` on that kind an in-memory map lookup
instead of a network round trip. Those two effects look independent in the API
and are the same fact. An object you own but do not `Owns()` gives you a `Get`
that is a live API call forever, or — worse, for a typed kind — one that lazily
starts a cluster-wide `LIST`+`WATCH` the first time you make it. §2.1.

The second: **exercised is not asserted.** The tolerance for a missing CRD runs
on every bare-cluster acceptance pass this repo has. The *delete* half of it is
genuinely proven there, because an intolerant delete wedges every app in
`Terminating` and times the run out. The *apply* half ran on every one of those
passes and was asserted nowhere: a swallowed apply failure and a tolerated one
look identical from outside. That gap was found at verify, not at review, and it
cost a whole extra work package. §2.4.

The third: **widening a return value's *shape* is an API change even when its
static type is unchanged.** `ensureOwnedObjects` went from "at most one wrapped
error" to "possibly an `errors.Join` of four", and `error` before and `error`
after tells you nothing about that. What told you was a comment two call sites
away, which asserted the old invariant and quietly became false. The concrete
damage was a newline in an Event message, which breaks the events table in
`kubectl describe`. §2.5.

---

## 1. What we built

`ManagedApp` gained no spec fields. Everything M6 adds is *derived*: the
namespace, the name, the port and the UID the CR already carried are enough to
write a scrape config, an alert rule, a collector and a dashboard. That is the
shape of the milestone — four new builders in `managedapp_objects.go`, four new
applies in `ensureOwnedObjects`, four new deletes in `tearDown`, and no new API
surface for a user to get wrong.

Three of the four are third-party kinds this module has no Go types for, so they
are built as `*unstructured.Unstructured` — nested `map[string]any` literals —
exactly as M3b's CloudNativePG `Cluster` and Redpanda `Topic` are (ADR-0022).
The fourth, the dashboard, is a core `ConfigMap` and takes the typed
apply-configuration path (ADR-0013) like the Service. The dashboard itself is a
Grafana JSON document embedded into the binary with `//go:embed` and patched per
app: title, `uid`, and the two hidden constant template variables every panel
query references. The `PrometheusRule` carries the Google SRE workbook's
two-window burn-rate pair — 14.4× on 1h∧5m paging, 3× on 1d∧2h ticketing —
against a 99.5% objective, built from `up{namespace=…, service=…}`. The
`OpenTelemetryCollector` is `mode: sidecar` with both OTLP receivers bound to
`localhost` and a single `debug` exporter at `basic` verbosity, and the
Deployment's pod template gains one annotation,
`sidecar.opentelemetry.io/inject: <app.Name>`, which is what the OpenTelemetry
Operator's pod webhook reads to inject it.

Nothing installs prometheus-operator, Grafana or the OpenTelemetry Operator. The
acceptance bar was set deliberately at *"the objects are created, owned, and torn
down correctly"* and not at *"telemetry flowed"*, and the code is shaped by that:
a cluster serving none of the three CRDs is a **supported** cluster, not a broken
one, so both the apply and the delete of those three kinds tolerate
`meta.IsNoMatchError` and the app still reaches `Ready=True`.

The evidence comes in three tiers, same as M5b. Request-body goldens in
`managedapp_objects_test.go` pin what the builders construct. Whole-document
read-back goldens in `managedapp_envtest_test.go` pin what a real API server
*stored* after the pinned CRD schemas got through pruning and defaulting.
`hack/preview-e2e.sh` gained a third scenario that installs the three vendored
CRDs on a live kind cluster — after two scenarios have already spent a whole run
proving the operator converges *without* them — applies a `ManagedApp`, checks
each object's whole `ownerReferences` line against the CR's UID, and deletes the
CR with `--wait=false` so that `kubectl wait --for=delete` on all five objects is
the assertion rather than `kubectl`'s own.

---

## 2. The design decision

### 2.1 The pre-read that is not there, and why `Owns()` is the reason

Start from what was already in the file. `ensureOwnedObjects` pre-reads the
Deployment and the Service before applying them:

```go
depAC := desiredDeployment(app)
depBefore, depBeforeKnown := r.cachedResourceVersion(ctx, key, &appsv1.Deployment{})
if err := r.Apply(ctx, depAC, client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
	return nil, fmt.Errorf("ensure Deployment %s/%s: %w", app.Namespace, app.Name, err)
}
```

The pre-read exists for one reason: **server-side apply tells you nothing about
what it did.** `client.Apply` returns `error` and nothing else — no
`OperationResult`, no "created" flag — unlike `controllerutil.CreateOrUpdate`,
which can report one only because it did the read itself. So the *only* way to
narrate "Created Deployment checkout" once, and not on every pass forever, is to
compare the `resourceVersion` before the apply with the one after. An empty
`before` means it was not there; a differing `after` means the apply changed
something; equality means the API server resolved the request to a no-op.
Lesson 0002 §2.2 and lesson 0003 cover why the write is unconditional in the
first place.

The obvious move for M6 was to do the same for the four new objects. The first
implementation did exactly that, and it was wrong in two different ways at once.

**The mechanism.** A manager-backed `client.Client` is a *delegating* client. On
every `Get` it asks itself whether to go to the cache or to the network
(`controller-runtime@v0.24.1/pkg/client/client.go:368`):

```go
func (c *client) Get(ctx context.Context, key ObjectKey, obj Object, opts ...GetOption) error {
	if isUncached, err := c.shouldBypassCache(obj); err != nil {
		return err
	} else if !isUncached {
		// Attempt to get from the cache.
		return c.cache.Get(ctx, key, obj, opts...)
	}
	// Perform a live lookup.
	switch obj.(type) {
	case runtime.Unstructured:
		return c.unstructuredClient.Get(ctx, key, obj, opts...)
	...
```

and `shouldBypassCache` contains this (`:259`):

```go
if !c.cacheUnstructured {
	_, isUnstructured := obj.(runtime.Unstructured)
	return isUnstructured, nil
}
```

`cacheUnstructured` comes from `client.CacheOptions{Unstructured: …}`, and
`cluster.go:208` defaults it to **false**. So: **an `*unstructured.Unstructured`
Get is never cache-backed under a default manager.** Pre-reading the
ServiceMonitor, the PrometheusRule and the OpenTelemetryCollector would have been
three live API `GET`s on every reconcile of every `ManagedApp`, forever, bought
for a log line and one event apiece.

The typed dashboard `ConfigMap` is worse, and this is the part that is genuinely
counter-intuitive. It is a typed kind, so `shouldBypassCache` says *use the
cache*, and the cache is an `informerCache`
(`pkg/cache/informer_cache.go:65`):

```go
started, cache, err := ic.getInformerForKind(ctx, gvk, out)
if err != nil {
	return err
}
if !started {
	return &ErrCacheNotStarted{}
}
return cache.Reader.Get(ctx, key, out, opts...)
```

and `getInformerForKind` → `Informers.Get` (`pkg/cache/internal/informers.go:311`):

```go
i, started, ok := ip.Peek(gvk, obj)
if !ok {
	if readerFailOnMissingInformer {
		return false, nil, &ErrResourceNotCached{GVK: gvk}
	}
	var err error
	if i, started, err = ip.addInformerToMap(gvk, obj); err != nil {
		return started, nil, err
	}
}
...
if shouldBlock && started && !i.Informer.HasSynced() {
	if !cache.WaitForCacheSync(ctx.Done(), i.Informer.HasSynced) {
		return started, nil, apierrors.NewTimeoutError(...)
	}
}
```

Read that carefully. If no informer exists for the kind, the default behaviour is
not to fail and not to fall through to the API — it is to **create one and start
it**, and then block the calling goroutine on `WaitForCacheSync` until the
initial `LIST` completes. For `ConfigMap` in a real cluster that is a
cluster-wide `LIST` and a permanent `WATCH` of every ConfigMap in every
namespace, decoded and held in memory for the life of the process, entered into
lazily from inside a reconcile, to answer a question about one object.

Nothing in the call site says any of this. `r.Get(ctx, key, &corev1.ConfigMap{})`
reads identically whether the kind is watched or not. That is why the fix was not
only to delete the pre-reads but to **write the invariant onto the helper**:

```go
// Which is the invariant every caller has to hold: call this only for a kind
// SetupWithManager Owns(). "Cached" is a property of those kinds and of no
// others — the name is a claim about the caller, not a promise the client can
// keep.
```

`cachedResourceVersion` keeps its name, its signature and its two original call
sites, and gains a precondition. That is the honest shape: the function cannot
check the precondition (it has no access to the builder's watch list), so it
documents it and the test enforces it.

**So `Owns()` decides two things that look unrelated.** It decides what wakes the
reconcile — an event on a Deployment maps back through `ownerReferences` to a
`ManagedApp` and enqueues it, which is what makes the loop level-triggered rather
than polled (lesson 0002 §2.2). And, as a side effect of starting that informer
eagerly at manager start, it decides which kinds your `Get` can see for free.
`Owns()` is not a declaration about ownership at all — the `ownerReferences` in
the applied object are what establish ownership, and bosun sets those on all six
objects regardless. `Owns()` is a *subscription*.

### 2.2 Six alternatives, priced

Every one of these was considered, and five were rejected. The sixth — an
`APIReader` pre-read — is now **closed**, not merely unchosen, which is a
different status: a future agent finding the double-narration hotspot must not
re-derive it as an open option.

**(a) Keep the pre-reads (the status quo the escalation removed).** Three live
`GET`s per reconcile per app, forever, plus a lazily-started cluster-wide
ConfigMap informer with its `WaitForCacheSync` stall on first use. Bought: four
`Created` events and four log lines, once per object per lifetime.

**(b) `CacheOptions{Unstructured: true}`.** Makes the three unstructured reads
cache-backed — by starting an informer per CRD kind, including kinds the cluster
does not serve. The codebase map already records that this stops the manager
booting on a bare cluster, which is precisely the configuration M6 promises to
support. It is also *manager-global*: it would silently change how the
PaymentStack controller reads its own unstructured children, a controller nobody
was touching this milestone.

**(c) An explicit `mgr.GetAPIReader()` pre-read.** The `APIReader` is the manager's
uncached client, so this is honest about what it costs. It costs exactly the
same three live `GET`s as (a). All it buys is a helper whose name stops lying —
and `cachedResourceVersion`'s doc comment now buys that for free. Rejected, and
**closed**: the cost was the objection, not the naming.

**(d) `Owns(&corev1.ConfigMap{})`.** The tempting reading — "the Get was a
problem because the kind wasn't watched, so watch it" — treats `Owns()` as a
scoping knob. It is not. It starts the same cluster-wide ConfigMap informer,
eagerly instead of lazily, *and* adds reconcile triggering on every ConfigMap
event in the cluster that carries a matching owner reference. What it buys is
drift correction on a dashboard whose contents no status consumer reads.

**(e) A label-selected `ByObject` cache** (`cache.Options.ByObject[&corev1.ConfigMap{}] =
cache.ByObject{Label: …}`). This one actually *works*: it bounds the informer to
objects carrying bosun's labels. It lost on two counts. It is a manager-global
read restriction configured in `cmd/main.go` and invisible at every call site —
a future `Get` of some other ConfigMap would silently return `NotFound` for an
object that exists. And it is unreachable from this test suite, which drives the
reconciler with a plain uncached envtest client (`newReconciler` wraps
`envtestClient(t)`, not a manager's client), so the restriction would be a
production-only behaviour no test could pin.

**(f) Infer "created" from `creationTimestamp`.** `metav1.Time` marshals at
one-second granularity, and this controller has a known double-reconcile within
tens of milliseconds of every write (see `recordOwnedObjectChange`'s doc). Both
passes would see a timestamp inside the window and both would narrate a creation.

What shipped is **(g): do not pre-read what you do not watch.** It also happens
to be what the repo already did — `paymentstack_controller.go`'s `applyChild`
applies unstructured children with no pre-read and no `Created` event. Making the
new code match a precedent that was already there is worth something on its own.

### 2.3 The asymmetry: 2 `Created` events, 6 applies, 6 `Deleted`

The consequence is visible in `kubectl describe` and had to be accepted
explicitly. A creating pass emits **two** `Created` events against **six**
applies. A teardown pass emits **six** `Deleted` events.

That is not sloppiness, it is the information asymmetry between the two verbs.
`Delete` returns `NotFound` when there was nothing there; a `Delete` that returns
success *has removed something*, and the write itself carries the answer. `Apply`
returns the same success whether it created or updated, so the answer has to be
bought with a separate read. Deletes are narrated for free; creations are not.

The test suite encodes the asymmetry as two named constants rather than as
literals, which is the right move when two numbers that look alike must be
allowed to differ:

```go
const ownedObjectCount = 6
const narratedCreateCount = 2
```

and the create assertion checks the *kinds*, not only the count:

```go
created := recordedCreatedKinds(t, recorder)
slices.Sort(created)
want := []string{"Deployment", "Service"}
if len(created) != narratedCreateCount || !slices.Equal(created, want) {
```

A count alone would pass for a reconciler that announced the ServiceMonitor and
stayed silent about the Service — the same number, the opposite behaviour. This
is the same falsification discipline as lesson 0007's absence assertions: decide
what a *wrong* implementation would also satisfy, and assert past it.

### 2.4 Exercised is not asserted

The tolerance decision — a `meta.IsNoMatchError` on apply or delete is success,
not failure — was designed with a deliberate cut: *the existing bare-cluster e2e
scenarios are a free negative pass for this, so it needs no new test.* Half of
that reasoning held.

It held for **delete**. `hack/preview-e2e.sh` scenarios (a) and (b) create and
tear down `ManagedApp`s on a cluster serving none of the three CRDs. If
`deleteOwned` treated `NoKindMatchError` as a real error, `tearDown` would return
before `RemoveFinalizer`, every `ManagedApp` would sit in `Terminating` forever,
the `PaymentStack` and `PreviewEnvironment` waiting on it would sit behind it, and
scenario (a)'s wait for the environment to delete itself would time out. The
failure is loud, unmissable and already covered. The script now says so in a
comment, which is what turns an accident into evidence.

It half-held for **apply**. The apply branch also ran on every one of those
passes — and produced *nothing observable*. Nothing in the script reads a
`ManagedApp`'s own `Ready` condition. A reconciler that swallowed every
monitoring failure whatsoever, and one that tolerated exactly
`NoKindMatchError`, are indistinguishable from outside on that cluster. The scenario
exercised the branch and asserted nothing about it.

The gap surfaced at verify rather than at review and cost a whole extra work
package to close, as `TestReconcileToleratesObservabilityCRDsThatAreNotInstalled`.
Look at what that test has to do to be worth anything:

- It injects a **real** `*meta.NoKindMatchError`, constructed, not imitated —
  because the branch is guarded by `meta.IsNoMatchError`, which is `errors.Is`
  against two sentinel types with custom `Is` methods (lesson 0005 §3.4). An
  `errors.New` with the same text reads identically in a failure message and
  would go down the ordinary failure path, proving the opposite of the claim.
- It asserts the three objects are **absent** afterwards, `t.Fatalf` on failure —
  otherwise a reconcile that quietly wrote them anyway would produce the same
  green.
- It asserts exactly three `Owned object skipped` log lines, because a skip
  nobody can see is a cluster nobody can fix.
- It asserts the Deployment, Service and dashboard ConfigMap **were** written, so
  the injector is known to have matched only the unstructured applies, and the
  ConfigMap (applied last) proves a tolerated skip did not end the pass.
- It fabricates the Deployment status and reconciles again to assert
  `Ready=True`/`Available`. This is the assertion carrying the actual decision: a
  reconcile that returned no error but reported the app degraded would satisfy
  everything above while telling the operator of a deliberately operator-less
  cluster that their app is broken, forever, with nothing to fix.
- It asserts **no Warning** on either pass, because the branch logs at `Info` by
  design, and a warning that fires on every normal pass trains operators to
  scroll past warnings.

The generalisable rule: *"an existing test already covers this for free"* is a
coverage claim and deserves the same scrutiny as any other. The question to ask
is not "does the code path run?" but "if the branch were wrong, what in this run
would go red?" For the delete branch the answer is a timeout. For the apply
branch the answer was nothing.

### 2.5 Widening a return's shape is an API change

Before M6, `ensureOwnedObjects` returned on the first failure, so its error was
always one wrapped error or nil. `Reconcile` rendered it straight into an Event:

```go
r.Recorder.Event(&app, corev1.EventTypeWarning, reasonReconcileFailed, ensureErr.Error())
```

M6 joins the four observability applies instead of returning on the first, on the
same reasoning as `ensureStackChildren`: a rejected ServiceMonitor must not hide
a rejected PrometheusRule, and the objects that did apply are still applied. The
Deployment and the Service keep their early returns, because a Deployment that
could not be written is `deriveConditions`' one precondition and there is nothing
to observe about an app that is not running. The asymmetry tracks *whether the
failure has a downstream consumer in this pass*, not old-versus-new.

`errors.Join`'s `Error()` separates its members with `"\n"`. Events are rendered
by `kubectl describe` as a table, one row per event. So the change turned the
worst case — several objects rejected at once, exactly the case the Event exists
to report — into a broken table.

The static type did not move. `error` before, `error` after. The only place the
old invariant was written down was a comment two call sites up:

```go
// Never an errors.Join, so no flattening: ensureFinalizer returns one
// wrapped error or nothing, exactly like ensureOwnedObjects below.
```

which became false the moment the join landed, and read as reassurance while
being wrong. It now says:

```go
// Never an errors.Join, so no flattening: ensureFinalizer makes one write
// and returns one wrapped error or nothing, so its Error() is a single
// line already.
```

— a claim about `ensureFinalizer` alone, which is a claim that cannot be
invalidated by editing a different function.

The fix at the sink:

```go
r.Recorder.Event(&app, corev1.EventTypeWarning, reasonReconcileFailed,
	strings.ReplaceAll(ensureErr.Error(), "\n", "; "))
```

Three alternatives lost. **One Event per joined error** (ranging
`Unwrap() []error`) is more faithful but multiplies the event budget on the
exact pass that is already failing. **Truncate to the first** discards precisely
what the join was introduced to preserve. **Leave the newline** was measured, not
theorised: `tearDown`'s funnel already flattens for this reason, and the same
`kubectl describe` breakage was the reason it does.

The principle worth extracting is *where* the flattening happens. The error value
stays joined: `Reconcile` returns it for backoff, `errors.Is`/`errors.As` still
traverse it, the log still gets the structured form. Only the rendering into a
line-oriented sink is flattened, at that sink. **Normalise at the boundary where
the format constraint lives, not at the source.**

### 2.6 Asserting on the object the server stored, not the one you sent

`managedapp_objects_test.go` already had `checkAppliedFields`, which marshals an
apply configuration and compares it whole against a golden JSON document. M6 adds
`checkStoredDocument` in the envtest, which does the same against an object read
back from the API server. Those are different claims and the envtest's doc says
so:

> That one pins the request body; this one pins what survived the schema. A
> CustomResourceDefinition *prunes* every field its schema does not define —
> silently, with no error and no warning — so a field bosun sends under a name
> the upstream schema never had is simply not there afterwards, and a
> request-body test cannot see it: the request really did carry the field.

This matters more here than anywhere previously in the repo, because three of the
four new objects are `map[string]any` literals that **nothing type-checks**. A
misspelled `targetPort` as `targetport` compiles, marshals, applies successfully,
gets pruned by the CRD, and produces a ServiceMonitor that scrapes nothing. The
pinned vendored schema pruning it is the only mechanism that can notice, and a
whole-document read-back is the only assertion that can see the pruning.

Two construction details are worth copying.

**The golden is whole, and only five metadata keys are dropped** — `uid`,
`resourceVersion`, `generation`, `creationTimestamp`, `managedFields`. Everything
else, including `metadata.name`, the labels and the owner references, stays in
the comparison. A partial golden fails on a *wrong* field and passes on an
*extra* one, which is the failure mode that matters when a builder is a nested
map literal.

**The collector golden deliberately pins four fields bosun never sets:**

```json
"configVersions": 3,
"ipFamilyPolicy": "SingleStack",
"managementState": "managed",
"replicas": 1,
```

Those are the CRD's own defaults, and the natural instinct is to strip them
before comparing. Pinning them is the better call: they are what would actually
run in a cluster, and a re-pinned upstream CRD that starts or stops defaulting
one of them is a real behavioural change that this is the only test in the
repository positioned to report. The cost is honest and named — re-vendoring the
CRD will make this test fail, and the failure is the point.

There is also a test whose whole existence follows from §2.1's silence:
`TestReconcileDoesNotChurnTheObservabilityObjects`. Because the four new applies
narrate nothing, a reconciler that *rewrote all four on every pass* would look
perfectly converged from every other observable in the suite — the write count is
the designed one, the log line and the events belong to the two watched objects.
The only thing that sees it is a `resourceVersion` that moved. And the failure it
guards is specific: an unstructured value spelled with the wrong JSON type, or a
duration the API server normalises, round-trips as a *different* value than the
one sent, so every apply writes, and every write wakes a watch that reconciles
again. Losing an event costs you narration; losing this costs you a hot loop.

### 2.7 What this milestone does not claim

Said plainly, because the README says it too and a lesson that only repeats the
happy path is worth nothing:

- **No telemetry flows.** Nothing scrapes the ServiceMonitor, evaluates the
  PrometheusRule, injects the collector or renders the dashboard. The bar is
  creation, ownership and teardown.
- **The `up{namespace=…, service=…}` label pair is unverified.** It depends on
  prometheus-operator's endpoints-role relabeling of the ServiceMonitor, and no
  Prometheus runs in this repository to confirm it. `upSeriesQuery`'s doc comment
  says `unverified` in as many words, which is the right way to ship an
  assumption you cannot discharge.
- **The SLO measures target-up, not request success.** A `ManagedApp` emits no
  request metrics to divide, and an SLO computed from a metric the application
  does not produce would be a number rather than a measurement.
- **Nothing routes the alerts.** No Alertmanager, no receivers, no silences.
  `severity: page` labels a rule for a routing layer that does not exist here.

---

## 3. Go deep-dive

### 3.1 A closure over the reconcile, and a branch that returns `nil`

```go
applyUnstructured := func(obj *unstructured.Unstructured) error {
	kind, name := obj.GetKind(), obj.GetName()

	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj),
		client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		if meta.IsNoMatchError(err) {
			log.Info("Owned object skipped: its CRD is not installed on this cluster",
				"kind", kind, "name", name)
			return nil
		}
		return fmt.Errorf("ensure %s %s/%s: %w", kind, app.Namespace, name, err)
	}

	return nil
}

errs = append(errs,
	applyUnstructured(desiredServiceMonitor(app)),
	applyUnstructured(desiredPrometheusRule(app)),
	applyUnstructured(desiredOTelCollector(app)))
```

**Why a closure and not a method.** It captures `ctx`, `r`, `app` and `log` from
the enclosing scope. As a method on `*ManagedAppReconciler` it would take
`(ctx, app, obj)` and gain nothing; as a closure it takes the one argument that
varies. Go closures capture *variables*, not values — the closure holds a
reference to the same `ctx` variable the function holds — which is only safe
because none of the captured variables is reassigned after the closure is
created. That is worth checking every time: a closure created inside a loop that
captures a mutable accumulator is the classic way to get a surprise, and Go 1.22's
per-iteration loop variables fixed only the loop-variable case, not the general
one (lesson 0005 §3.5).

**`kind, name := obj.GetKind(), obj.GetName()` is read once, up front.** Both are
`getNestedString` lookups into `map[string]any`; hoisting them is not the point.
The point is that they are read *before* the apply, and `client.Apply` is handed
a wrapper around the very same `*unstructured.Unstructured` — the write path can
and does mutate the object it was given (`resourceVersion` comes back on it, as
the Service apply's `svcAC.ResourceVersion` read a few lines up demonstrates).
Capturing the identifiers before the call means the error message names the
object you asked for.

**`return nil` from inside a failure branch** is the tolerance. It is the one
line in the milestone that will look like a bug to a reviewer skimming — a
swallowed error — which is why it carries eleven lines of comment and a dedicated
envtest. Three properties make it safe rather than sloppy:

1. The predicate is narrow. `meta.IsNoMatchError` is `errors.Is(err, &NoResourceMatchError{}) || errors.Is(err, &NoKindMatchError{})`; those two types implement `Is` themselves so that a *populated* instance matches an empty sentinel (lesson 0005 §3.4). Nothing else swallows.
2. It is not silent — one `Info` line per skipped object per pass.
3. Returning `nil` means no error requeue, so the log line is *bounded*: the pass converges, the workqueue goes quiet, and the lines stop until the next watch event or resync. This is the argument for `Info` over `Warn`: the branch is a cluster's permanent expected configuration, not a degradation, and a warning that is normal on every run is a warning nobody reads.

**`errs = append(errs, f(a), f(b), f(c))` evaluates all three calls before
`append` runs.** Go has no short-circuit for function arguments — they are all
evaluated, left to right, before the call. That is the same property `tearDown`'s
`errors.Join(deleteOwned(...), deleteOwned(...), …)` relies on and the reason its
comment says "all six arguments are evaluated before the join". If you want
early exit you must write the `if err != nil { return }`; if you want all of them
tried, this shape gives it to you for free. Lesson 0004 §3.3 met the same fact
from the other direction.

### 3.2 `errors.Join`: nil-dropping, one-versus-two, and identity

The joined return:

```go
return dep, errors.Join(errs...)
```

`errs` is `[]error` and may contain nils — `applyUnstructured` returns `nil` on
success and on a tolerated skip. Three facts from the standard library
(`$GOROOT/src/errors/join.go`) do the work:

**`Join` discards nil values, and returns `nil` if every value is nil.** So the
happy path returns a genuine untyped `nil` error, not a non-nil interface holding
a nil pointer. That distinction is the single most notorious Go footgun (a
`*MyError`-typed nil in an `error` interface is `!= nil`), and `Join` is written
so you do not meet it here.

**`Error()` on a single-member join is the member's own text, with no newline:**

```go
func (e *joinError) Error() string {
	if len(e.errs) == 1 {
		return e.errs[0].Error()
	}
	b := []byte(e.errs[0].Error())
	for _, err := range e.errs[1:] {
		b = append(b, '\n')
		b = append(b, err.Error()...)
	}
	return unsafe.String(&b[0], len(b))
}
```

This is exactly why the test suite needs **two** tests and not one.
`TestReconcileReportsARejectedServiceMonitorApply` injects one rejection and
structurally cannot see the newline bug — one error, one line, whichever way the
Event is written.
`TestReconcileReportsASingleLineWarningWhenTwoOwnedAppliesAreRejected` injects a
second (behind a `rejectPrometheusRule bool` on the same fake) and is the only
shape that produces the multi-line message. When a bug lives in a *plural*, the
singular case is not a weaker test of it — it is not a test of it at all.

**`Join` always wraps.** Even with one member the result is a `*joinError`, so
`errors.Join(err) != err` under `==`. It provides `Unwrap() []error` (note the
slice form, added in Go 1.20 alongside `Join`), which `errors.Is` and `errors.As`
know how to walk breadth-first. So identity comparison breaks and semantic
comparison keeps working — which is the entire argument for never comparing
errors with `==` in the first place.

And the flattening at the sink, once more, with the reason the argument order
matters:

```go
strings.ReplaceAll(ensureErr.Error(), "\n", "; ")
```

`Error()` is called first, collapsing the tree into text; the replacement is on
text. Doing it the other way — rendering each `Unwrap()` member and joining with
`"; "` — would be equivalent here and would stop being equivalent the moment one
member's own message contains a newline. `ReplaceAll` on the final string is
total.

### 3.3 Unstructured content is JSON-typed, and a type switch matches exactly

Lesson 0005 §3.2 established the rule; M6 supplies two new instances of it that
are worth walking, because they fail differently.

```go
"endpoints": []any{
	map[string]any{
		// int64, not int: unstructured content is JSON-shaped, and any
		// other integer width panics runtime.DeepCopyJSON.
		"targetPort": int64(desiredPort(app)),
		"path":       "/metrics",
		"interval":   "30s",
	},
},
```

`desiredPort` returns `int32`, because that is what the CRD field is. The
conversion to `int64` is mandatory, and here is the walker that enforces it
(`apimachinery/pkg/runtime/converter.go:621`):

```go
func DeepCopyJSONValue(x interface{}) interface{} {
	switch x := x.(type) {
	case map[string]interface{}: ...
	case []interface{}: ...
	case string, int64, bool, float64, nil, encodingjson.Number:
		return x
	default:
		panic(fmt.Errorf("cannot deep copy %T", x))
	}
}
```

**Why only those types.** `unstructured.Unstructured` is the in-memory image of a
JSON document, and its whole value is that it can be marshalled, merged by
structured-merge-diff and round-tripped *without a schema*. `encoding/json`
decodes every number into `float64` (or `json.Number`), and every object into
`map[string]interface{}`; the walker admits exactly the set of Go types that
survive that round trip, plus `int64` for the integers Kubernetes cares about.
An `int` would be ambiguous across platforms and would not come back as an `int`
after a marshal/unmarshal cycle, so the invariant "what is in this map is what a
decoder would have produced" would not hold. The panic is an assertion that the
invariant was violated, deliberately not an error return: there is no recovery,
and the bug is always a literal in the caller.

**When it fires.** Not at compile time — `map[string]any` accepts anything — and
not at construction. It fires when something deep-copies, which on the write path
is the client. So a wrong type sits harmlessly in a builder and its unit test
(if the test only reads fields back out of the map) and blows up inside the
reconcile loop. controller-runtime recovers reconcile panics by default
(`pkg/internal/controller/controller.go:199`: `if c.RecoverPanic == nil ||
*c.RecoverPanic`), so the manager survives and the panic becomes a requeued error
with a stack trace — a `ManagedApp` that never converges, not a crashed operator.
That is better and still bad.

The second instance is subtler and lives in the widened `ownerReferenceMap`:

```go
func ownerReferenceMap(kind, name string, uid types.UID) map[string]any {
	gvk := platformv1alpha1.SchemeGroupVersion.WithKind(kind)

	return map[string]any{
		...
		"uid": string(uid),
```

`types.UID` is a **defined type** whose underlying type is `string`. The type
switch above has a `case string`, and a defined type does **not** match it: a
type switch (and a type assertion) matches the *dynamic type* exactly, not the
underlying type. `any(types.UID("abc"))` has dynamic type `types.UID`, falls into
`default`, and panics `cannot deep copy types.UID`. The explicit `string(uid)`
conversion is what makes it a `string`. This is the same rule that makes
`type imageList []string` a distinct type with its own method set (lesson 0009
§3.3), seen from its unpleasant side.

**The signature change is worth its own beat.** M6 widened this function from
`ownerReferenceMap(stack *platformv1alpha1.PaymentStack)` to
`ownerReferenceMap(kind, name string, uid types.UID)` so one function serves both
owner kinds. Call sites read:

```go
ownerReferenceMap("PaymentStack", stack.Name, stack.UID)
ownerReferenceMap("ManagedApp", app.Name, app.UID)
```

Note what the type system protects and what it does not. The third parameter is
protected: pass a `string` where `types.UID` is wanted and it does not compile —
which is precisely why apimachinery bothers to define `types.UID` rather than
using `string`. The first two are both `string` and swapping them compiles
cleanly and produces an owner reference of kind `checkout` named `ManagedApp`,
caught only by the golden documents. The production-grade alternative is
`ownerReferenceMap(kind string, owner metav1.Object)`, reading `GetName()` and
`GetUID()` off one object so a name and a UID cannot come from different places.
That was not taken, the goldens do catch it, and it is a shortcut worth naming
rather than defending.

Finally: `stackChildLabelsMap` returns `map[string]any` and `selectorLabels`
returns `map[string]string`, and the two are *not* interchangeable — a
`map[string]string` dropped into unstructured content panics the same walker,
which is why the unstructured builders use the former and the typed ConfigMap
builder uses the latter. Two functions producing the same two labels in two
representations is not duplication; it is the boundary.

While there: `desiredDashboardConfigMap` does this —

```go
labels := selectorLabels(app)
labels["grafana_dashboard"] = "1"
```

— which mutates the returned map. Safe **only** because `selectorLabels`
constructs a fresh map on every call, a property with its own dedicated test
(`TestSelectorLabelsReturnsAFreshMap`) and its own line in the doc comment. Maps
in Go are reference types; a function returning a package-level map hands every
caller a shared mutable object, and the mutation above would have added
`grafana_dashboard` to the Deployment's selector — which is immutable after
creation, so the damage would be permanent and would only appear on newly created
apps.

### 3.4 A decorator that observes a read, and `reflect.TypeOf(obj).Elem().Name()`

Reads leave no trace. A write can be counted at the client and confirmed at the
API server; a `Get` that should not have happened is invisible everywhere after
the fact. So the only place to observe it is the seam:

```go
type readRecordingClient struct {
	client.Client

	// A pointer for the same reason writeCountingClient's counts is one: the
	// wrapper is stored by value in the reconciler and passed around by value.
	kinds *[]string
}

func (c readRecordingClient) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	switch typed := obj.(type) {
	case *unstructured.Unstructured:
		*c.kinds = append(*c.kinds, typed.GetKind())
	default:
		*c.kinds = append(*c.kinds, reflect.TypeOf(obj).Elem().Name())
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
```

**Embedding an interface in a struct** is the decorator, covered in lesson 0002
§3.1: the embedded `client.Client` promotes all ~15 of its methods onto
`readRecordingClient`, so the struct satisfies `client.Client` while defining
exactly one method of its own. Declaring `Get` on the outer type *shadows* the
promoted one — Go resolves selectors at the shallowest depth first — and
`c.Client.Get(...)` reaches past the shadow to delegate. There is no `super`; the
embedded field's name (`Client`, the type name, since the field is anonymous) is
how you get at what you overrode.

**The pointer field is not a style choice.** The wrapper is assigned into an
interface-typed field:

```go
reconciler.Client = readRecordingClient{Client: reconciler.Client, kinds: readKinds}
```

Assigning a struct into an interface *copies the struct into the interface
value*. Method calls on a value-receiver method get another copy. `append` on a
`[]string` **field** of that copy would write a new slice header into the copy and
discard it — no compile error, no vet warning, an empty result and a test that
passes vacuously. With `kinds *[]string`, every copy carries the same pointer and
`*c.kinds = append(*c.kinds, …)` writes through it. Identical reasoning to
`writeCountingClient.counts *writeCounts`; the shape recurs because the constraint
recurs.

**The type switch has two arms because kinds arrive by two different routes.**
`switch typed := obj.(type)` binds `typed` to the asserted type in each arm — in
the `*unstructured.Unstructured` arm it is a `*unstructured.Unstructured`, so
`typed.GetKind()` compiles; in `default` it is still `client.Object`, which has
no `GetKind`. An unstructured object carries its own `kind` because the caller
set the GVK. A typed object does **not**: client-go hands typed objects to `Get`
with an empty `TypeMeta` and the client fills it from the scheme, so
`obj.GetObjectKind().GroupVersionKind().Kind` is `""` on the way in.

Hence the reflection:

```go
reflect.TypeOf(obj).Elem().Name()
```

- `reflect.TypeOf(obj)` on an interface value returns the **dynamic** type —
  `*v1.Deployment`, not `client.Object`. (If `obj` were a nil interface it
  returns `nil` and the next call panics; a `client.Object` is always a non-nil
  pointer in this codepath.)
- `.Elem()` on a pointer `reflect.Type` gives the pointed-to type, `v1.Deployment`.
  It panics for any kind other than pointer, array, chan, map or slice — safe
  here only because every `client.Object` is a pointer (the interface requires
  `DeepCopyObject` and the `metav1.Object` accessors, all declared on pointer
  receivers).
- `.Name()` gives the unqualified type name, `"Deployment"` — no package
  qualifier, which is what makes it line up with the Kubernetes Kind.

That last alignment is a **convention, not a mechanism**. It works because
client-go names its Go structs after their kinds. Reflection knows nothing about
Kubernetes. The principled version is `apiutil.GVKForObject(obj, scheme)`, which
consults the scheme and would report a genuine GVK; it needs a scheme the test
would have to thread in, and for a test whose whole job is "which kind names did
we read", the convention is enough and the failure mode (a wrong string in an
error message) is harmless.

**What the test does with it** is the rare part:

```go
for _, want := range []string{"Deployment", "Service"} {
	if !slices.Contains(*readKinds, want) {
		t.Fatalf("reads = %v, want one of a %s: with none, the absences asserted below prove nothing", *readKinds, want)
	}
}

for _, unwanted := range []string{"ServiceMonitor", "PrometheusRule", "OpenTelemetryCollector", "ConfigMap"} {
	if slices.Contains(*readKinds, unwanted) {
		t.Errorf("reads = %v, want no %s: ...", *readKinds, unwanted)
	}
}
```

A cost is normally untestable because it is not a functional property. Here it
is: the cost is entirely determined by *which kinds were read*, which is a
discrete, observable fact. The positive control comes first and is `Fatalf` — if
the recorder saw nothing at all, the four absences below are vacuous. This is
the same discipline as lesson 0007's absence proofs, applied to performance
rather than to schema.

And note *why* the test is necessary at all: the envtest suite drives the
reconciler with an uncached client, so a pre-read that costs a live `GET` in
production is invisible here — it succeeds, it is fast, every other assertion
stays green. The cost only becomes a fact about the cluster once something counts
the reads.

### 3.5 `//go:embed`, a mutable package-level `[]byte`, and a per-call re-parse

```go
import (
	_ "embed"
	...
)

//go:embed dashboards/managedapp.json
var managedAppDashboardJSON []byte
```

**The blank import is required and is not a lint artefact.** `//go:embed` is a
directive the `go` tool acts on at build time, and the toolchain refuses it
unless the file imports `embed`. Because the target here is a `[]byte` (rather
than an `embed.FS`), no identifier from the package is ever referenced, so the
import must be blank — `_ "embed"` — or the compiler rejects it as unused. Three
more rules bite in practice: the directive must sit **immediately** above the var
declaration with no blank line between, the var must be at package scope, and the
path is relative to the containing source file's directory and cannot escape the
module (`..` is refused, as are patterns matching files beginning with `.` or
`_`).

**The embedded variable is mutable.** `[]byte` is a slice header over bytes the
linker put in the binary; nothing stops a package-level function writing through
it. That is background for the design choice in `renderDashboard`:

```go
func renderDashboard(app *platformv1alpha1.ManagedApp) (string, error) {
	var dashboard map[string]any
	if err := json.Unmarshal(managedAppDashboardJSON, &dashboard); err != nil {
		return "", fmt.Errorf("unmarshal the embedded dashboard template: %w", err)
	}

	dashboard["title"] = fmt.Sprintf("ManagedApp: %s/%s", app.Namespace, app.Name)
	dashboard["uid"] = dashboardUID(app)
	...
```

It **re-parses on every call**. The tempting optimisation is to unmarshal once
into a package-level `map[string]any` and patch a copy — except that
`map[string]any` is a reference type all the way down, so "a copy" means a
recursive deep copy you would have to write, and the version without one is a
package-level mutable map shared across every reconcile of every `ManagedApp`.
The first bug that produces is cross-app contamination (app B's dashboard titled
for app A). The second is a **data race**: controller-runtime runs
`MaxConcurrentReconciles` workers per controller and multiple controllers in one
process, and `go test -race` only reports the race if the test happens to exercise
the concurrency. An unmarshal per apply is a few microseconds against a network
round trip in the same function. This is lesson 0009 §2.3's "deep copy at the
boundary" argument in a different costume: when the cheap safe thing is nearly
free, do not buy a shared-mutable-state problem with it.

**The comma-ok chain** underneath is worth reading as a pattern:

```go
templating, ok := dashboard["templating"].(map[string]any)
if !ok {
	return "", fmt.Errorf("embedded dashboard template has no templating object")
}
list, ok := templating["list"].([]any)
if !ok || len(list) != 2 {
	return "", fmt.Errorf("embedded dashboard template's templating.list has %d entries, want 2", len(list))
}
```

Indexing a `map[string]any` with a missing key yields the zero value of `any`,
which is a `nil` interface. A type assertion against a `nil` interface fails
cleanly with `ok == false`. So **one** comma-ok covers both "key absent" and "key
present with the wrong type", and no separate presence check is needed. The
single-value form `dashboard["templating"].(map[string]any)` would panic on
either — never acceptable when the input is a file, even a file you own.

`len(list)` in that error message is also correct on the failure path: `len` of a
`nil` slice is `0`, not a panic, so the message reads sensibly whether the
assertion failed or the length was wrong.

### 3.6 Type-asserting to an anonymous interface, as a discriminator

The fault injectors need to bite *some* applies and not others, and
`client.Apply` takes a `runtime.ApplyConfiguration` — an interface whose only
method is a marker. Two of the three injectors discriminate structurally:

```go
if unstructuredAC, ok := obj.(interface{ GetKind() string }); ok {
	switch unstructuredAC.GetKind() {
	case serviceMonitorGVK.Kind: ...
```

```go
if unstructuredAC, ok := obj.(interface {
	GroupVersionKind() schema.GroupVersionKind
}); ok {
	gvk := unstructuredAC.GroupVersionKind()
	return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
}
```

**Go lets you assert to an interface *literal*.** You are not naming a type; you
are asking the dynamic value "do you have this method, with exactly this
signature?" This is Go's structural typing at its purest and it has no equivalent
in Java or C# (you would need reflection, or an explicitly declared marker
interface the third party would have to implement).

**Why the discriminator actually discriminates**, and this is the load-bearing
detail:

- `client.ApplyConfigurationFromUnstructured(u)` returns
  `*unstructuredApplyConfiguration`, a struct that **embeds
  `*unstructured.Unstructured`** — so it promotes
  `GetKind() string` and `GroupVersionKind() schema.GroupVersionKind`.
- A generated typed apply configuration — `*corev1ac.ConfigMapApplyConfiguration`,
  `*appsv1ac.DeploymentApplyConfiguration` — has
  `GetKind() *string`. A **pointer** return, because every field of an apply
  configuration is a pointer so that "unset" and "zero" stay distinguishable
  (lesson 0003).

`GetKind() string` and `GetKind() *string` are *different methods*. Interface
satisfaction in Go is by exact signature, return type included, so the typed
configurations do not satisfy `interface{ GetKind() string }` and the assertion
is a clean boolean answer to "did this go through `applyUnstructured`?" without
either side knowing about the test.

It is clever and it is coupled to an upstream signature difference, which is
worth saying out loud. If client-go ever changed generated configurations to
return `string`, the injector would start biting the Deployment and the Service
too — and the same tests assert those objects **were** created, so the coupling
fails loudly rather than silently. A discriminator whose breakage is noisy is a
discriminator you can afford.

---

## 4. What would break

### 4.1 Failure modes this design handles

1. **A cluster without prometheus-operator or the OpenTelemetry Operator.** Both
   the applies and the deletes tolerate `meta.IsNoMatchError`; the app reaches
   `Ready=True`; one `Info` line per skipped object per pass, which stops the day
   the operator is installed.
2. **A `ManagedApp` deleted on such a cluster.** The intolerant version returns
   before `RemoveFinalizer` and wedges every app in `Terminating`, cascading into
   the `PaymentStack` and `PreviewEnvironment` waiting behind it. Tolerated, and
   proven on the live bare cluster.
3. **One observability object rejected by policy.** Joined, not returned early:
   the other three are still written, the CR reports `Ready=False`/
   `ReconcileFailed`, and the wrapped error names the kind that failed.
4. **Several rejected at once.** The joined error's newlines are flattened to
   `"; "` at the recorder, so `kubectl describe`'s events table survives.
5. **A live `GET` per reconcile per app, forever.** Removed by not pre-reading
   unwatched kinds, and guarded by a test that counts reads.
6. **A lazily started cluster-wide ConfigMap informer**, entered from inside a
   reconcile and blocking on `WaitForCacheSync`. Same removal, same guard.
7. **A field bosun sends that the upstream CRD schema prunes.** Only visible in a
   whole-document read-back, which is what the envtest goldens are.
8. **A wrong JSON type in unstructured content that round-trips as a different
   value**, making every apply a write and every write a watch wake-up.
   `TestReconcileDoesNotChurnTheObservabilityObjects` reads `resourceVersion`s
   around a converged pass, and re-asserts the apply count first so that
   unchanged versions cannot mean "no apply went out".
9. **A non-deterministic dashboard render** (a Go map marshalled in randomised
   order) churning the ConfigMap on every pass. Same test.
10. **A user's pre-existing ConfigMap at the app's own name.** The dashboard is at
    `<name>-dashboard`, because `ForceOwnership` would otherwise seize it
    silently — the one owned object that does not reuse the CR's name.
11. **A Grafana `uid` that a `ManagedApp` name would break.** Names are DNS-1123
    *subdomains* and may contain dots; Grafana uids may not, and cap at 40. A
    SHA-256 prefix buys both.
12. **An object added to `ensureOwnedObjects` and forgotten in `tearDown`.**
    `ownedObjectStubs` builds one list used for both halves of the teardown claim
    and `t.Fatalf`s if its length ever disagrees with `ownedObjectCount`; envtest
    runs no garbage collector, so a forgotten delete cannot be masked by one.
13. **A `sidecar.opentelemetry.io/inject` value of `"true"`.** Unambiguous only
    when a namespace holds one collector; here it holds one per `ManagedApp`, so
    the value is the collector's own name.

### 4.2 What this does not prove

- **Nothing about telemetry.** §2.7.
- **The `up` series' label pair.** Marked `unverified` in the source.
- **The relationship between `templating.list[0]`/`[1]` and the two variables.**
  `renderDashboard` patches by **position**: `list[0]` gets the namespace,
  `list[1]` gets the name. Reordering the two entries in
  `dashboards/managedapp.json` would swap the values silently — every existing
  assertion (`title`, `uid`, JSON validity, `uid` prefix) would still pass, and
  every panel query would resolve `$namespace` to the app name. The structural
  checks (`len(list) != 2`, the two `map[string]any` assertions) catch a *missing*
  or *malformed* entry loudly and a *reordered* one not at all. A name-keyed
  lookup, or one assertion on the rendered `templating.list`, would close it; it
  is open today and is the cheapest gap in the milestone to close.
- **That the collector is actually injected.** No OpenTelemetry Operator runs
  anywhere; the annotation is asserted as a string on a pod template.
- **The `grafana_dashboard: "1"` convention.** Asserted as a label. No Grafana
  sidecar has ever looked at it here.
- **RBAC.** The manager runs out-of-cluster (ADR-0006) with no RBAC markers, so
  the question of whether a deployed operator may `get`/`list`/`watch`/`patch`
  ServiceMonitors, PrometheusRules, OpenTelemetryCollectors and ConfigMaps is not
  asked by anything in the repository. It is worth flagging that the rejected
  alternative (d) — `Owns(&corev1.ConfigMap{})` — would have carried a
  cluster-wide `list`/`watch` on ConfigMaps as a *permissions* cost on top of its
  memory cost, on the day RBAC does land.
- **`ownerReferenceMap`'s first two parameters.** Two positional `string`s,
  swappable without a compile error, guarded only by the golden documents. §3.3.

### 4.3 The process finding: where "exercised" was mistaken for "covered"

Worth recording separately, because it is a reasoning failure rather than a code
one. During design, a razor cut was **accepted** on the argument that the
existing bare-cluster e2e scenarios were a free negative pass for the
missing-CRD tolerance. The argument was made once, for a branch that has two
halves, and was true of one of them.

The tell, in hindsight, is available without running anything: *what would go red
if this branch were wrong?* For the delete half — a timeout in scenario (a),
because a wedged finalizer stops an object being deleted and the script waits for
exactly that. For the apply half — nothing, because no scenario reads a
`ManagedApp`'s `Ready` condition, and a swallow-everything reconciler and a
tolerate-`NoKindMatchError` reconciler produce byte-identical clusters there.

It was caught at verify rather than at review, which is the more expensive place,
and closing it took a full work package. The rule to carry: **"an existing test
covers this for free" is a coverage claim.** Price it the same way — name the
assertion that would fail, per branch, not per feature.

### 4.4 Bugs a Go newcomer would plausibly have written here

1. Pre-reading all six objects for symmetry, and shipping three live `GET`s and a
   cluster-wide ConfigMap informer per reconcile. §2.1.
2. "Fixing" that with `Owns(&corev1.ConfigMap{})`, which is the same watch plus a
   trigger. §2.2(d).
3. `"targetPort": desiredPort(app)` — an `int32` in unstructured content;
   compiles, panics `cannot deep copy int32` inside the reconcile. §3.3.
4. `"uid": app.UID` — a `types.UID` in unstructured content; same panic, and the
   type switch's `case string` is exactly why the explicit conversion is not
   redundant. §3.3.
5. `"labels": selectorLabels(app)` — a `map[string]string` in unstructured
   content; same panic again.
6. `readRecordingClient{kinds: []string{}}` with a value field, appending in a
   value-receiver method, and a test that passes with an empty recording. §3.4.
7. `reflect.TypeOf(obj).Name()` without `.Elem()` — `""` for a pointer type, so
   every read records the empty string.
8. Writing the fault injector as `obj.(*unstructured.Unstructured)` — which fails,
   because `client.Apply` receives the `*unstructuredApplyConfiguration` wrapper,
   not the object it embeds. The anonymous-interface assertion is what sees
   through the wrapper. §3.6.
9. Parsing the embedded dashboard once into a package-level map and patching it
   per app — cross-app contamination plus a data race. §3.5.
10. `//go:embed` with a blank line before the `var`, or with `import "embed"`
    unblanked — neither compiles, and the error messages point at different
    things. §3.5.
11. `dashboard["templating"].(map[string]any)` without comma-ok — a panic in the
    reconcile for a malformed file. §3.5.
12. Rendering the joined error into the Event unchanged and never noticing,
    because the only test injects a single failure. §3.2.
13. Assuming `errors.Join(err)` is `err` and comparing with `==`. §3.2.
14. Writing `errs = append(errs, f())` inside an `if err != nil` chain with early
    returns, reintroducing the "first failure hides the rest" behaviour the join
    exists to prevent.
15. Asserting on the built `*unstructured.Unstructured` rather than the read-back,
    and never learning that the CRD pruned a misspelled field. §2.6.
16. Stripping the CRD's own defaults out of the collector golden because "we did
    not set those". §2.6.
17. Counting `Created` events instead of collecting their kinds — six is not two,
    but two-with-the-wrong-two is the interesting failure. §2.3.
18. Adding an object to `ensureOwnedObjects` and forgetting `tearDown`, which
    envtest catches only because it runs no garbage collector to clean up after
    the omission.

---

## 5. Compared to what you know

**A controller-runtime informer is a read-through cache you did not ask for, and
`Owns()` is its `@Cacheable`.** The closest mainstream analogy is JPA's
first-level cache or Hibernate's session: a `find()` may be a map lookup or a
round trip, and which one is decided by configuration a long way from the call
site. Where the analogy breaks — and it breaks hard — is that a JPA cache miss
costs you one query, whereas a controller-runtime cache miss on an unwatched
typed kind costs you a **permanent cluster-wide subscription**, established
lazily, from inside a request handler. There is no ORM whose cache miss opens a
long-lived streaming connection and holds every row of the table in memory
afterwards.

**`errors.Join` is not `AggregateException`, and the difference is the default.**
.NET's `AggregateException` and Java's suppressed-exception chain are both
*exception types* you construct deliberately; `errors.Join` is a plain `error`
whose multiplicity is invisible at the type level. In .NET the call site sees
`AggregateException` in the type and can pattern-match on it. In Go the call site
sees `error` and can only find out by calling `Unwrap() []error` and checking
whether the method exists. That is exactly why the shape change in §2.5 was
silent — Go's type system did not have the vocabulary to make it loud.

**Embedding an interface in a struct is delegation without the boilerplate, and
it is not inheritance.** The nearest thing in TypeScript is a `Proxy` or an
object spread over a base; in Java it is the 40-line hand-written wrapper that
forwards every method, or a dynamic proxy. Go's promotion gives you the
forwarding for free and the override by shadowing. Where it breaks: there is no
virtual dispatch back into the outer type. If the embedded `client.Client`
internally called its own `Get`, it would call **its** `Get`, not
`readRecordingClient`'s — no `this` re-binding, no template-method pattern. You
intercept only what the *caller* calls through the outer value.

**Type-asserting to an anonymous interface has no equivalent in Java, C# or
TypeScript's runtime.** TypeScript's structural typing is compile-time only and
erased; Java needs `instanceof` against a nominal type. Go's is the only one of
the four where "does this value have a method with exactly this signature?" is a
runtime question with a cheap answer — and where a `*string` return versus a
`string` return makes two methods with the same name entirely different things.

**`//go:embed` is the resource-in-the-jar problem, solved at compile time.** Java
puts the file in the jar and you fetch it with `getResourceAsStream`, which can
fail at runtime and returns a stream you must remember to close. Go's version
fails at *build* time if the file is missing, gives you a `[]byte` or a `string`,
and there is no I/O and no error at read time. The cost is that the file must
live under the package directory (no `..`), which is why `dashboards/` is a
subdirectory of `internal/controller/` rather than of `config/`.

**`types.UID` is Kotlin's value class / Scala's `AnyVal` / TypeScript's branded
type, and it works.** One `string`-shaped field in `ownerReferenceMap`'s
signature cannot be passed the wrong `string`. Two more, both spelled `string`,
can be swapped freely. The lesson generalises well past Go: the *only* parameters
a signature protects are those with distinct types, and "make illegal states
unrepresentable" begins at making distinguishable things distinguishable.

---

## 6. Gotchas & idioms

- **`Owns(&T{})` starts an informer.** It is a subscription, not a declaration
  about ownership; `ownerReferences` are what establish ownership.
- **An unstructured `Get` is never cache-backed** under a default manager
  (`client.CacheOptions{Unstructured: false}`, set in `cluster.go`). It falls
  straight through to a live API call.
- **A cached `Get` on an unwatched *typed* kind lazily starts a cluster-wide
  informer** and blocks on `WaitForCacheSync` the first time.
  `cache.Options.ReaderFailOnMissingInformer: true` turns that into a loud
  `ErrResourceNotCached` instead — worth knowing exists.
- **`client.Apply` returns no `OperationResult`.** "Was it created?" is only
  answerable by comparing `resourceVersion`s around the call.
- **`errors.Join` discards nils and returns `nil` if all are nil**, so the happy
  path is a true nil interface.
- **`errors.Join`'s `Error()` separates with `"\n"`, except with exactly one
  member.** A single-failure test cannot see a multi-line rendering bug.
- **`errors.Join(err) != err`.** It always wraps; `errors.Is`/`As` walk it via
  `Unwrap() []error`, `==` does not.
- **All function arguments are evaluated before the call.** `errors.Join(f(), g())`
  runs both; there is no short-circuit.
- **`runtime.DeepCopyJSONValue` admits only `string`, `int64`, `bool`, `float64`,
  `nil`, `json.Number`, `map[string]any` and `[]any`,** and *panics* on anything
  else — at deep-copy time, not construction time.
- **A type switch matches the dynamic type exactly.** `types.UID` does not match
  `case string`; `type Foo string` does not match `case string`.
- **Reconcile panics are recovered by default** (`RecoverPanic` defaults to true),
  so a `DeepCopyJSON` panic is a requeued error and a stuck object, not a crashed
  manager.
- **A struct assigned into an interface field is copied**, and value-receiver
  methods get another copy — mutable state in a decorator must be a pointer.
- **Embedding shadows, it does not override.** `c.Client.Get(...)` is how you
  delegate; the embedded type's own internal calls do not route back to you.
- **`reflect.TypeOf` on an interface returns the dynamic type; `.Elem()` panics
  unless it is a pointer/slice/map/array/chan; `.Name()` is unqualified.**
- **`//go:embed` needs `_ "embed"`, no blank line, package scope, and a path that
  cannot escape the module.** The embedded `[]byte` is mutable.
- **Indexing a map with a missing key gives the zero value**, so one comma-ok
  assertion covers both "absent" and "wrong type". `len(nil-slice)` is `0`.
- **Maps are reference types.** A builder that mutates a returned map is safe only
  if the producer constructs a fresh one per call — and that is a property worth
  its own test.
- **Interface satisfaction is by exact signature.** `GetKind() string` and
  `GetKind() *string` are different methods, which is what makes the anonymous
  interface a usable discriminator.
- **A CRD prunes silently.** Asserting on what you sent proves the request; only
  a read-back proves what the server kept.

---

## 7. Check yourself

1. `ensureOwnedObjects` applies six objects and the suite asserts
   `counts.applies == 6` in three separate tests. Suppose you now add
   `Owns(&corev1.ConfigMap{})` to `SetupWithManager` and reinstate the dashboard
   pre-read. Which tests in `managedapp_envtest_test.go` fail, which stay green,
   and — the interesting part — what would the *production* manager do
   differently that no test in the repository can observe? Name the two distinct
   costs and say which one `TestReconcileDoesNotPreReadUnwatchedObjects` was
   written to catch.

2. Change `"targetPort": int64(desiredPort(app))` to
   `"targetPort": desiredPort(app)`. Before running anything: does
   `TestDesiredServiceMonitorClaimsExactlyItsOwnFields` fail, and if so with what
   *kind* of failure? Does `TestReconcileCreatesTheFourObservabilityObjects`
   fail, and where exactly does the failure originate — in the builder, in the
   client, or in the API server? Then say what a deployed manager would do, given
   that `RecoverPanic` defaults to true.

3. Delete the `strings.ReplaceAll(…, "\n", "; ")` from `Reconcile` and revert to
   `ensureErr.Error()`. Exactly one test fails. Which one, and why does
   `TestReconcileReportsARejectedServiceMonitorApply` — which injects a rejection
   into the same code path and reads the same Event — still pass? Answer in terms
   of `joinError.Error()`'s implementation.

4. `unservedObservabilityCRDApply` discriminates with
   `obj.(interface{ GroupVersionKind() schema.GroupVersionKind })` while
   `rejectingServiceMonitorApply` uses `obj.(interface{ GetKind() string })`.
   Explain why *both* correctly exclude the dashboard ConfigMap's apply, in terms
   of method sets, and predict what happens to each test if client-go changed
   generated apply configurations to return `GetKind() string`. Which of the two
   assertions in `TestReconcileToleratesObservabilityCRDsThatAreNotInstalled`
   would then fail first?

5. Swap the two entries of `templating.list` in
   `internal/controller/dashboards/managedapp.json` — namespace second, app
   first. Which existing test fails? Now write, in one sentence, the assertion
   you would add to close the gap, and say which of the three test tiers (unit
   golden, envtest read-back, live kind) it belongs in and why.

<details>
<summary>Answers</summary>

**1.** Failing: none, most likely — and that is the answer. `counts.applies`
stays 6 (a pre-read is a `Get`, not an apply); the ConfigMap would gain a
`Created` event, so the subtest "the two watched objects announce their creation,
once each" fails on `slices.Equal(created, []string{"Deployment", "Service"})`,
and `TestReconcileDoesNotPreReadUnwatchedObjects` fails on `"ConfigMap"` appearing
in `*readKinds`. Everything else stays green, including every teardown, golden and
churn test. In production the two costs are (i) a cluster-wide `LIST`+`WATCH` of
every ConfigMap in every namespace, held decoded in memory for the process
lifetime — with `Owns()` that is started eagerly at manager start, without it, it
is started lazily from inside a reconcile with a `WaitForCacheSync` stall on
first use; and (ii) with `Owns()`, reconcile triggering on every event for that
kind that carries a matching owner reference. Neither is observable in a suite
that drives the reconciler with an uncached envtest client, which is exactly why
the read-recording test exists: it converts an invisible runtime cost into a
discrete assertion about which kinds were `Get`.

**2.** The builder test **passes**. `checkAppliedFields` marshals the
`*unstructured.Unstructured` through `encoding/json`, which is perfectly happy to
encode an `int32` as `9090`, and the decoded comparison is between two `float64`s.
No deep copy happens, so the walker is never invoked. The envtest **fails**, and
it fails as a panic, not an assertion: the failure originates in the **client**,
on the write path, when the object is deep-copied before being sent —
`panic: cannot deep copy int32` out of `runtime.DeepCopyJSONValue`. This is the
whole reason the request-body tier cannot substitute for the envtest tier here. A
deployed manager would not crash: controller-runtime recovers reconcile panics by
default, converts the panic into an error, logs it with a stack trace and requeues
with backoff — so the `ManagedApp` never converges, reports
`Ready=False`/`ReconcileFailed`, and the operator sees a panic trace every few
seconds forever.

**3.** Only
`TestReconcileReportsASingleLineWarningWhenTwoOwnedAppliesAreRejected` fails, on
`strings.Contains(warning, "\n")` and on the `"; "` check.
`TestReconcileReportsARejectedServiceMonitorApply` injects exactly one rejection,
so `errs` contains one non-nil error, and `joinError.Error()` short-circuits:
`if len(e.errs) == 1 { return e.errs[0].Error() }`. No newline is ever produced,
so the flattening is a no-op and its absence is undetectable. That is the general
shape — a bug that lives in the plural is invisible to the singular case, and the
singular test is not a weaker test of it but no test of it at all.

**4.** `client.Apply` receives `*unstructuredApplyConfiguration`, which embeds
`*unstructured.Unstructured` and therefore promotes both `GetKind() string` and
`GroupVersionKind() schema.GroupVersionKind`. A generated typed configuration has
`GetKind() *string` and no `GroupVersionKind` method at all. Since interface
satisfaction requires an exact signature match, `GetKind() *string` does not
satisfy `interface{ GetKind() string }` — so the ConfigMap, Deployment and Service
all fall through both assertions. If client-go changed the generated method to
return `string`, `rejectingServiceMonitorApply` would still not bite the ConfigMap
(its `switch` only matches the ServiceMonitor and PrometheusRule kinds), but
`unservedObservabilityCRDApply` would depend on whether `GroupVersionKind()` was
also added; if it were, every typed apply would be answered with a
`NoKindMatchError`, and the first failure in
`TestReconcileToleratesObservabilityCRDsThatAreNotInstalled` would be
`getDeployment(ctx, t, namespace, app.Name)` — a `t.Fatalf` on a Deployment that
was never written — well before the `Ready=True` assertion. Loud, immediate, and
in the right place.

**5.** **None.** `TestRenderDashboardCarriesTheAppsIdentity` checks `uid` and
`title`; `TestDesiredDashboardConfigMap` checks the name, labels, owner reference,
data key and JSON validity; the envtest subtest checks `title` and that `uid`
starts with `bosun-`. Every one of them still passes with the two constant
variables' values transposed, and every panel query in a real Grafana would then
select `namespace="<app name>"`. The assertion to add: decode the rendered
dashboard and assert that the `templating.list` entry **named** `"namespace"`
carries `app.Namespace` in its `query` and `current.value`, and likewise for
`"app"` — keyed by name, never by position. It belongs in the **unit** tier
(`managedapp_objects_test.go`), because the claim is purely about what
`renderDashboard` computed: the API server stores the dashboard as an opaque
string inside a ConfigMap data key and neither validates nor prunes anything
inside it, so envtest can add nothing, and the live tier has no Grafana to render
it.

</details>

---

## 8. Further reading

- [`errors.Join`](https://pkg.go.dev/errors#Join) — three sentences that contain
  the nil-discarding rule and the newline in `Error()`; read it next to
  [`errors.Is`](https://pkg.go.dev/errors#Is) for how `Unwrap() []error` is
  traversed.
- [`embed`](https://pkg.go.dev/embed) — the package doc is the normative spec for
  `//go:embed`: the blank import, the "immediately preceding" rule, and the
  restrictions on patterns and paths.
- [Go spec: Type assertions](https://go.dev/ref/spec#Type_assertions) and
  [Type switches](https://go.dev/ref/spec#Type_switches) — why a defined type does
  not match `case string`, and why asserting to an interface literal is legal.
- [`sigs.k8s.io/controller-runtime/pkg/cache#Options`](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/cache#Options)
  — `ByObject`, `DefaultLabelSelector` and `ReaderFailOnMissingInformer`; the
  three knobs behind §2.2's alternatives (b), (e) and the loud-failure variant.
  Pair with
  [`client.CacheOptions`](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/client#CacheOptions)
  for the `Unstructured` flag.
- [Kubernetes: Server-Side Apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/)
  — field management, force ownership, and why the response does not tell you
  whether the object was created.

---

## Related decisions

The M6 decisions this lesson explains are being recorded as ADRs in
[`docs/adr/`](../adr/) concurrently, so they are named here by substance rather
than by number: *an owned object is pre-read only if the controller already
`Owns()` it* (§2.1–§2.3, including the closure of the `APIReader` option); *a
kind the cluster does not serve is not a failure to converge* (§2.4); *the
observability applies are joined and the Event is flattened at the recorder*
(§2.5); *dashboards are delivered by the controller as an owned, labelled
ConfigMap* (§3.5); and the SLO shape behind `desiredPrometheusRule` (§1, §2.7).

The standing decisions this milestone builds on:

[ADR-0013](../adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)
(server-side apply and the typed apply-configuration path the dashboard ConfigMap
takes) ·
[ADR-0022](../adr/0022-unstructured-apply-for-kinds-without-apply-configurations.md)
(unstructured apply for kinds with no Go type — extended to the three
observability kinds, along with both of its typing traps) ·
[ADR-0023](../adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
(vendored CRDs stay out of the kustomize overlay — why the e2e installs the three
new ones by file and only in scenario (c)) ·
[ADR-0026](../adr/0026-two-phase-ordered-teardown-for-paymentstack.md) (the
`meta.IsNoMatchError` tolerance on delete, whose wording `deleteOwned` follows) ·
[ADR-0016](../adr/0016-single-pass-teardown-behind-a-finalizer.md) and
[ADR-0017](../adr/0017-teardown-is-reported-with-events-not-only-logs.md) (one
teardown pass, narrated with events — the six `Deleted` events) ·
[ADR-0006](../adr/0006-out-of-cluster-run-target-no-rbac-markers.md) (the manager
runs out-of-cluster, which is why the RBAC cost of the rejected `Owns()` option
is not visible anywhere in the repo)

The prior art these lessons build on:

[Lesson 0002](0002-m1-level-triggered-reconciliation-and-fabricated-state.md) §2.2
(`Owns()` as level-triggering — §2.1 is the same call read as a read budget) and
§3.1 (embedding an interface in a struct; `readRecordingClient` is that pattern
pointed at reads instead of writes) ·
[Lesson 0003](0003-m2-server-side-apply-and-what-a-field-manager-owns.md) (why
every field of an apply configuration is a pointer — the `*string` return that
§3.6 uses as a discriminator) ·
[Lesson 0004](0004-m3a-finalizers-and-the-delete-that-waits.md) §3.3
(`errors.Join`, `%w` and operand evaluation — §3.2 is the same machinery meeting
a rendering constraint) ·
[Lesson 0005](0005-m3b-composing-kinds-you-have-no-types-for.md) §3.2 (JSON-typed
unstructured content and the `DeepCopyJSON` panic) and §3.4
(`meta.IsNoMatchError` and a custom `Is` — the predicate §3.1's tolerance branch
turns on) ·
[Lesson 0007](0007-m4b-proving-an-absence.md) (an absence assertion is vacuous
without a positive control — §3.4's read-budget test is that argument applied to
cost) ·
[Lesson 0009](0009-m5b-a-pure-render-and-a-hostile-ancestor.md) §2.3 (deep copy at
the boundary — §3.5's per-call re-parse) and §3.8 (the read-back *is* the
assertion — §2.6 extends it from pruning-and-defaulting to whole documents)
