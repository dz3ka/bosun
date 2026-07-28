# Lesson 0002: Level-triggered reconciliation, and the limits of fabricated state

- **Milestone:** M1 — `ManagedApp` reconciler, owned Deployment + Service,
  `Ready`/`Progressing` conditions, Events
- **Language:** Go 1.26 (controller-runtime v0.24.1, k8s.io/api v0.36.0)
- **Reading order:** `internal/controller/managedapp_objects.go` →
  `managedapp_controller.go` → `managedapp_objects_test.go` →
  `managedapp_envtest_test.go` → `api/v1alpha1/managedapp_types.go`

---

## 1. What we built

M0 shipped an API that nothing honoured. M1 makes it real: applying a
`ManagedApp` now produces a Deployment and a Service that carry an owner
reference back to the CR, and the CR reports what became of them —
`status.observedGeneration` plus `Ready` and `Progressing` conditions on a status
subresource, with Events (`Created`, `Available`, `ReconcileFailed`) narrating the
transitions a human would look for in `kubectl describe`. `spec.port` arrived in
the same milestone, because a Service has to publish something.

The code splits cleanly in two. `managedapp_objects.go` is **pure**: given a
`ManagedApp`, what should the Deployment and Service look like
(`setDeploymentSpec`, `setServiceSpec`); given an observed Deployment and an
ensure error, what should the conditions say (`deriveConditions`). Nothing in it
touches a client, a context or an API server. `managedapp_controller.go` is the
**effectful** half: read the CR, drive both objects through
`controllerutil.CreateOrUpdate`, apply the derived conditions, write status once,
return. 266 lines of pure code, 198 of impure, and roughly 1500 lines of test
around them.

What makes M1 worth a lesson is not that a controller reconciles — every
kubebuilder tutorial gets that far. It is two verification failures found by
running the thing. First: the planned idempotence assertion (compare
`resourceVersion` before and after a second reconcile) **passed with the hot-loop
guard deliberately deleted**, because the API server silently drops a no-op
update without bumping the version. Second, and larger: a `kubectl` acceptance run
against a real kind cluster found that a bad image tag left the CR reporting
`Ready=True`/`Progressing=False` **forever** — and the first fix, whose unit test
went green, left the live cluster just as broken. Both failures share a root
cause, and it is the meta-lesson of the milestone: *a test that fabricates the
state it asserts on can only ever confirm your model of the system, never correct
it.*

---

## 2. The design decision

### 2.1 The pure-function pivot

**The problem.** Status derivation is where the interesting logic lives and where
the interesting bugs are: a truth table over four `Deployment.Status` counters,
`metadata.generation` vs `status.observedGeneration`, and an error path. The
obvious place to write it is inline in `Reconcile`, where all of it is already in
scope. Testing it there means an API server per row of the table.

**The chosen approach.** Extract it into a function with no receiver and no I/O:

```go
func deriveConditions(app *ManagedApp, dep *appsv1.Deployment, ensureErr error) []metav1.Condition
```

Everything the decision depends on is a parameter. `TestDeriveConditions`
(`managedapp_objects_test.go:110-262`) is then an eleven-row table that runs in
microseconds with no control plane, and envtest is left responsible for exactly
one thing: **persistence** — that conditions written this way survive a round trip
through the status subresource, that owner references land, that `resourceVersion`
behaves. That division is what makes the whole test strategy affordable, and it is
the decision every other one in this milestone leans on.

The same shape applies to the object builders. `setDeploymentSpec(app, dep)`
mutates a struct; whether that struct came from an API server or from a literal in
a test is not its business. So `TestSettersAreIdempotent`
(`managedapp_objects_test.go:493-539`) can assert the property that actually
matters — *applying the setter twice is a fixed point* — with `reflect.DeepEqual`
and no cluster.

This is hexagonal architecture with the ports left implicit: the pure core is a
package-private set of functions rather than a domain module behind an interface,
because in Go the cheapest boundary is a function signature, not a type.

### 2.2 Level-triggered, never polled

**The problem.** The reconciler needs to notice when the Deployment it created
becomes available. The tempting answer, and the one most tutorials show, is
`return ctrl.Result{RequeueAfter: 10 * time.Second}, nil`.

**The chosen approach.** `Reconcile` never returns a non-zero `Result`. Instead,
`SetupWithManager` declares:

```go
return ctrl.NewControllerManagedBy(mgr).
    For(&platformv1alpha1.ManagedApp{}).
    Owns(&appsv1.Deployment{}).
    Owns(&corev1.Service{}).
    Complete(r)
```

`Owns()` installs an informer on Deployments and Services, and for every event maps
the object back through its **controller** owner reference to a
`reconcile.Request` for the parent `ManagedApp`. When the Deployment's status
changes — a replica becomes available, a pod dies — that is a watch event, and it
enqueues a reconcile. That is precisely the signal a `RequeueAfter` would be
guessing at, delivered when it happens instead of on a timer.

Polling *on top of* a level-trigger is the hot-loop anti-pattern: you get the watch
event anyway, plus a timed one, plus (if the reconcile writes unconditionally) a
self-inflicted event from your own write. The rate is bounded only by the rate
limiter, and the symptom in the field is a controller pinning a CPU and an API
server audit log full of identical no-op requests. `reconcileOnce`
(`managedapp_envtest_test.go:262-277`) fails the test if `RequeueAfter != 0`, so
the property is pinned rather than merely intended.

**Alternatives that lost:**

- **`RequeueAfter` polling.** Rejected as above. Its legitimate uses are things a
  watch cannot express: an external system with no event stream, a certificate
  expiry, a backoff you own. None apply here.
- **A `Degraded` condition** (listed in the PRD alongside `Ready`/`Progressing`).
  Deferred *with a named trigger*: `Degraded` is a claim that a rollout is **stuck**
  rather than merely slow, and telling those apart requires the Deployment's own
  `ProgressDeadlineExceeded` condition, which nothing here reads yet. Shipping it
  now would mean raising it on guesswork, or on facts `Ready=False` already
  carries. "Deferred until X exists" is a decision; "not done yet" is a backlog
  item.
- **Server-side apply now.** `CreateOrUpdate` is a read-modify-write loop; SSA is a
  declarative statement of field ownership. SSA is strictly better for drift
  correction and it is M2's scope. Doing it in M1 would have meant learning two
  things at once and would have obscured why `CreateOrUpdate`'s mutate-function
  contract is shaped the way it is (§3.2).
- **A `Scheme` field on the reconciler.** kubebuilder's scaffold has one. Removed:
  the embedded `client.Client` already exposes `Scheme()`, and a second field can
  only ever *disagree* with the scheme the client actually encodes and decodes
  with. Two sources of truth for one fact, where one is unreachable from the code
  path that matters.
- **A shared `internal/testenv` package** to hold the duplicated `TestMain` /
  envtest bootstrap. Rejected at two occurrences — a helper package that exists to
  serve two callers usually gets shaped by the first one — with the trigger written
  down: a third envtest package.
- **RBAC markers.** Omitted, consistently with ADR-0001: the manager runs
  out-of-cluster under a developer's kubeconfig, so there is no in-cluster identity
  for a Role to describe, and controller-gen is not invoked with `rbac:roleName`
  anyway. Unexercised RBAC is a claim with no test behind it.

### 2.3 Narrowing the ownership claim instead of widening the drift correction

The acceptance run raised a real question: bosun's `setDeploymentSpec` does not
touch `Command`, `Env` or `Resources`, so a human who adds an env var to the owned
Deployment keeps it forever. Should the reconciler zero them?

**No** — and the reasoning generalises. Zeroing them would mean maintaining a
hand-written list of "fields bosun asserts are empty", which is exactly the list
server-side apply computes for you from a field-ownership ledger. Writing that list
in M1 means deleting it in M2. So the *claim* was narrowed instead: the README now
states precisely which fields bosun owns and puts back, and says the rest is left
as found. A documented narrow guarantee beats an undocumented broad one that is
about to be reimplemented.

---

## 3. Language deep-dive

### 3.1 Embedding an interface in a struct: `ManagedAppReconciler` and `writeCountingClient`

`managedapp_controller.go:38-45`:

```go
type ManagedAppReconciler struct {
	client.Client

	Recorder record.EventRecorder
}
```

`client.Client` is an **interface**, and it is embedded in a struct with no field
name. Two consequences, both load-bearing.

**Method promotion.** Every method in the interface's method set is promoted onto
`*ManagedAppReconciler`. That is why the code writes `r.Get(...)`, `r.Status()`
and `r.Scheme()` with no intermediate field. It also means
`*ManagedAppReconciler` itself *satisfies* `client.Client` — implicitly, with
nothing declaring it. The compiler resolves `r.Get` by finding exactly one `Get`
at the shallowest embedding depth; a same-named method declared directly on
`ManagedAppReconciler` would **shadow** the promoted one rather than conflict with
it. (Two embedded types both providing `Get` at the same depth is the case that
does not compile, and only at the call site — Go resolves ambiguity lazily.)

**A nil embedded interface is a nil-pointer panic waiting at the first call.** The
zero value of `ManagedAppReconciler` has a nil `Client` and a nil `Recorder`.
`cmd/main.go:59-62` populates both from the manager. This is the Go analogue of an
un-injected dependency, except there is no framework to fail fast for you: the
struct constructs fine and panics on first use. The comment on `Recorder`
(`:41-43`) makes the choice explicit — a nil recorder *panics* rather than
silently dropping the operator's only user-facing narration, and that is
considered the better failure.

Now the same mechanism used for something more interesting.
`managedapp_envtest_test.go:169-214`:

```go
type writeCountingClient struct {
	client.Client

	// A pointer because the wrapper is stored by value in the reconciler and
	// controller-runtime hands it around by value too.
	writes *int
}

func (c writeCountingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	*c.writes++
	return c.Client.Create(ctx, obj, opts...)
}
```

This is the **decorator** pattern, and Go's embedding makes it nearly free: the
wrapper overrides four methods (`Create`, `Update`, `Patch`, and `Status()`
returning a wrapped `SubResourceWriter`) and inherits the other dozen from the
embedded value. Compare the Java version — implement the interface, forward
fifteen methods by hand, or reach for a dynamic proxy.

Three details worth pinning down:

- **`c.Client.Create` is not `super.create`.** Embedding is composition; there is
  no virtual dispatch. If some *other* method of the underlying client internally
  called `Create`, it would call the concrete client's own method, not the
  wrapper's. Go has no way to express "and all internal calls go through me
  too." Here it does not matter, because the reconciler calls `Create` directly —
  but assuming otherwise is the classic mistake when a Java or Python developer
  first reaches for embedding as inheritance.

- **The receiver is a value, and the counter is a pointer.** `writeCountingClient`
  is copied when it is stored in the reconciler and again whenever
  controller-runtime passes it around. A plain `writes int` field with a value
  receiver would increment a *copy* and the test would always see zero; with a
  pointer receiver, the wrapper would no longer be usable where a `client.Client`
  value is expected without taking its address everywhere. `*int` sidesteps both:
  the pointer is copied, the pointee is shared. This is the same reasoning as
  `sync.Mutex` "do not copy after first use", inverted — make the mutable part
  something copying does not duplicate.

- **`Status()` returns an interface, so it can be wrapped too.**
  `writeCountingStatusWriter` (`:201-214`) embeds `client.SubResourceWriter` and
  overrides only `Update`. Without this, the status write — the one most likely to
  cause a hot loop — would be invisible to the counter, and the whole test would
  be theatre.

### 3.2 `CreateOrUpdate` and the closure contract

`managedapp_controller.go:134-145`:

```go
dep := &appsv1.Deployment{ObjectMeta: key}
op, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
	setDeploymentSpec(app, dep)
	// Inside the mutate function, not around it: on a create the object does
	// not exist yet, and on an update CreateOrUpdate compares before and
	// after, so an owner reference added outside would never be persisted.
	return controllerutil.SetControllerReference(app, dep, r.Scheme())
})
```

What `CreateOrUpdate` actually does, in order:

1. `Get` into `dep` using its name/namespace. On `NotFound`: run the mutate
   function, `Create`, return `OperationResultCreated`.
2. Otherwise `dep` now holds the **live object** — including everything the API
   server defaulted and everything third parties wrote. Deep-copy it.
3. Run the mutate function, which mutates `dep` in place.
4. `equality.Semantic.DeepEqual(copy, dep)` → if equal, return
   `OperationResultNone` **and issue no write**. Otherwise `Update` and return
   `OperationResultUpdated`.

Three language points fall out of that.

**The closure is `func() error` — it takes nothing and returns only an error.**
Everything it needs comes from the enclosing scope by **capture**: `app` (the
loop-free function parameter) and `dep` (the local pointer). Go closures capture
*variables*, not values, so the closure and the caller reference the same `dep`
pointer variable; after `CreateOrUpdate` returns, the caller reads the mutated,
server-refreshed object out of the same variable. That is why
`ensureOwnedObjects` can `return dep, nil` and the caller sees live status.
Closing over a variable that is later reassigned is a hazard in general — the
pre-Go-1.22 loop-variable trap is the famous case — but here the variable is
written once.

**Step 4 is why the setters must be a fixed point.** If `setDeploymentSpec`
produced *any* difference on an unchanged object, `CreateOrUpdate` would issue an
`Update`, the update would bump `resourceVersion`, the watch would fire, and the
controller would reconcile again — forever. That is the hot loop, and
`TestSettersAreIdempotent` is the direct guard against it. Note the test applies
the setter to `liveDeployment()`, a hand-built approximation of what the API
server returns *with its defaults filled in* — because "idempotent on an empty
struct" is a much weaker claim than "idempotent on the live object."

**Step 2 is why the setters mutate rather than assign.**
`managedapp_objects.go:128-141`:

```go
if len(dep.Spec.Template.Spec.Containers) == 0 {
	dep.Spec.Template.Spec.Containers = []corev1.Container{{}}
}
dep.Spec.Template.Spec.Containers = dep.Spec.Template.Spec.Containers[:1]

container := &dep.Spec.Template.Spec.Containers[0]
container.Name = containerName
container.Image = app.Spec.Image
container.Ports = []corev1.ContainerPort{{
	ContainerPort: desiredPort(app),
	Protocol:      corev1.ProtocolTCP,
}}
```

`container := &dep.Spec.Template.Spec.Containers[0]` takes the **address of a slice
element** — a pointer directly into the backing array. Assignments through it
mutate the slice in place, leaving `ImagePullPolicy`, `TerminationMessagePath`,
`TerminationMessagePolicy` and everything else the API server defaulted exactly as
found. The alternative, `Containers = []corev1.Container{{Name: ..., Image: ...}}`,
replaces the slice with a fresh one whose other fields are Go zero values; the
API server re-defaults them on write, the object differs before and after, and
every reconcile becomes a write. **The empty string is not "leave this alone" — it
is "set this to empty," and the diff engine cannot tell the difference.**

`Containers[:1]` is a **re-slice**, not a copy: same backing array, length forced
to 1, capacity untouched. It expresses the one structural claim bosun makes about
the list — a ManagedApp is one container — without disturbing element 0. (Two
notes: taking `&slice[0]` is only safe while nothing reallocates the slice, which
is why the address is taken *after* the truncation; and re-slicing does not zero
the dropped elements, so any pointers they hold stay reachable until the slice
itself is collected. Irrelevant at this size, a real leak in a long-lived buffer.)

`setServiceSpec` (`:152-166`) is the same idea with sharper teeth: assigning a
whole `corev1.ServiceSpec` would blank `ClusterIP`, which the API server assigns
and treats as **immutable**. Every update would then be rejected — not once, but
on every reconcile, forever, with an error message about an immutable field that
tells you nothing about the wholesale assignment that caused it.
`TestSetServiceSpecPreservesServerAssignedFields` (`managedapp_objects_test.go:453`)
is the regression guard.

And `setOwnedObjectLabels` (`managedapp_objects.go:72-81`) applies the same rule to
a map:

```go
labels := obj.GetLabels()
if labels == nil {
	labels = map[string]string{}
}
for key, value := range selectorLabels(app) {
	labels[key] = value
}
obj.SetLabels(labels)
```

Key by key, never `obj.SetLabels(selectorLabels(app))`. Argo, Helm and kubectl all
stamp labels on objects they touch; a wholesale assignment deletes theirs on every
pass, and you have a write-fight between two controllers, each undoing the other,
at rate-limiter speed. The `nil` check is required because **a nil map is readable
but not writable in Go**: `labels["k"]` on a nil map returns the zero value, and
`labels["k"] = v` panics with "assignment to entry in nil map." Reading and writing
are asymmetric, which is a genuine Go sharp edge.

Finally, `SetControllerReference` **inside** the closure rather than around it. On
a create the object does not exist yet, so there is nothing to set it on outside;
on an update, anything set outside the closure happens after step 4's comparison —
it would be in the in-memory object and never in the write. The closure is not a
convenience, it is the transaction boundary.

### 3.3 Error semantics *are* the retry policy

`managedapp_controller.go:52-113`, the whole of `Reconcile`, has one status write
and one return. Start at the top:

```go
var app platformv1alpha1.ManagedApp
if err := r.Get(ctx, req.NamespacedName, &app); err != nil {
	return ctrl.Result{}, client.IgnoreNotFound(err)
}
```

`client.IgnoreNotFound` returns `nil` for a `NotFound` and the error otherwise. A
`NotFound` here means the CR was deleted between the watch event and this read —
normal, not an error, and requeueing would just repeat the same lookup. Owner
references let the API server's garbage collector remove the Deployment and
Service, so there is nothing to clean up and therefore **no finalizer**. A
finalizer that duplicates the platform's own cleanup is a hook that can only add
failure modes (and, done wrong, wedges the object in `Terminating` forever).

Then the contract that matters. controller-runtime's `Reconcile` returns
`(ctrl.Result, error)`, and the combinations mean:

| Return | Meaning |
|--------|---------|
| `ctrl.Result{}, nil` | done; wait for the next watch event |
| `ctrl.Result{}, err` | failed; requeue with **exponential backoff** from the rate limiter, log it, increment `controller_runtime_reconcile_errors_total` |
| `ctrl.Result{RequeueAfter: d}, nil` | done for now; requeue in `d` regardless of events |

So `return ctrl.Result{}, err` is not "report an error." It *is* the retry policy —
the default workqueue rate limiter goes 5ms, 10ms, 20ms … capped at 1000s, per
object, and resets when the object reconciles cleanly. Swallowing an error and
returning `ctrl.Result{}, nil` does not just hide it from the metric; it tells the
controller "this object is settled," and nothing retries until the next unrelated
event.

`managedapp_controller.go:108-113`:

```go
return ctrl.Result{}, errors.Join(ensureErr, statusErr)
```

`errors.Join` (Go 1.20+) returns `nil` if every argument is `nil`, the single error
if exactly one is non-nil, and otherwise a wrapper implementing
`Unwrap() []error` — the multi-error form that `errors.Is` and `errors.As`
traverse as a tree. It is used here because both halves can genuinely fail in one
pass, and dropping either would hide it from both the logs and the metric. The
alternative shapes — return the first, or `fmt.Errorf("%w; %v", a, b)` — either
lose an error or make one of them un-inspectable by `errors.Is`.

The wrapping underneath uses `%w`:

```go
statusErr = fmt.Errorf("update status of ManagedApp %s: %w", req.NamespacedName, err)
...
return nil, fmt.Errorf("ensure Deployment %s/%s: %w", app.Namespace, app.Name, err)
```

`%w` preserves the error *chain*, so `apierrors.IsConflict(err)` upstream still
matches through the wrapper (apimachinery's helpers use `errors.As` internally).
`%v` would flatten it to a string and break every typed check. The convention in
the messages — lowercase, no trailing punctuation, `context: %w` — is the Go
standard: errors are composed by callers, so each layer contributes a clause, not
a sentence. `TestReconcileReportsAServiceNameTheAPIServerRejects`
(`managedapp_envtest_test.go:712`) asserts the wrapper's *clause* ("ensure
Service") rather than the API server's wording, which is the same granularity
lesson as M0's `apierrors.IsInvalid`.

Now the guard that prevents the controller feeding itself,
`managedapp_controller.go:70-106`:

```go
statusChanged := app.Status.ObservedGeneration != app.Generation
app.Status.ObservedGeneration = app.Generation

var ready metav1.Condition
var readyChanged bool
for _, condition := range deriveConditions(&app, dep, ensureErr) {
	changed := meta.SetStatusCondition(&app.Status.Conditions, condition)
	statusChanged = statusChanged || changed
	if condition.Type == platformv1alpha1.ConditionReady {
		ready, readyChanged = condition, changed
	}
}

var statusErr error
if statusChanged {
	if err := r.Status().Update(ctx, &app); err != nil {
		...
```

`meta.SetStatusCondition` takes `*[]metav1.Condition` — a pointer to a slice, not a
slice — because it may **append**, and append can reallocate; a function that
received the slice by value could not make the caller see a new backing array. It
upserts by `Type`, owns `LastTransitionTime` (advancing it only when `Status`
actually flips, which is why `deriveConditions` deliberately leaves that field
zero), and returns whether it changed anything.

Trusting that boolean rather than diffing by hand is the point. If the guard were
dropped and `Status().Update` ran unconditionally, every reconcile would bump the
CR's `resourceVersion`, the `For(&ManagedApp{})` watch would fire on its own write,
and the controller would reconcile itself in a loop with no external input. The
comment at `:86-89` calls this "a correctness guard, not an optimisation," which is
the right framing: the cost is not wasted requests, it is non-termination.

One honest trade-off: `Status().Update` sends the whole object with its
`resourceVersion`, so a concurrent writer produces a `Conflict` — which here
becomes a returned error, a backoff and a retry. Correct, but it counts in
`reconcile_errors_total`, so a busy object shows "errors" that are really
optimistic-concurrency retries. The production-grade alternative is a status
`Patch` (merge or SSA), which M2's server-side apply work brings anyway.

Note also the ordering at `:100-104`: the `Available` event is emitted **after**
the status write succeeds, so the event can never claim an availability a reader
cannot go and verify. Events are best-effort and lossy; conditions are the durable
record. Getting the order backwards produces the worst artefact in an operator —
a `kubectl describe` that contradicts itself.

### 3.4 `deriveConditions`: two questions, four counters, and the trap at one replica

This is the heart of the milestone. `managedapp_objects.go:241-263`:

```go
switch {
case dep.Status.ObservedGeneration < dep.Generation:
	progressing.Status, progressing.Reason = metav1.ConditionTrue, reasonRolloutInProgress
	progressing.Message = fmt.Sprintf("Deployment %s/%s has not observed generation %d yet (last observed %d)", ...)
case dep.Status.AvailableReplicas < desired:
	progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionTrue, reasonRolloutInProgress, availability
case dep.Status.UpdatedReplicas < desired || dep.Status.Replicas > dep.Status.UpdatedReplicas:
	progressing.Status, progressing.Reason = metav1.ConditionTrue, reasonRolloutInProgress
	progressing.Message = fmt.Sprintf("%d/%d replicas updated to the current pod template, %d running in total (%s)", ...)
default:
	progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonAvailable, availability
}
```

**The Go form first.** This is an *expressionless* `switch` — `switch { case cond: }`
— Go's replacement for `if/else if` chains. Cases do not fall through by default
(no `break` needed), and they are evaluated top to bottom, so **order encodes
priority**: "has the Deployment even seen this spec?" outranks "are replicas
missing?" outranks "is the rollout outstanding?". The multiple-assignment form
`a.X, a.Y, a.Z = v1, v2, v3` evaluates all right-hand sides before assigning any,
which here is just compactness — but it is the same rule that makes `a, b = b, a`
a legal swap.

**Now the domain, because the Go was never the hard part.** `Deployment.Status` has
four counters and they answer four different questions:

| Field | Question it answers |
|-------|---------------------|
| `Replicas` | how many pods exist, across **all** ReplicaSets of this Deployment, of any template |
| `UpdatedReplicas` | how many of those run the **current** pod template |
| `ReadyReplicas` | how many are passing their readiness probe |
| `AvailableReplicas` | how many have been ready for at least `minReadySeconds` |

`Ready` is derived from `AvailableReplicas` alone (`:233-239`). Deliberately: a
`Ready=True` on a workload with zero running pods is a lie in the field an operator
reads first. Equally deliberately, `Ready` does **not** dip when
`ObservedGeneration` lags — see the table row "stale observedGeneration behind a
fully available old ReplicaSet" (`managedapp_objects_test.go:149-156`). Across a
routine spec edit the old ReplicaSet keeps serving every request; a `Ready` that
flapped `False` there would trip `kubectl wait --for=condition=Ready` and every
alert built on it, for a workload that never stopped working.

**The bug, and why the first fix did not fix it.** The kind acceptance run pointed
`spec.image` at a tag that does not exist. Expected: `Ready` stays `True` (the old
pod is fine), `Progressing` stays `True` (the new revision is wedged). Observed:
`Ready=True`, `Progressing=False`, forever — because `Progressing` was derived from
availability, and availability never dipped.

First fix: add `UpdatedReplicas < desired`. Its unit test passed. **The live
cluster was still broken.** Here is why, and it is worth working through:

A Deployment's default strategy is `RollingUpdate` with `maxSurge: 25%` and
`maxUnavailable: 25%`. Kubernetes rounds **maxSurge up** and **maxUnavailable
down**. At `replicas: 1`:

- `maxSurge = ceil(1 × 0.25) = 1`
- `maxUnavailable = floor(1 × 0.25) = 0`

So the rollout may add one extra pod and may not take the old one away. The new
ReplicaSet creates its pod immediately — the pod *exists* the moment the API server
accepts it — and `UpdatedReplicas` counts pods that **exist** with the current
template, not pods that work. Within milliseconds:

```
desired = 1
Replicas          = 2   (old pod + new ImagePullBackOff pod)
UpdatedReplicas   = 1   (the broken new pod counts!)
AvailableReplicas = 1   (the old pod, still serving)
```

`UpdatedReplicas < desired` is `1 < 1` — false. The check the unit test proved is
blind to the state the cluster actually reaches. The working fix adds the second
clause, `Replicas > UpdatedReplicas` — *old replicas have not been retired* — which
is `2 > 1`, true. Both rows now live in the table
(`managedapp_objects_test.go:181-204`), and the comments record which cluster
observation each one came from.

Both clauses are necessary in both directions, and the third relevant row proves
it: during a **scale-down** from 3 to 1, every remaining pod carries the current
template, so `Replicas` and `UpdatedReplicas` descend together and the second
clause stays false — otherwise a drain would read as a rollout
(`managedapp_objects_test.go:237-244`). Together the two clauses plus the
`ObservedGeneration` gate are exactly what `kubectl rollout status` checks. That
convergence is not a coincidence; it is evidence the model is now the right one.

The `desired` used throughout is the **in-cluster** `dep.Spec.Replicas`, not the
CR's `app.Spec.Replicas` (`:225-231`). During a scale-down the Deployment's own
spec is what the rollout is converging to and what `AvailableReplicas` is reported
against; using the CR's value would compare counters from two different worlds
whenever the two disagree — which is precisely the window in which status matters.

### 3.5 Manager lifecycle: a goroutine, a buffered channel, and `t.Cleanup`

`managedapp_envtest_test.go:795-805` is the only place M1 spawns a goroutine, and
it is worth reading closely because it is the shape you will write dozens of times.

```go
stopped := make(chan error, 1)
go func() { stopped <- mgr.Start(ctx) }()
t.Cleanup(func() {
	if err := <-stopped; err != nil {
		t.Errorf("manager exited with error: %v", err)
	}
})

if !mgr.GetCache().WaitForCacheSync(ctx) {
	t.Fatal("manager cache did not sync")
}
```

- `mgr.Start(ctx)` **blocks** until `ctx` is cancelled, so it has to run on its own
  goroutine. It returns an error, and a goroutine's return value is unreachable —
  a channel is how you get it back. This is the standard "run and join" idiom; Go
  has no `Thread.join()` returning a value, and no `Future`.
- The channel is **buffered with capacity 1**. If it were unbuffered and the test
  failed before reaching the cleanup, the send would block forever and the
  goroutine would leak for the rest of the process. With a buffer, the send always
  completes and the goroutine always exits. *Buffer size one is how you make a
  send that nobody may ever receive safe.*
- `t.Cleanup` receiving from the channel is simultaneously the **join** and the
  error check. Go 1.24's `t.Context()` is cancelled **just before** cleanups run,
  so by the time the receive executes, `Start` has been asked to stop; the receive
  then waits for it to finish. No leaked manager racing the next test, and no
  interleaved API traffic from a controller that outlived its namespace.
- The error is reported with `t.Errorf`, **not** `t.Fatalf`, and it is reported
  from the *test's own* goroutine. Lesson 0001 §6 predicted this would bite in M1:
  `t.Fatal` calls `runtime.Goexit()`, which terminates the calling goroutine only —
  from a spawned goroutine it kills that goroutine, never marks the test failed
  properly, and the test may finish and report PASS. Here the check runs on the
  test goroutine in a cleanup, so `Errorf` is correct and `Fatalf` would also have
  been legal.
- `WaitForCacheSync` before creating any objects: a manager whose informers have
  not synced will not see a `ManagedApp` created a millisecond later, and the test
  would flake on a machine under load. Waiting for a readiness signal beats
  sleeping.

Two more things this test earns its keep for. `cache.Options{DefaultNamespaces:
{namespace: {}}}` confines the running manager to its own namespace so it cannot
race the objects the direct-invocation tests create — genuine test isolation
between a *background process* and the rest of the suite, not just between fixtures.
And `SkipNameValidation` (`:770-779`) is needed because controller-runtime keeps a
**process-global** registry of controller names to catch duplicate registration;
under `go test -count=2` the second manager would be rejected. Production keeps the
check. Global mutable state in a library is a testability tax, and the honest fix is
the library's escape hatch, not a workaround in the code under test.

---

## 4. What would break

### 4.1 The idempotence test that could not fail

The plan was: reconcile, record `resourceVersion` of the Deployment, Service and
`ManagedApp`, reconcile again, assert the versions are unchanged. Reasonable, and
it is what most operator suites do.

It was validated the way lesson 0001 insists on — by deliberately breaking the
subject. The `if statusChanged` guard in `Reconcile` was removed, so the reconciler
wrote status on **every** pass. **The test still passed.**

Why: the API server compares an incoming `Update` against the stored object, and if
the result is byte-identical it stores nothing and returns the existing object
**without bumping `resourceVersion`**. The write really happened — a request went
over the wire, etcd was consulted, the audit log recorded it — but the observable
the test chose is blind to it. And "a request per reconcile" is the thing that
matters, because a controller that writes on every pass is one condition-flap away
from a self-sustaining loop.

The fix is `writeCountingClient` (§3.1): wrap the client, count `Create`, `Update`,
`Patch` and `Status().Update`, and assert **zero writes** on the second reconcile
(`managedapp_envtest_test.go:538-540`). The `resourceVersion` assertions were kept
as the user-visible half of the same claim, and `*writes == 0` on the *first*
reconcile is asserted too (`:525-527`) — a counter that never increments would make
the whole test vacuous.

Two transferable rules:

1. **Assert on the thing you actually care about**, not on a proxy that usually
   correlates with it. The claim was "no write is issued." `resourceVersion` is a
   claim about "no change is persisted." Those differ exactly in the case that
   matters.
2. **Prove the test can fail.** The only reason this was caught is that someone
   deleted the guard and watched for red. A green test whose failure mode has never
   been observed is a hypothesis, not evidence.

### 4.2 envtest's ceiling, and the bug that lived under it

envtest starts **etcd and kube-apiserver, and nothing else**. No
kube-controller-manager, no scheduler, no kubelet. Concretely:

- Creating a Deployment creates **no ReplicaSet** and **no pods**. Its
  `status` stays all zeros forever.
- Deleting a namespace leaves it `Terminating` forever, which is why
  `newNamespace` (`managedapp_envtest_test.go:152-160`) never deletes one.
- Garbage collection of owned objects does not run either — so "delete the CR and
  the Deployment goes away" is *not* provable here, only the owner reference that
  would cause it (`assertControllerOwnedBy`, `:351-377`).
- The one test that needs an available Deployment (`:637-693`) **writes the
  Deployment's status itself**, playing the part of the missing controller.

That last line is the ceiling, stated plainly: **replica counts exist in envtest
only because the tests fabricate them.** And a fabricated fixture is written from
the author's mental model of the system. If the model is wrong, the fixture is
wrong in exactly the same way, the assertion is wrong in exactly the same way, and
the test goes green with perfect internal consistency.

That is precisely what happened in §3.4. The `UpdatedReplicas < desired` fix had a
unit test, the unit test fabricated `(replicas=1, updated=0, available=1)`, and the
assertion passed — while the real cluster sat at `(replicas=2, updated=1,
available=1)`, a state the author did not know existed because he did not know
maxSurge rounds up at one replica. **A test built on fabricated state can confirm
your model of the system; it can never correct it.**

The corrective is the acceptance run against a real kind cluster with a real
kube-controller-manager: `kubectl apply`, break the image tag, watch the
conditions. That is the only step in the loop capable of telling you a fact you did
not already believe. It is slow, manual and unglamorous, and it is why it exists.
Once the real state was observed, it went back into the fast table as two new rows
with comments naming their provenance — the acceptance run *generates* cheap tests;
it does not replace them.

The general form, well outside Kubernetes: any test whose fixture is a hand-written
approximation of an external system — a stubbed HTTP response, a fake clock, a
hand-rolled DB row, a mocked SDK — inherits every misconception you hold about that
system. Contract tests, recorded interactions and periodic real-integration runs
are all answers to the same problem.

### 4.3 The failure modes this design does handle

- **Self-feeding status loop** — the `statusChanged` guard (§3.3), pinned by the
  write counter.
- **Write-per-reconcile on the owned objects** — idempotent setters as a fixed
  point, pinned by `TestSettersAreIdempotent` on a *live-shaped* object.
- **Immutable-field rejection forever** — `setServiceSpec` never blanks
  `ClusterIP`; `selectorLabels` is stable for the object's life because
  `spec.selector` on a Deployment cannot be changed after creation (changing
  `managedByLabelValue` would orphan every existing Deployment — the comment at
  `managedapp_objects.go:44-46` says so).
- **Label vandalism** — foreign labels survive
  (`TestSettersPreserveForeignLabelsOnTheOwnedObjects`).
- **An unenumerable fleet** — labels are stamped on the owned object's *own*
  `metadata.labels`, not only on `spec.selector` and the pod template. This was
  found by running `kubectl get deploy,svc -l app.kubernetes.io/managed-by=bosun`
  and getting nothing back: a label selector matches `metadata.labels` and nothing
  else.
- **A CR name a Service will not accept** — a `ManagedApp` name is a DNS-1123
  *subdomain* (dots legal); a Service name must be a DNS-1035 *label* (dots
  illegal). `my.app` is accepted by the API server and fails at reconcile time,
  which is exactly the failure shape conditions and a Warning event exist to
  explain (`managedapp_envtest_test.go:700-734`). The container name has the same
  mismatch and is dodged by using the constant `"app"`
  (`managedapp_objects.go:37-41`) — naming the container after the CR would make
  `checkout.eu` an unschedulable pod spec.
- **Orphaned children** — controller owner references with `BlockOwnerDeletion`,
  asserted field by field rather than by presence.
- **Deleted CR mid-flight** — `client.IgnoreNotFound`, no finalizer.

### 4.4 Bugs a Go newcomer would plausibly have written here

- **`RequeueAfter: 5 * time.Second` alongside `Owns()`.** Compiles, works, and
  burns an API server. Nothing fails; you just pay forever.
- **Assigning `dep.Spec.Template.Spec.Containers = []corev1.Container{{...}}`.**
  A write on every reconcile, from server-defaulted fields being reset to zero
  values. Invisible without a write counter.
- **`obj.SetLabels(selectorLabels(app))`.** Deletes Argo's and Helm's labels every
  pass; a write-fight at rate-limiter speed.
- **`labels["k"] = v` on a nil map.** Panic — and reads of the same nil map work
  fine, so it survives a naive test.
- **A `writes int` field with a value receiver** on the counting client. Always
  zero, test always green, and it looks like the reconciler is perfectly idempotent.
- **`defer` inside the `CreateOrUpdate` closure, or `SetControllerReference` after
  it.** The reference is set on the in-memory object and never written.
- **`t.Fatalf` from the `mgr.Start` goroutine.** Kills the goroutine via
  `runtime.Goexit`, may not fail the test, and leaves the manager half-stopped.
- **An unbuffered `stopped` channel.** Leaks the goroutine on any early test exit.
- **`fmt.Errorf("...: %v", err)` instead of `%w`.** Everything still compiles;
  `apierrors.IsConflict` upstream silently stops matching.
- **Returning `ctrl.Result{}, nil` after logging an error.** No backoff, no retry,
  no metric — the object simply stops converging until something unrelated pokes it.
- **A `Scheme` field initialised from a different scheme than the client's.**
  `SetControllerReference` writes an `apiVersion` the client cannot resolve.

---

## 5. Compared to what you know

**A reconciler is a convergence loop, not a request handler.** The nearest thing in
mainstream engineering is Terraform's plan/apply cycle — declare desired state,
diff against observed, act — except it runs continuously and is driven by a change
stream instead of a human typing `apply`. Compare it to an HTTP handler and you
will write edge-triggered code (do X because event Y arrived) into a level-triggered
system (make the world match the spec, whatever brought you here). The practical
consequence: **`Reconcile` must produce the same result no matter how many times or
in what order it runs**, and must never rely on having seen a particular event. If
you drop a message in a queue-based system you lose work; here you lose nothing,
because the next pass re-reads the world.

**Struct embedding is not inheritance.** It looks like `extends` and behaves like a
Lombok `@Delegate` or Kotlin's `by` delegation: methods are forwarded, not
overridden. The analogy breaks at virtual dispatch — the embedded value's own
internal calls do not route back to your override. Anywhere you would reach for a
subclass to intercept one method (`writeCountingClient`), embedding is the better
tool; anywhere you would reach for a template method pattern, it is the wrong one.

**`errors.Join` is Java's suppressed exceptions, or JS `AggregateError`.** Where it
differs: Go errors are values, so joining is an ordinary function call rather than a
runtime mechanism, and `errors.Is`/`errors.As` walk the resulting tree explicitly.
There is no stack trace attached, which is why every layer adds a text clause with
`%w` — the message *is* the trace.

**`meta.SetStatusCondition` is an upsert into a keyed collection**, like a
`Map<String, Condition>` that happens to serialise as a list. The `+listType=map` /
`+listMapKey=type` markers on the field tell the API server the same thing, which is
what lets two controllers write different condition types on the same object without
clobbering each other under server-side apply. If you have used JSON Patch on arrays
and been bitten by index-based paths, this is the fix for that class of problem.

**The status subresource is CQRS enforced by the server.** Writes to the main
resource carry spec, writes to `/status` carry status, and the API server drops the
other half of each. A client PUTting a whole object cannot clobber observed state,
and the operator writing status cannot revert a spec change it has not seen. The
closest familiar thing is a database view with column-level permissions, except the
split is in the transport rather than in a grant.

**Events are `log.info` with a retention policy** — best-effort, deduplicated,
aggregated, and garbage-collected after an hour. Conditions are the durable state.
The mistake ported in from application development is treating events as the record;
they are the narration. Assert on conditions, log for humans.

**`Owns()` is a subscription with an automatic join.** In an event-driven
application you would publish `DeploymentChanged`, look up the aggregate that owns
it, and enqueue a command. `Owns()` is that pipeline declared in one line, with the
owner reference serving as the foreign key and the workqueue deduplicating
concurrent requests for the same key — so a burst of ten child events becomes one
reconcile, not ten.

---

## 6. Gotchas & idioms

- **`switch { case ... }` with no expression** is Go's `if/else if` chain. No
  implicit fallthrough (the opposite of C/Java), so order is priority and the
  `default` is the terminal case. `fallthrough` exists but is rare and always
  deliberate.

- **A nil map reads but does not write.** `m["k"]` on a nil map yields the zero
  value; `m["k"] = v` panics. `len(nil map)` is 0 and `range` over it is a no-op.
  This asymmetry is why `setOwnedObjectLabels` must check.

- **Returning a fresh map from a helper.** `selectorLabels` allocates on every call
  precisely so the Deployment's selector and the pod template's labels are two
  distinct maps that compare equal (`managedapp_objects.go:111-115`). Maps are
  reference types; handing the same one to two fields means a later edit to either
  silently rewrites both — and one of them is immutable after creation.

- **Slice re-slicing keeps the backing array.** `s = s[:1]` changes length, not
  capacity, and does not zero the dropped elements. Taking `&s[0]` afterwards is a
  pointer *into* that array; any later `append` that reallocates leaves your pointer
  aimed at the old one.

- **The slice-aliasing bug the deepcopy test now covers.** `deepcopy_test.go:56-68`
  mutates element 0 *and* appends, with a comment explaining why both are needed: a
  copied slice header leaks two different ways — a rewritten element travels through
  the shared backing array today, and an `append` into spare capacity would land in
  the source's unused tail the day a `ManagedApp` arrives with `cap > len`. Two
  mechanisms, one shallow copy.

- **`*[]metav1.Condition`, not `[]metav1.Condition`.** Any function that may
  `append` on the caller's behalf needs a pointer to the slice, because append may
  return a new header. The rule: pass a slice by value to *read or mutate elements*,
  by pointer to *change its length*.

- **`+kubebuilder:printcolumn` replaces the defaults.** Declaring any printer column
  removes the API server's implicit NAME+AGE set, so `Age` has to be restated
  (`managedapp_types.go:63-68`) or `kubectl get managedapp` silently loses it.

- **`json:"status,omitzero"`** for the same reason M0 used it on `ObjectMeta`:
  `omitempty` does nothing on a struct field. Go 1.24's `omitzero` is what actually
  keeps an empty status out of the wire form.

- **Exported condition *types*, unexported condition *reasons*.**
  `ConditionReady`/`ConditionProgressing` live in `api/v1alpha1` because a client
  switching on `condition.Type` is reading API surface; the reasons stay unexported
  in the controller package until something outside matches on one. Promoting them
  is the day they become a compatibility commitment.

- **`record.NewFakeRecorder(32)` formats events as `"<type> <reason> <message>"`**
  into a buffered channel. `recordedReasons` (`managedapp_envtest_test.go:282-298`)
  drains it with a `select` + `default`, which is the idiomatic **non-blocking
  receive** — no timeout, no sleep, drain-until-empty. Note the buffer size: a fake
  recorder whose channel fills up drops events, so a too-small buffer would produce
  a flaky "missing event" failure.

- **External test package (`package controller_test`) for the envtest file, internal
  (`package controller`) for the unit file.** The internal one can call
  `deriveConditions` and `setDeploymentSpec` directly — they are unexported, and
  they are the whole point. The external one is forced through the exported surface,
  which is why it re-declares its own `int32Ptr` and re-states the event reasons as
  string literals rather than importing the constants: asserting on a constant you
  also authored is asserting on a variable name, not on the string that reaches the
  cluster.

- **`t.Context()` is cancelled before cleanups run** (Go 1.24+), which is exactly
  what makes the `mgr.Start` join in `t.Cleanup` terminate.

- **Zero values as legal domain states.** `replicas: 0` must survive
  (`*int32`, from M0), and `deriveConditions`' `default` branch treats
  `desired == 0` as *ready*, not as perpetually progressing
  (`managedapp_objects.go:259-262`). An app scaled to nothing is in its desired
  state.

---

## 7. Check yourself

1. `writeCountingClient` has a value receiver and a `writes *int` field. Suppose you
   change it to `writes int` and keep the value receiver — the code still compiles.
   What exactly does `TestReconcileIsIdempotent` report, and why is that worse than
   a compile error? Now change it to a pointer receiver with `writes int`: what
   breaks, and at which line?

2. Delete the `if statusChanged` guard in `Reconcile` and run the suite. Which
   assertion fails, which one does *not*, and what would the symptom be in a real
   cluster after `Ready` first flips to `True`?

3. A Deployment with `spec.replicas: 4` is mid-rollout at
   `status: {observedGeneration: 9, replicas: 5, updatedReplicas: 2,
   availableReplicas: 4}` with `metadata.generation: 9`. What does `deriveConditions`
   return for `Ready` and `Progressing`, and which `case` produces each? Now the same
   counters with `metadata.generation: 10` — what changes and why?

4. Someone moves `controllerutil.SetControllerReference(app, dep, r.Scheme())` to the
   line *after* the `CreateOrUpdate` call. Which envtest test fails, and which one
   passes despite the object now being broken? What is the production consequence
   the passing test was supposed to cover?

5. You want a test proving that deleting a `ManagedApp` deletes its Deployment.
   Write down why it cannot pass under envtest, and name two ways to get real
   coverage of that behaviour — one cheap, one expensive — with the trade-off of
   each.

<details>
<summary>Answers</summary>

**1.** With `writes int` and a value receiver, `*c.writes++` becomes `c.writes++`,
which increments a field of the *copy* the method was called on and is discarded on
return. The test's `writes` pointer — well, there is no pointer; the test would read
the reconciler's copy, which was itself made when the struct was assigned to
`Client:`. The counter reads 0 forever. The first assertion,
`if *writes == 0 { t.Fatal(...) }` at `:525`, catches it — which is exactly why that
assertion exists. Without it, the second assertion (`*writes != 0` → 0 writes) would
pass unconditionally and report perfect idempotence for *any* reconciler, including
one that writes on every pass. Worse than a compile error because it is a green test
that certifies a property nobody checked. With a pointer receiver and `writes int`,
the methods are on `*writeCountingClient`, so `writeCountingClient{...}` no longer
satisfies `client.Client` (only `*writeCountingClient` does) and
`newReconciler`'s `Client: writeCountingClient{...}` fails to compile at
`managedapp_envtest_test.go:229`.

**2.** `TestReconcileIsIdempotent`'s `*writes != 0` check fails (one status write on
the second pass). The `resourceVersion` assertions in the *same test* still pass,
because the API server drops the no-op update without bumping the version — that is
the discovery in §4.1. Real-cluster symptom: after `Ready` flips to `True` the
derived conditions stop changing, so `meta.SetStatusCondition` returns `false` every
time and the only thing still forcing a write is the removed guard. Each write bumps
`resourceVersion`, which fires the `For(&ManagedApp{})` watch, which enqueues a
reconcile, which writes again — a loop with no external input, bounded only by the
rate limiter. (Note it is *not* infinite in the `resourceVersion` sense: the API
server's no-op detection means the second identical write does not bump the version,
which is why this is a request-rate problem rather than an obvious runaway. That is
also why it is so easy to miss.)

**3.** `observedGeneration == generation` (9 == 9), so the first case is false.
`availableReplicas (4) < desired (4)` is false, so the second is false. Third case:
`updatedReplicas (2) < 4` is **true** → `Progressing = True`, reason
`RolloutInProgress`, with the "2/4 replicas updated … 5 running in total" message.
`Ready` is computed separately from availability alone: `4 >= 4` → `True`, reason
`Available`. With `metadata.generation: 10`, the **first** case matches
(`observedGeneration 9 < 10`) and `Progressing` becomes `True` with the "has not
observed generation 10 yet" message instead — the counters are not quoted because
they describe the previous spec. `Ready` is unchanged at `True`: the old ReplicaSet
is still serving, which is the anti-flap rule from `managedapp_objects_test.go:149`.

**4.** `TestReconcileCreatesTheOwnedDeploymentAndService`'s
`"both objects are controller-owned by the ManagedApp"` subtest fails — the objects
are created with no owner reference at all, because the reference is set on the
in-memory struct after the write. `TestOwnedDeploymentIsRecreatedByWatch` also
fails, but only after a 30s poll timeout, because with no owner reference the
`Owns()` mapping finds no parent and nothing re-enqueues. Everything else passes: the
Deployment and Service are still correct in every asserted field. Production
consequence: no owner reference means the garbage collector never removes the
children, so deleting a `ManagedApp` leaves an orphaned Deployment and Service
running and billing forever — and since the controller recreates them by name on the
next apply, the orphan is invisible until you look. Note that envtest can only prove
the *reference* is there, not that GC acts on it (§4.2), which is why
`assertControllerOwnedBy` checks `Controller` and `BlockOwnerDeletion` field by field.

**5.** envtest runs no kube-controller-manager, and cascading deletion is implemented
by the **garbage collector controller** inside it — so the Deployment simply stays
there after the CR is deleted, and the test would fail on a true statement about
production. Cheap coverage: assert the owner reference exactly (which is what
`assertControllerOwnedBy` does) and treat the API server's GC semantics as a platform
guarantee you do not re-test — fast and deterministic, but it only proves the
precondition, and it would not catch e.g. `BlockOwnerDeletion: false` combined with a
foreground-deletion expectation. Expensive coverage: a kind-based acceptance test in
CI with a real control plane — proves the actual behaviour, costs a cluster spin-up
per run (minutes), and introduces timing flakiness that needs polling with generous
timeouts. The usual answer is both, with the expensive one gated to a slower job
rather than to `make test`.

</details>

---

## 8. Further reading

- [Kubebuilder Book: Implementing a Controller](https://book.kubebuilder.io/cronjob-tutorial/controller-implementation)
  and [What's in a Controller?](https://book.kubebuilder.io/cronjob-tutorial/controller-overview)
  — the `Reconcile` contract and the builder API behind §2.2.
- [Kubernetes API Conventions: Typical Status Properties](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties)
  — the normative definitions of conditions, `observedGeneration`, and the
  "conditions describe state, not history" rule behind §3.3.
- [Kubernetes docs: Deployments — Rolling Update, maxSurge and maxUnavailable](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#rolling-update-deployment)
  — the rounding behaviour that produces the one-replica trap in §3.4, and the
  `Deployment.Status` field definitions.
- [Go blog: Working with Errors in Go 1.13](https://go.dev/blog/go1.13-errors)
  — `%w`, `errors.Is`/`errors.As` and the wrapping conventions in §3.3
  (`errors.Join` arrived later, in Go 1.20, with the same model).
- [Effective Go: Embedding](https://go.dev/doc/effective_go#embedding)
  — the composition-not-inheritance semantics behind §3.1.
- [Go blog: Go Slices — usage and internals](https://go.dev/blog/slices-intro)
  — headers, re-slicing and shared backing arrays, for §3.2 and §6.

---

## Related decisions

[ADR-0001](../adr/0001-m0-api-only-no-controller.md) (RBAC and the out-of-cluster
manager) · [ADR-0002](../adr/0002-stdlib-testing-no-ginkgo.md) (stdlib tables over
a BDD runner — the pure-function pivot in §2.1 is what makes it pay off) ·
[Lesson 0001](0001-m0-api-machinery-and-what-tests-prove.md) §4 (negative controls,
and the `t.Fatal`-in-a-goroutine warning this milestone had to honour)
