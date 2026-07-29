# Lesson 0003: Server-side apply, and what a field manager actually owns

- **Milestone:** M2 — owned Deployment + Service written with server-side apply
  under `bosun-managedapp-controller`, plus an exclusive claim on the Service's
  port list
- **Language:** Go 1.26 (controller-runtime v0.24.1, client-go / k8s.io/api
  v0.36.0, structured-merge-diff v6.4.0)
- **Reading order:** `internal/controller/managedapp_objects.go` (the builders and
  the two pure prune functions) → `managedapp_controller.go` (`ensureOwnedObjects`,
  `pruneServicePorts`, `cachedResourceVersion`) → `managedapp_objects_test.go`
  (the golden field-set tests) → `managedapp_envtest_test.go` (the four new
  ownership tests)

---

## 1. What we built

M1 wrote the owned Deployment and Service with `controllerutil.CreateOrUpdate`:
read the live object, mutate it in place, write the whole thing back. That works,
and lesson 0002 §3.2 is a long explanation of the care it demands — mutate
element 0 of the container slice rather than replacing the slice, merge the label
map key by key rather than assigning it, never blank `ClusterIP`. Every one of
those rules exists because a read-modify-write client **cannot say which fields it
means**. It sends a whole object, and the API server has no way to tell the fields
you are asserting from the fields you merely read a moment ago and echoed back.

M2 replaces that with **server-side apply**. Both objects are now built as typed
*apply configurations* — `appsv1ac.DeploymentApplyConfiguration`,
`corev1ac.ServiceApplyConfiguration` — containing only the fields bosun claims, and
sent with `r.Apply(ctx, ac, client.FieldOwner("bosun-managedapp-controller"),
client.ForceOwnership)`. The API server records the claim, field by field, in
`.metadata.managedFields`, arbitrates it against every other manager's claim, and
tells us — or, with `ForceOwnership`, does not tell us — when two managers want the
same field. The three careful rules from M1 evaporate: bosun's request never
mentions `ClusterIP`, so `ClusterIP` cannot be blanked; it names the container
`app` and no other, so a mesh-injected sidecar survives; it names two label keys, so
Argo's label survives. The narrowing is not a side effect of the mechanism, it *is*
the mechanism.

Then the milestone found the one place where apply cannot do the job, and only
found it because someone ran the thing. `spec.ports` on a Service is a list keyed
on `{port, protocol}`. When a foreign manager changes the port *number*, the key
bosun owns stops existing, and its next apply does not correct the drift — it
**adds bosun's port back beside the edited one**. A multi-port Service requires a
`name` on every port, bosun's has none, so from that moment every reconcile is
rejected with `spec.ports[0].name: Required value`, forever. `ForceOwnership` does
not save you, for a reason worth internalising: force is scoped to fields you
*conflict* on, and an apply that replays the live list verbatim changes nothing, so
there is no conflict. The fix is a conditional strategic-merge patch carrying
`$patch: replace` issued immediately before the apply. That single exception, and
the second `managedFields` entry it leaves behind, is where most of the interesting
material in this lesson lives.

---

## 2. The design decision

### 2.1 Declarative field ownership instead of read-modify-write

**The problem.** A controller that owns *some* fields of an object it shares with
other writers needs an answer to two questions: which fields do I put back when
they drift, and which fields do I delete when I stop asserting them? M1 answered
the first with idempotent setters and the second not at all — the README had to
state in prose that a hand-added `env` entry survives forever, because there was no
mechanism that could have removed it and no list of "fields bosun asserts are
empty". Writing that list by hand is the obvious next step and it is a trap: it is
exactly the list the API server can compute for you from an ownership ledger.

**The chosen approach (session 1, D1/D2/D3/D5).** Every write to an owned object is
`r.Apply` with a typed apply configuration, under a single package constant:

```go
// managedapp_controller.go:33
const fieldManager = "bosun-managedapp-controller"
```

Three separate facts are packed into that line.

*`FieldOwner` is the identity the claim is filed under.* The API server rejects an
apply with no field manager — there is no default to lean on. The name is
cluster-global: it shows up in every `kubectl get deploy -o yaml` on every cluster
bosun runs against, alongside `kube-controller-manager`, `argocd-controller` and
whatever else writes there. A bare `managedapp-controller` would collide with any
other vendor's kind-named controller; a bare `bosun` could not attribute ownership
once M3 adds a second bosun controller. And it is **effectively immutable**:
renaming it does not migrate the existing entries, it strands them. The old name
keeps owning the fields it recorded, the new name applies over them, and every
field conflicts with a ghost that will never apply again.

*`ForceOwnership` is the adoption mechanism, and also the steady-state policy.*
Every Deployment M1 created carries an `operation: Update` manager entry owning
precisely the fields bosun now wants to apply. An apply that touches a field owned
by someone else returns 409 unless it forces. Without force, upgrade day is not a
degraded experience — it is *every pre-existing app failing every reconcile,
forever*, with `Ready=False` and a Warning event per pass. Forcing is also right in
steady state, because reasserting a field bosun claims **is** the drift correction
this controller exists to perform.

*The option is passed per call site*, not baked into a wrapped client in
`cmd/main.go` — same reasoning as the reconciler having no `Scheme` field
(lesson 0002 §2.2): the reconciler stays self-contained and envtest keeps
constructing it with a plain client.

**Alternatives that lost:**

- **Force once, then stop.** Needs persisted "already migrated" state with no
  natural deletion path, and it breaks again the moment any foreign manager touches
  the object. The stateless version is smaller *and* more correct.
- **A one-off `kubectl patch` migration of `managedFields`.** Per-cluster toil, and
  these are kind clusters that get recreated constantly.
- **Conflict-and-error (report the 409 as a condition).** Turns a routine `kubectl
  edit` into a permanently unready CR that only a human editing `managedFields` can
  clear. Known cost of forcing instead, recorded rather than hidden: **bosun will
  fight an HPA over `spec.replicas`**, and the revisit trigger is the first
  autoscaling story.
- **`map[string]any` / unstructured apply bodies.** They work, and they are how a
  lot of operators do this. Rejected because a typed apply configuration makes
  every field a pointer, which is what makes "unset" and "set to zero"
  distinguishable — see §3.1, it is the single biggest Go-level idea in the diff.
- **Applying the CR's status too (session 1, D4 → ADR-0014).** `Status().Apply`
  needs a `ManagedAppApplyConfiguration`, which does not exist for a project's own
  CRD unless you run controller-gen's `applyconfiguration` generator: a new
  generated package, a new Makefile target, new CI drift surface — for a
  subresource with exactly **one** writer, where arbitration is worth nothing. The
  `statusChanged` guard already yields zero writes in steady state. Revisit trigger:
  a second writer of `ManagedApp.status`.

**Restated idempotence (D5).** Both objects are applied on *every* pass,
unconditionally. That is not a missing optimisation: a converged apply is a PATCH
the API server resolves to a no-op — no `resourceVersion` bump, no watch event, no
self-feeding loop. Conditioning the apply on a read-and-diff would be
re-implementing `CreateOrUpdate` on top of the mechanism that replaced it, and
getting the diff subtly wrong, because the API server owns that comparison
field-manager entry by field-manager entry. The test assertion changes shape
accordingly: from "no request" to **"two applies, zero mutations, three unchanged
resourceVersions"** (`managedapp_envtest_test.go:864-889`).

### 2.2 The request body *is* the ownership claim

Under SSA the field set recorded against your manager is literally the field set of
the document you sent. structured-merge-diff computes it as
`configObject.ToFieldSet()` and stores it wholesale on every apply
(`merge/update.go:236`). Two consequences that shape the whole of
`managedapp_objects.go`:

1. **Every field present is a claim.** An accidentally serialised zero value — an
   empty `resources: {}` block, a `minReadySeconds: 0` a builder call dragged in —
   is a field bosun takes over silently and forever, from the API server's
   defaulter or from a human.
2. **Every field absent is a relinquishment.** Stop sending a field you previously
   sent and the API server *removes* it, unless someone else owns it. Omission is
   not tidiness; it is a verb.

Which is why the unit tests for the builders are whole-document equality checks
rather than field spot-checks (`checkAppliedFields`,
`managedapp_objects_test.go:400-419`) — "the omissions are the contract as much as
the values are, and only an equality check on the full document can fail on them."
It was negative-controlled: inserting `WithMinReadySeconds(0)` made it fail on the
stray `"minReadySeconds":0`.

### 2.3 The one place apply cannot do the job

This was found by a reviewer, reproduced on envtest, routed **back through the
design phase** rather than patched in place, and it is the most transferable piece
of the milestone.

`spec.ports` is `listType=map` keyed on `{port, protocol}`. A manager owns only the
entries under the keys it wrote. So:

1. Bosun applies `{port: 8080, protocol: TCP}`. Its managed set contains the key
   `k:{"port":8080,"protocol":"TCP"}`.
2. A human runs `kubectl edit svc` and changes 8080 → 9090. That is an
   *Update*-operation write, and the Update manager now owns key 9090.
3. Bosun's next apply prunes only entries in **its own previous set** that it is no
   longer sending (`merge/update.go:252-278`, `prune()`), then calls
   `addBackOwnedItems` and `addBackDanglingItems` (`:342-344`, comment: *"add back
   fields list and map items that are unowned or that are owned by Updaters and
   shouldn't be removed"*). Key 8080 is gone from the live object, so there is
   nothing to prune; key 9090 is owned by an Updater, so it is added back. The
   merge produces **two ports**.
4. `ServicePort.Name` is optional *only* while a Service defines a single port
   (`k8s.io/api@v0.36.0/core/v1/types.go:6235`). Bosun's port is unnamed. So the
   API server rejects the result: `spec.ports[0].name: Required value` — on this
   reconcile and on every reconcile after it, forever.

**Why `ForceOwnership` does not rescue it, stated as a general rule.** Force is not
a hammer that wins every fight. In `update()` the conflict set is
`managerSet.Set().Intersection(compare.Modified.Union(compare.Added))`
(`merge/update.go:130`), and force merely subtracts that conflict set from the other
manager's entry (`:144-146`). An apply that replays the live list verbatim modifies
and adds *nothing*, so `Modified ∪ Added` is empty, so there is no conflict, so
force takes nothing. **Against an Update-operation manager, apply has no eviction
path at any number of applies.** "Own-then-omit" — apply the foreign entry once to
take it, then omit it to prune it — was tested directly and fails for exactly this
reason.

**The chosen approach (session 3, D1/D2/D4):** immediately before the apply, and
only when the live list is not already exactly bosun's one entry, issue a
strategic-merge patch whose port list starts with `{"$patch": "replace"}`. That
directive is the one thing in the Kubernetes patch vocabulary that says *"this list
is mine and nothing else belongs in it"* — and it is not expressible in an apply
request at all.

**Alternatives that lost:**

- **Name the port `http`.** The obvious first fix, and it merely converts
  `Required value` into `spec.ports[1].name: Duplicate value: "http"`. Still
  permanently wedged. Recorded in the handoff as *do not retry*.
- **Tolerate the multi-port Service.** The published port stays wrong forever.
- **M1-style typed `Update` truncation of the list.** It would work, and it would
  regress the exact narrowing this milestone exists to produce: an `Update` built
  from a possibly stale cached object reverts fields bosun never claimed.
- **Delete and recreate the Service.** Churns `ClusterIP`, breaks DNS and endpoints
  for the duration.
- **Stop claiming ports at all.** The Service becomes unusable and the wedge is
  never repaired.

**The prune is conditional (D2), and that is a design constraint, not an
optimisation.** Unconditional costs two extra PATCH round trips per reconcile
forever, and — worse — it would stake this controller's *proven* steady-state
"mutates nothing" property on an unverified assumption: that a strategic merge
which changes no field also leaves `managedFields` untouched. If it did not, the
`resourceVersion` would move, the `Owns()` watch would fire, and the reconciler
would spend its life reconciling its own writes. `TestReconcileIsIdempotent`
asserts `counts.patches == 0` in steady state specifically so that making the prune
unconditional fails a test rather than shipping.

### 2.4 What the milestone deliberately does not do

A lesson that only lists what works is a brochure. Four honest non-claims:

- **The Deployment's `containers[].ports` is *not* claimed exclusively** (session 3,
  D3 — razor-cut, architect accepted). The symmetry with Services is false:
  `ContainerPort.Name` is unconditionally `+optional`
  (`types.go:2353-2357`), so a stray extra container port leaves a **valid**
  Deployment that keeps reconciling green, and nothing bosun writes resolves
  through a container port name — the Service targets by number
  (`intstr.FromInt32`). Building the prune there would have bought cosmetic repair
  of an unread field with the harder patch shape. Re-open trigger, named rather
  than left to judgement: the first consumer that resolves a container port — a
  named `targetPort`, a probe or scraper addressing a port by name, or an HPA.
- **A foreign `name` on bosun's own port is permanent.** `servicePortsNeedPrune`
  compares the list-map key `{port, protocol}` only. A manager that adds
  `name: http` to bosun's entry leaves the key intact, so no prune fires, and the
  apply cannot remove a field bosun never claimed. This *disarms* the
  self-enforcing property described below: from that moment a second port can be
  added and is only corrected after the fact, not rejected at the source.
- **A prune against a `type: NodePort` Service reallocates the node port**, because
  the replacement entry carries no `nodePort` and the API server assigns a fresh
  one.
- **The "Owned object converged" log line doubles on a live cluster** (session 3,
  D5) — measured three times out of three, two lines 37–64 ms apart, because the
  informer cache has not caught up with our own write when the next reconcile
  arrives. Accepted; the cost is duplicate *log lines*, the recorder aggregates
  duplicate events, and the exact fix (an in-process `lastAppliedRV` map) buys
  mutable per-object state whose lifetime nobody owns. Trigger to revisit: a
  duplicate `Created` **event**, not log line, seen live.

**Why bosun's port stays unnamed (D4)** is the flip side: with the list claimed
exclusively a name buys no validity, and leaving it off makes the claim
*self-enforcing* — a Service with two ports needs a name on both, and bosun's has
none, so the API server rejects a foreign **apply** adding a second port at the
source rather than after the fact. Naming it would convert an admission-time
rejection into an unbounded per-reconcile prune fight.

---

## 3. Language deep-dive

### 3.1 Apply configurations: every field is a pointer, and that is the point

Here is the generated type behind bosun's Service port
(`k8s.io/client-go@v0.36.0/applyconfigurations/core/v1/serviceport.go`):

```go
type ServicePortApplyConfiguration struct {
	Name        *string             `json:"name,omitempty"`
	Protocol    *corev1.Protocol    `json:"protocol,omitempty"`
	AppProtocol *string             `json:"appProtocol,omitempty"`
	Port        *int32              `json:"port,omitempty"`
	TargetPort  *intstr.IntOrString `json:"targetPort,omitempty"`
	NodePort    *int32              `json:"nodePort,omitempty"`
}

func (b *ServicePortApplyConfiguration) WithPort(value int32) *ServicePortApplyConfiguration {
	b.Port = &value
	return b
}
```

Compare it with the real API type, `corev1.ServicePort`, whose `Port` is a plain
`int32`. The difference is the entire design. In the typed struct, `Port: 0` and
"I did not set Port" are **the same eight bytes**; `encoding/json`'s `omitempty`
elides both, so a marshalled `corev1.ServicePort` can never distinguish "leave this
alone" from "set it to zero". In the apply configuration, `Port` is `*int32`: `nil`
means absent from the document and therefore *not claimed*, and `&0` means present
and claimed with value zero. This is lesson 0001's `*int32` three-valued-field
argument, applied mechanically to every field of every type in the API.

`WithPort` is why you never write `&value` yourself: **you cannot take the address
of a function argument's value in an expression** — `&8080` does not compile, and
`b.Port = &value` inside the setter works because `value` is an addressable local
whose escape to the heap the compiler arranges. Each setter returns the receiver
pointer, which is what makes the chained builder read like a document:

```go
// managedapp_objects.go:134-149
return appsv1ac.Deployment(app.Name, app.Namespace).
	WithLabels(selectorLabels(app)).
	WithOwnerReferences(ownerReference(app)).
	WithSpec(appsv1ac.DeploymentSpec().
		WithReplicas(replicas).
		WithSelector(metav1ac.LabelSelector().
			WithMatchLabels(selectorLabels(app))).
		WithTemplate(corev1ac.PodTemplateSpec().
			WithLabels(selectorLabels(app)).
			WithSpec(corev1ac.PodSpec().
				WithContainers(corev1ac.Container().
					WithName(containerName).
					WithImage(app.Spec.Image).
					WithPorts(corev1ac.ContainerPort().
						WithContainerPort(desiredPort(app)).
						WithProtocol(corev1.ProtocolTCP))))))
```

Four things happening here that are worth naming:

**The constructor is not `&DeploymentApplyConfiguration{}`.**
`appsv1ac.Deployment(name, namespace)` also calls `WithKind("Deployment")` and
`WithAPIVersion("apps/v1")` (see `service.go:53-60` for the equivalent). Server-side
apply **requires** both: the request body is a free-standing document, and unlike a
typed `Create` there is no Go struct behind it for the client to infer a GVK from
via the scheme. Building the configuration by struct literal produces a request the
API server rejects.

**List setters append; scalar setters replace.** `WithContainers` is variadic and
does `b.Containers = append(b.Containers, *values[i])` — and panics on a nil
element (`podspec.go:325-333`). Calling it twice does not overwrite, it accumulates.
Harmless here because `desiredDeployment` builds a fresh configuration on every
call, and *that* is a reason not to "optimise" by caching the builder on the
reconciler struct: the second reconcile would send two identical containers, and
`WithLabels` (a map setter) would merge rather than replace. Builders that are
partly append-semantic and partly replace-semantic are a real trap; treat an apply
configuration as a per-request value, never as a long-lived object.

**`protocol` is spelled out, and the reason is not the obvious one.** It is half
the list-map key on both port lists, so it is what makes the entry bosun writes the
entry bosun later matches. But the doc comment (`managedapp_objects.go:115-121`)
explicitly states what that argument does *not* claim: omitting it was **measured**
not to churn the `resourceVersion`, so the steady-state no-write property is not
what stands guard here. What catches a dropped `protocol` is the golden
whole-document test — confirmed by mutating the field and watching that test, and
only that test, fail. An earlier version of this comment asserted the churn, and it
was wrong; correcting it was one of the three prose contradictions closed in the
last session. **A rationale comment is a claim, and it can rot into a lie faster
than code can.**

**The three `selectorLabels(app)` calls are three distinct maps**, deliberately —
the same non-aliasing property M1 had (lesson 0002 §6). Maps are reference types;
handing one map to the Deployment's immutable selector and to the pod template
means a later edit to either silently rewrites both.

`desiredService` (`:169-179`) is the same shape with a sharper payoff:

```go
return corev1ac.Service(app.Name, app.Namespace).
	WithLabels(selectorLabels(app)).
	WithOwnerReferences(ownerReference(app)).
	WithSpec(corev1ac.ServiceSpec().
		WithSelector(selectorLabels(app)).
		WithPorts(corev1ac.ServicePort().
			WithPort(desiredPort(app)).
			WithTargetPort(intstr.FromInt32(desiredPort(app))).
			WithProtocol(corev1.ProtocolTCP)))
```

Nothing here mentions `spec.type` or `clusterIP`. M1's `setServiceSpec` had to
reach *past* those fields by hand, and a wholesale struct assignment would have
blanked `ClusterIP` and been rejected as an immutable-field change on every
reconcile forever. The SSA version does not work around the problem; the problem
does not exist, because a field you never claim is a field the API server assigns
and keeps.

### 3.2 The apply configuration is an in/out parameter

This one surprises everybody, and it is the reason `ensureOwnedObjects` reads the
way it does. `controller-runtime`'s typed client ends its `Apply` like this
(`pkg/client/typed_client.go:172`):

```go
return json.Unmarshal(body, obj)
```

`obj` is the `runtime.ApplyConfiguration` **you passed in**. The API server's whole
response — `resourceVersion`, `generation`, `status`, everything it defaulted — is
unmarshalled back into your request object, in place. So:

```go
// managedapp_controller.go:166-181
depAC := desiredDeployment(app)
depBefore, depBeforeKnown := r.cachedResourceVersion(ctx, key, &appsv1.Deployment{})
if err := r.Apply(ctx, depAC, client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
	return nil, fmt.Errorf("ensure Deployment %s/%s: %w", app.Namespace, app.Name, err)
}

dep, err := deploymentFromApplyResult(depAC)
```

`deploymentFromApplyResult(depAC)` is called on the **post-apply** pointer. Handing
it a freshly built `desiredDeployment(app)` instead would compile, run, and feed
`deriveConditions` an all-zero `DeploymentStatus` — reporting a perfectly healthy
app as unavailable, silently, forever. This is the Go hazard the language gives you
no help with: `Apply` takes an interface value holding a pointer, mutates through
it, and its signature (`error`) says nothing about that. There is no `mut` marker
and no ownership transfer; the only thing standing between you and the bug is the
comment at `:172-176`.

Note also what the interface is:

```go
Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...ApplyOption) error
```

and `runtime.ApplyConfiguration` is a one-method marker interface
(`IsApplyConfiguration()`), implemented by every generated root configuration.
That is Go's idiom for a *closed-ish* type set without generics: the method is
unexported-in-spirit, carries no behaviour, and exists purely so the compiler
rejects a `*corev1.Service` at this call site. Compare the Java approach (a marker
interface, same thing) and the Rust one (a sealed trait, enforced rather than
merely conventional).

The conversion back to a typed object is a JSON round trip, not a copier:

```go
// managedapp_objects.go:307-319
func deploymentFromApplyResult(ac *appsv1ac.DeploymentApplyConfiguration) (*appsv1.Deployment, error) {
	raw, err := json.Marshal(ac)
	if err != nil {
		return nil, fmt.Errorf("marshal the applied Deployment: %w", err)
	}

	dep := &appsv1.Deployment{}
	if err := json.Unmarshal(raw, dep); err != nil {
		return nil, fmt.Errorf("unmarshal the applied Deployment: %w", err)
	}

	return dep, nil
}
```

Both types are generated from the same OpenAPI schema with the same JSON tags, so
the marshaller already knows every field, including ones nobody has needed yet. A
hand-written field-by-field copier would have to grow every time a status field
starts mattering, and would silently drop the one nobody remembered. The cost is
two allocations and a reflective round trip per reconcile — invisible at this rate,
and the kind of trade you should be able to state out loud rather than default
into. Note `%w` on both wraps, per lesson 0002 §3.3: the caller's `errors.Join`
and controller-runtime's error handling both walk the chain.

**One honest wart in the same function pair.** The Service path does *not* round
trip; it reads the field directly (`managedapp_controller.go:213-216`):

```go
svcAfter := ""
if svcAC.ResourceVersion != nil {
	svcAfter = *svcAC.ResourceVersion
}
```

Nothing downstream reads the Service, so only the `resourceVersion` matters — but
it is two ways of doing one thing within fifteen lines, and the reviewer noted that
the nil check is in fact unreachable (`corev1ac.Service()` always populates the
embedded `ObjectMeta`, and `Apply` unmarshals the full response into it first). It
was kept because the cost of being wrong about that is a stray log line, and the
cost of dereferencing a nil `*string` is a panic in the manager. That is a
defensible reason to keep an unreachable guard; "it looked safer" is not, so the
comment says which one it is.

### 3.3 A comma-ok that carries a real distinction

```go
// managedapp_controller.go:289-298
func (r *ManagedAppReconciler) cachedResourceVersion(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
) (string, bool) {
	if err := r.Get(ctx, key, obj); err != nil {
		return "", apierrors.IsNotFound(err)
	}
	return obj.GetResourceVersion(), true
}
```

The two-result `(value, ok)` shape is a Go idiom you already know from map lookups,
type assertions and channel receives. Most hand-written uses of it are decoration —
`ok` is just `err == nil` spelled differently. This one is not, and the difference
is a real defect it fixed.

The reconciler has no `OperationResult` from an apply (SSA returns none), so its
signal for "did this write change anything?" is the pair of `resourceVersion`s
around the apply. `""` before means the object did not exist and has just been
created → log plus a `Created` event. But `""` is *also* what you get when the read
failed for some reason other than `NotFound`. Conflating them meant a persistent
cache failure emitted a `Created` event **every pass, for the life of the failure**.
`Created` is the one event that asserts something happened *once*; a stream of them
is not noise, it is a false statement about the cluster that outlives the failure
in `kubectl describe`.

So the bool means precisely: *false only on a non-NotFound `Get` error*.
`NotFound` returns `("", true)` — "successfully determined that it is not there" is
knowledge, not ignorance, and it is the ordinary create path. Note what the
signature deliberately is **not**:

- Not `(string, error)`. The error is dropped on purpose: this value feeds nothing
  but a decision to log, so an unreadable cache must cost a log line, never a
  returned error that would requeue a reconcile which in fact converged. Returning
  an error you know the caller must ignore is worse than not returning it — the
  next reader assumes handling it is optional in the "usually" sense.
- Not `(found, known bool)`. That pair was proposed and cut: `found` is redundant,
  because a found object always has a non-empty `resourceVersion`. Two bools with a
  dependency between them is a state machine with an unrepresentable state.

The consumer is a guard clause, not a third `case`:

```go
// managedapp_controller.go:352-362
if !beforeKnown {
	return
}

switch {
case before == "":
	logf.FromContext(ctx).Info("Owned object converged", ..., "operation", "created")
	r.Recorder.Eventf(app, corev1.EventTypeNormal, reasonCreated, "Created %s %s", kind, name)
case before != after:
	logf.FromContext(ctx).Info("Owned object converged", ..., "operation", "updated")
}
```

Early return over a `case !beforeKnown:` branch because the switch is a decision
about *what to narrate*, and "we know nothing" is not one of the things it can
narrate — it is a precondition on the whole function. Also note the switch has no
`default`: silence is a legal, and in fact the desired, outcome. In a language with
exhaustiveness checking you would need an explicit `_ => ()`; in Go the missing
`default` is the empty case, which is convenient here and a real hazard when you
switch on an enum-like type and forget a value.

### 3.4 `map[string]any`, and leaving the type system on purpose

```go
// managedapp_objects.go:247-269
func servicePortsPrunePatch(app *platformv1alpha1.ManagedApp) ([]byte, error) {
	port := desiredPort(app)

	patch := map[string]any{
		"spec": map[string]any{
			"ports": []any{
				map[string]any{"$patch": "replace"},
				map[string]any{
					"port":       port,
					"protocol":   corev1.ProtocolTCP,
					"targetPort": port,
				},
			},
		},
	}

	raw, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("marshal the Service port prune patch for %s/%s: %w", app.Namespace, app.Name, err)
	}

	return raw, nil
}
```

Everywhere else in this codebase, structure is typed. Here it deliberately is not,
and the reason is in the second line of the list: **`$patch` is not a field of
`corev1.ServicePort` and cannot be**. It is a directive the strategic-merge-patch
evaluator reads out of the JSON before it looks at the schema. No typed Go value
can carry it, which forecloses the whole `client.StrategicMergeFrom(original)`
approach — that helper *computes* a patch by diffing two typed objects, and a diff
of typed objects can only ever contain fields those types have.

Hence the call site:

```go
// managedapp_controller.go:269
return r.Patch(ctx, svc, client.RawPatch(types.StrategicMergePatchType, body), client.FieldOwner(fieldManager))
```

`client.RawPatch` is the escape hatch: a `client.Patch` implementation whose `Data`
is bytes you supply and whose `Type` you name. Two details worth pinning:

- **`corev1.ProtocolTCP` in an `any` map still marshals correctly.** It is a
  `type Protocol string`, a *named* type with `string` as its underlying type, and
  `encoding/json` marshals by underlying kind — so it emits `"TCP"`, not a struct.
  Named string types survive the trip through `any` intact, which is why the map
  can mix `int32` and `corev1.Protocol` values without a conversion.
- **The body is marshalled from Go values, never `fmt.Sprintf`-ed.** A port number
  cannot produce malformed JSON this way, and the compiler still checks the value
  types even though the shape is untyped. Whenever you must abandon the type
  system, abandon exactly as much of it as the problem requires.

The mirror-image constraint is in `servicePortsNeedPrune` (`:215-226`), which
decides *whether* to send that patch:

```go
func servicePortsNeedPrune(live *corev1.Service, app *platformv1alpha1.ManagedApp) bool {
	if len(live.Spec.Ports) != 1 {
		return true
	}

	port := live.Spec.Ports[0]

	return port.Port != desiredPort(app) || port.Protocol != corev1.ProtocolTCP
}
```

Only the **list-map key** is compared. `targetPort` is a non-key field bosun owns
and the apply corrects in the same pass, so including it here would fire an extra
PATCH on drift that needs none — and the truth table
(`managedapp_objects_test.go:681-742`) has a dedicated row for exactly that case.
`Protocol` is compared literally rather than treating `""` as TCP, because the API
server defaults it: an unset protocol on a *live* object means the entry did not
come from the API server, and its identity is not knowable here.

And the precondition, which the type system does not express: **`live` must be
non-nil and must be a real read.** The call site enforces it with the
`resourceVersion`, not with the `known` bool:

```go
// managedapp_controller.go:199-203
if svcBefore != "" && servicePortsNeedPrune(liveSvc, app) {
	if err := r.pruneServicePorts(ctx, liveSvc, app); err != nil {
		return dep, fmt.Errorf("prune Service ports %s/%s: %w", app.Namespace, app.Name, err)
	}
}
```

A failed `Get` and a `NotFound` both leave `liveSvc` as the **zero** `corev1.Service`
— and the zero Service has zero ports, so `servicePortsNeedPrune` would return
`true` and bosun would PATCH an object that may not exist. `svcBefore != ""` is
"we actually read something". This is the Go zero-value trap in its most typical
form: `&corev1.Service{}` after a failed read is not `nil`, it is a fully valid
struct describing an empty Service, and every accessor on it works.

Also note `svcBefore` is captured **before** the prune. The prune moves the
`resourceVersion`, so reading it afterwards would compare two of our own writes
around the apply, and a reconcile that only pruned would narrate two changes where
the operator made one.

---

## 4. What would break

### 4.1 The second `managedFields` entry — a consequence discovered, not designed

The design predicted that patching under `client.FieldOwner(fieldManager)` would
create a second `managedFields` entry, because structured-merge-diff keys managers
by name **and operation** — and explicitly left *unverified* whether the API server
would empty or garbage-collect it once the following apply took its fields back.
Both guesses were wrong, and the truth matters. After prune-then-apply, bosun has
**two entries that both permanently own the same port key**:

```
Apply : {"f:spec":{"f:ports":{"k:{\"port\":8080,\"protocol\":\"TCP\"}":{".":{},"f:port":{},"f:protocol":{},"f:targetPort":{}}}, …}}
Update: {"f:spec":{"f:ports":{"k:{\"port\":8080,\"protocol\":\"TCP\"}":{".":{},"f:port":{},"f:protocol":{},"f:targetPort":{}}}}}
```

**Why, from the source.** The manager key is not the string you pass to
`FieldOwner`. `BuildManagerIdentifier`
(`k8s.io/apimachinery@v0.36.0/pkg/util/managedfields/internal/managedfields.go:134-158`)
JSON-encodes the whole `ManagedFieldsEntry` minus its fields, its fields-type and
its timestamp — and, only for `Apply`, minus the API version. So bosun's two
identities are literally two different map keys:

```
{"manager":"bosun-managedapp-controller","operation":"Apply"}
{"manager":"bosun-managedapp-controller","operation":"Update","apiVersion":"v1"}
```

In `update()` the applying manager is skipped by `if manager == workflow
{ continue }`. Bosun's `Update` key does not equal bosun's `Apply` key, so **bosun's
own Update entry is a foreign manager to bosun's own apply.** And then the design's
own cited mechanism arrives one step later: the prune already made the list
correct, so the apply's `Modified ∪ Added` is empty, so the conflict set is empty,
so force takes nothing, so the `Update` entry survives untouched. The mechanism
that stopped SSA from fixing the drift in the first place is the same one that
stops it from cleaning up afterwards.

Empty entries *are* collected — the last loop of `update()` is
`for manager := range managers { if managers[manager].Set().Empty() { delete(...) } }`
— which is why the foreign `kubectl-edit` Update entry vanished once the prune took
its only field, while bosun's did not.

**Is the co-ownership safe?** It genuinely introduces a failure mode, and saying so
is the point. `addBackDanglingItems` re-inserts list entries owned by *Updaters*
during an apply's prune — so if bosun's own `Update` entry ever held a **stale**
port key, bosun's own next apply would resurrect the wedge out of bosun's own
bookkeeping. It is masked completely, and here is the mechanism rather than the
hope: `s.update` subtracts `compare.Removed` from every other manager's set
(`update.go:148-150`) and, for the applying updater itself, recomputes the set as
`Difference(compare.Removed).Union(Modified).Union(Added)` (`:179`). A key that
leaves the object leaves every managed set with it. Since the prune fires whenever
the live key differs from desired, no bosun entry can retain a key the object no
longer has. **The masking depends on that firing condition — narrow it and the
failure mode reopens**, which is why the ADR records the dependency rather than
just the conclusion.

**How you verify a claim like this** — the transferable part:

1. Read the merge algorithm in the module cache
   (`sigs.k8s.io/structured-merge-diff/v6@v6.4.0/merge/update.go`). It is 400 lines
   and it is the actual arbiter; every blog post about SSA is a paraphrase of it.
2. Assert the *narrow, load-bearing* property in a test rather than the shape you
   guessed. The implementer replaced the brief's (wrong) "no bosun Update entry
   owns any part of spec.ports" with what actually guards the failure mode:
   ```go
   // managedapp_envtest_test.go:1357-1360
   if updateEntry, ok := findManagedFieldsEntry(
       corrected.ManagedFields, bosunFieldManager, metav1.ManagedFieldsOperationUpdate); ok {
       assertDoesNotOwnField(t, updateEntry, servicePortFieldPath(9090)...)
   }
   ```
   Note the shape: `findManagedFieldsEntry` returns `(entry, ok)` and the assertion
   is skipped when the entry is absent, because *the design does not rely on it
   being there*. A test that required either presence or absence would be asserting
   an API-server implementation detail the design deliberately does not depend on.
3. Confirm on a real cluster. This was watched in envtest *and* on kind, because
   envtest's API server is the real one but its surrounding cluster is not
   (lesson 0002 §4.2).

### 4.2 The negative control, applied four more times

Lesson 0001 made the rule and lesson 0002 paid for ignoring it. This milestone
applied it as a matter of course, and it caught things every time:

- **All three new envtest cases were watched failing on the real wedge**
  (`spec.ports[0].name: Required value`) *before* the fix existed. A test written
  after the fix, against the fixed code, proves that the code does what it does.
- **The `$patch: replace` round trip was checked by deleting the directive** and
  confirming the merge then produces a three-port list
  (`managedapp_objects_test.go:798-841`). Without that, the test would pass for a
  patch that merges — the exact bug it exists to prevent.
- **The golden field-set test was checked by inserting `WithMinReadySeconds(0)`**,
  which made it fail on the stray zero — proving it catches an accidental
  ownership land-grab rather than just re-stating the builder.
- **The adoption test carries a live negative control inside it**
  (`managedapp_envtest_test.go:1058-1065`): before reconciling, a third manager
  applies over the same fields *without* forcing, and the test asserts
  `apierrors.IsConflict`. "No 409 on reconcile" is only evidence if there was a 409
  to have. If that probe ever stops conflicting, the whole test is vacuous and it
  says so in a comment.
- **And the hole that showed up when someone checked:** `writeCountingClient`
  embeds `client.Client`, so before this milestone added an explicit override,
  `Apply` was **promoted straight off the embedded interface** and both owned-object
  writes reached the API server uncounted. `TestReconcileIsIdempotent` was passing
  *vacuously* — it would have stayed green against a reconciler applying a hundred
  times per pass. This is lesson 0002 §3.1's "embedding is not inheritance" warning
  arriving as a real defect: a decorator only decorates the methods you name, and
  the compiler is perfectly happy to satisfy the interface with a mix of yours and
  the embedded value's.

The first-pass control in the same test deserves a second look, because every
second-pass assertion is an **absence** — no mutation, no event, no log line:

```go
// managedapp_envtest_test.go:842-852
if counts.applies != 2 {
	t.Fatalf("applies on the first Reconcile = %d, want 2 (Deployment and Service)", counts.applies)
}
if counts.mutations != 1 {
	t.Fatalf("mutations on the first Reconcile = %d, want 1 (the status update)", counts.mutations)
}
if !slices.Contains(*firstLogged, logOwnedObjectConverged) {
	t.Fatalf("logged %v on the creating Reconcile, want a %q line: without one, "+
		"the assertion below that the second pass logs nothing proves nothing", ...)
}
```

A log sink that captured nothing and a counter that intercepted nothing look
exactly like a perfectly idempotent reconciler. **An absence is only evidence on
wiring where the presence has been seen.**

### 4.3 Failure modes this design handles

- **Upgrade day.** Every M1-created object carries an `Update` manager entry owning
  the fields bosun now applies; `ForceOwnership` adopts them in one pass with no
  409 (`TestReconcileAdoptsADeploymentLeftBehindByCreateOrUpdate`). Without it,
  every pre-existing app fails every reconcile forever — and no other test in the
  suite would notice, because they all start from an empty namespace.
- **The M1→M2 Service port wedge.** An M1 Service whose CR `spec.port` changed
  before the first M2 reconcile hits the two-port wedge on the very first pass of
  the new binary. `TestReconcileAdoptsAnM1ServiceWhosePortChanged` pins it.
- **Mesh injection.** A sidecar container survives, where M1 truncated the slice to
  one element and would have fought an injector forever, restarting pods through
  the whole fight.
- **Third-party labels**, on the object *and* on the pod template — M1 merged the
  former and assigned the latter wholesale, deleting the pods' membership in
  whatever selected them.
- **Immutable server-assigned fields.** `clusterIP`, `spec.type`, `nodePort` (except
  through a prune) are never named, so they can never be blanked.
- **A hijacked `spec.replicas`.** A foreign *Apply* manager taking the field is a
  genuine conflict, and force resolves it in the same pass rather than parking the
  CR in `ReconcileFailed`.
- **An unreadable informer cache.** Costs one silent pass, never a false `Created`
  event and never a lost write — and the test asserts the applies still happened,
  because silence is easy to achieve by doing nothing at all.

### 4.4 Bugs a Go newcomer would plausibly have written here

- **Building the apply configuration as a struct literal** instead of via
  `appsv1ac.Deployment(name, ns)`. No `kind`/`apiVersion` → the API server rejects
  every apply, with an error about the request body rather than about your
  constructor.
- **Setting a field "just to be explicit"** — `WithStrategy(...)`,
  `WithResources(corev1ac.ResourceRequirements())`. Compiles, reads as thorough,
  and silently takes permanent ownership of a field from a defaulter or a human.
  Only a whole-document test catches it.
- **Calling `deploymentFromApplyResult(desiredDeployment(app))` after the apply**
  instead of on the applied pointer. All-zero status → a healthy app reported
  unavailable, forever, with no error anywhere.
- **Reusing one apply configuration across reconciles.** `WithContainers` appends;
  the second pass sends two containers.
- **`servicePortsNeedPrune(liveSvc, app)` without the `svcBefore != ""` guard.** The
  zero `corev1.Service` after a failed read has zero ports, so the function says
  "prune", and bosun PATCHes an object that may not exist.
- **Dereferencing `*svcAC.ResourceVersion` unguarded.** Every field of an apply
  configuration is a pointer; the panic is in the manager's main goroutine.
- **Returning `(string, error)` from `cachedResourceVersion` and then ignoring the
  error at the call site**, or conflating `NotFound` with a read failure — the
  original defect, a `Created` event on every pass forever.
- **Forgetting the `Apply` override on the counting client.** Embedding promotes it,
  the suite stays green, and the idempotence test certifies a property nobody
  measured.
- **`client.StrategicMergeFrom` for the prune.** Cannot express `$patch: replace`;
  you would discover this only after the merge silently produced a two-port list.
- **Making the prune unconditional** "for simplicity". Two extra round trips per
  reconcile forever, plus an unverified assumption about `managedFields` churn that
  could feed the `Owns()` watch its own writes. `counts.patches == 0` fails first.

---

## 5. Compared to what you know

**`managedFields` is `git blame` at field granularity, stored on the object.** Each
manager has an entry listing the paths it claims; an apply replaces that manager's
entry with the field set of the document it just sent. The analogy breaks in a way
worth holding onto: blame is a record of the past and is never consulted again,
while `managedFields` is *consulted on every write* and controls behaviour. And the
deletion rule has no Git analogue at all — **stop sending a field you previously
sent and it is removed from the object**, unless another manager also claims it.
Nothing in the diff you send says "delete"; the deletion is inferred from the
difference between your last claim and this one.

**A conflict is a 409, not a merge conflict marker.** The closest familiar thing is
optimistic concurrency with an ETag, except the granularity is per field rather than
per document, and the losing side is decided by *who claimed the field*, not by who
wrote last. `ForceOwnership` is the moral equivalent of `git push --force-with-lease`
— and it has the same shape of caveat: it only affects what you actually conflict
on. This is the sentence to carry away: **force is not "win the object", it is "win
the fields I am currently changing".**

**Apply configurations are `Partial<T>` with a three-valued bottom.** TypeScript's
`Partial<T>` makes every property optional; Go's version makes every field a
pointer, which gets you the same "absent" plus a distinguishable "present and
zero". If you have written a PATCH endpoint in Java or C# and reached for
`Optional<T>` fields or a `JsonNullable<T>` wrapper to tell "not supplied" from
"set to null", this is the same problem with the same solution, generated for
1,500 API types instead of hand-written for three DTOs.

**`listType=map` is a keyed collection that serialises as an array**, exactly like
`metav1.Condition` lists in lesson 0002 §5. If you have been bitten by JSON Patch's
index-based array paths (`/spec/ports/0/port`, which silently targets a different
element after an insert), the list-map key is the fix — and the failure in §2.3 is
what happens when the *key itself* is the thing that changed. A keyed collection
gives you stable identity for updates and no way at all to express "and no others",
which is a property worth recognising in any CRDT-ish or last-writer-wins-per-key
system: **membership is not a claimable field.**

**Strategic merge patch is a schema-aware JSON Merge Patch.** Plain JSON Merge Patch
(RFC 7386) always replaces arrays; strategic merge reads `patchStrategy`/
`patchMergeKey` struct tags from the Go API types and merges them by key instead.
`$patch: replace` opts a single list back into the RFC 7386 behaviour. There is no
equivalent in the apply protocol at all — which is why the milestone uses two
different write mechanisms against one object and documents why.

**The reconciler's relationship to other writers is co-ownership, not locking.**
Terraform's model is "the state file says I own this resource, drift is reported and
overwritten"; SSA's is "several managers own disjoint field sets of one resource and
the server arbitrates". The practical difference for design: you do not ask "does
anything else touch this object?" (the answer is always yes), you ask "which
*fields* do I claim, and what happens to the ones I do not?"

---

## 6. Gotchas & idioms

- **The zero value of a struct pointer read into by a failed `Get` is not `nil`.**
  `&corev1.Service{}` after a failed read is a complete, valid, empty Service. Every
  method on it works and returns zero. Anything downstream that "detects absence"
  must use a value the API server always sets — here, `resourceVersion`.

- **Named string types survive `any` and marshal as strings.**
  `corev1.ProtocolTCP` inside a `map[string]any` emits `"TCP"`, because
  `encoding/json` dispatches on the underlying kind, not the declared type.

- **`intstr.IntOrString` is comparable with `==`.** All three of its fields
  (`Type`, `IntVal`, `StrVal`) are comparable, so
  `*port.TargetPort != intstr.FromInt32(want)` compiles and does the right thing
  (`managedapp_objects_test.go:582`). Go's `==` on structs is field-by-field and is
  a compile error the moment any field is a slice, map or func — which is why most
  API types need `reflect.DeepEqual` and this one does not.

- **`cursor := any(fields)`, not `cursor := fields`.** In `assertOwnsField`
  (`managedapp_envtest_test.go:606-621`) the loop variable must hold either a map or
  a leaf, so its type has to be `any`. `:=` infers the *concrete* type from the
  right-hand side, so without the explicit conversion the later `cursor = child`
  (an `any`) would not compile. Type inference in Go is local and unforgiving that
  way — there is no "widen the variable's type later".

- **`slices.Sorted(maps.Keys(node))`** (`:617`) is modern stdlib: since Go 1.23,
  `maps.Keys` returns an **iterator** (`iter.Seq[K]`), not a slice — unlike the old
  `golang.org/x/exp/maps.Keys`. `slices.Sorted` consumes an iterator and returns a
  sorted slice. Sorting matters here only because it is failure-message output, and
  an unsorted map range would make the same failure print differently every run.

- **`FieldsV1.GetRawBytes()`, not `.Raw`.** apimachinery deprecated direct field
  access so the representation behind `FieldsV1` can change; the accessor is the
  part promised to keep returning JSON. The linter (`SA1019`) caught this one.

- **`fieldsV1` JSON is a shape, not a document you should compare.** Keys are
  `f:<name>` for struct fields and `k:{...}` for list-map entries, nested like the
  object itself, with `.` meaning "the entry itself". The tests walk the path
  (`assertOwnsField`) rather than comparing the serialised blob, so they do not
  break the day the API server defaults one more field somewhere unrelated — a
  change to the test's environment, not to the claim under test.

- **`t.Fatalf` inside a helper needs `t.Helper()` and a return value.**
  `managedFieldsEntry` ends with `t.Fatalf(...)` followed by
  `return metav1.ManagedFieldsEntry{}` — unreachable at runtime, required by the
  compiler, because Go's flow analysis does not know `Fatalf` never returns.

- **A `switch` with no `default` is a legal no-op**, and here it is the intended
  behaviour (say nothing). Convenient in `recordOwnedObjectChange`; a real hazard
  when switching over an enum-like constant set, where Go gives you no
  exhaustiveness check at all.

- **Marker interfaces are Go's "sealed type" idiom.**
  `runtime.ApplyConfiguration` has one method, `IsApplyConfiguration()`, carrying no
  behaviour — it exists purely to make the compiler reject a `client.Object` at an
  `Apply` call site.

- **Builder setters are pointer-receiver and return the receiver**, so a chain is a
  single mutable object, not a persistent/immutable builder. `x := ac.WithReplicas(1)`
  and `ac.WithReplicas(1)` have the same effect on `ac`; there is no copy.

---

## 7. Check yourself

1. `desiredService` never sets `spec.type`. Someone runs
   `kubectl patch svc checkout -p '{"spec":{"type":"NodePort"}}'`. Walk through what
   the next reconcile does to (a) `spec.type`, (b) the allocated `nodePort`, in the
   case where the port list already matches bosun's claim, and in the case where it
   does not. Which of those two outcomes is a documented non-claim, and why can the
   apply alone not cause it?

2. Delete `client.ForceOwnership` from **both** `r.Apply` calls and run the full
   suite. Which tests fail, which pass, and — the interesting half — what would a
   cluster that has only ever run M2 (never M1) look like afterwards, versus one
   upgraded from M1?

3. `servicePortsNeedPrune` compares only `{port, protocol}`. Write down the exact
   sequence of foreign edits that leaves the Service in a state bosun will never
   correct, and say which single line of `desiredService` would close it — then say
   why closing it was rejected.

4. Change `cachedResourceVersion` back to a single `string` return (dropping the
   bool) and keep everything else. Which envtest fails, and what is the *production*
   symptom — be specific about which observable a human would see, and for how long
   it persists after the underlying failure clears.

5. Bosun ends up with two `managedFields` entries owning the same port key. Suppose
   the prune's trigger were narrowed to "only when the live list has more than one
   entry" (a plausible-sounding optimisation). Construct the sequence that then
   resurrects the wedge, naming the function in structured-merge-diff that does the
   resurrecting.

<details>
<summary>Answers</summary>

**1.** (a) `spec.type` is untouched in both cases: bosun never names it, so it is
not in bosun's field set, so the apply neither asserts nor prunes it — the field
belongs to `kubectl`'s manager and stays `NodePort`. (b) If the port list already
matches `{desiredPort, TCP}`, `servicePortsNeedPrune` returns false, no prune fires,
and the `nodePort` survives — because it is a non-key field of an entry bosun owns
partially, and bosun's apply simply does not mention `nodePort`. If the list does
*not* match (say the human also changed the port number), the prune fires,
`$patch: replace` replaces the whole list with an entry carrying no `nodePort`, the
API server sees a Service of type NodePort with no node port specified, and
allocates a fresh one — breaking anything pointed at the old one. That second
outcome is the documented non-claim in §2.4. The apply alone could never cause it,
because an apply that omits `nodePort` only removes the field if bosun previously
claimed it, and bosun never has; only the wholesale list replacement destroys it.

**2.** `TestReconcileAdoptsADeploymentLeftBehindByCreateOrUpdate`,
`TestReconcileForcesReplicasBackFromAForeignApplyManager`,
`TestReconcileAdoptsAnM1ServiceWhosePortChanged` and
`TestReconcileCorrectsAServicePortChangedByAnotherManager` fail with 409s
(the last two because the `kubectl-edit`/M1 `Update` entry owns the port fields the
apply must take). `TestReconcileIsIdempotent`, the sidecar test and the label test
all **pass** — they start from an empty namespace or only ever touch fields no one
else claims, so there is no conflicting owner. That asymmetry is the point: on a
green-field cluster where bosun creates everything, dropping force is invisible
indefinitely, right up until the first `kubectl scale` or the first Argo sync. On a
cluster upgraded from M1, *every* app fails *every* reconcile from the first pass of
the new binary, with `Ready=False`, `ReconcileFailed`, a Warning event per pass, and
no self-healing — the conflict is deterministic, so the rate-limited requeue retries
forever without progress.

**3.** Another manager adds `name: http` to bosun's own port entry (which it must do
if it is adding a second port, and may do on its own). The key `{8080, TCP}` is
unchanged, so `servicePortsNeedPrune` returns false and no prune ever fires; the
apply cannot remove `name` because bosun never claimed it, so the name is permanent.
From that moment the self-enforcing property is gone: a foreign apply *can* add a
second named port, because the result is valid — and it is then only corrected after
the fact, on the next reconcile whose prune fires, rather than rejected at the
source. The line that would close it is adding `.WithName("...")` to
`desiredService`'s `ServicePort()` chain (claiming the field, so the apply can
correct it) — rejected in D4 because under an exclusive claim a name buys no
validity, and having one converts an admission-time rejection of a foreign second
port into an unbounded per-reconcile prune fight with whoever keeps adding it.

**4.** `TestReconcileStaysSilentWhenTheCacheCannotBeRead` fails: with a single
return, a non-`NotFound` `Get` error yields `""`, which the switch reads as "the
object was not there", so the reconciler logs `Owned object converged
operation=created` and records a `Created` event. The production symptom is a
`Created` event on the ManagedApp **on every reconcile pass for as long as the
informer read keeps failing** — visible in `kubectl describe managedapp` and in the
events API. The recorder aggregates duplicates, so it shows as a single event with a
climbing count and a moving `lastTimestamp`, which reads to an operator as "this
object is being recreated in a loop". It persists past the failure too: events have
roughly an hour's retention, so the false claim outlives the cause.

**5.** With the trigger narrowed to "more than one entry", a single foreign edit
that *moves* the port number (a `kubectl edit` from 8080 to 9090, leaving one entry)
no longer fires the prune. Bosun's apply then adds `{8080, TCP}` back beside
`{9090, TCP}` → two ports → `spec.ports[N].name: Required value` on every subsequent
reconcile. Worse, the co-ownership now matters: bosun's own leftover `Update` entry
from an earlier prune still owns a key, and during the apply's prune step
`addBackDanglingItems` (`merge/update.go:342-344`) re-inserts list entries owned by
Updaters — so a stale key in bosun's *own* bookkeeping is enough to rebuild the
wedge with no foreign manager involved at all. The safety of the shipped design
rests entirely on the prune firing whenever the live key differs from desired, which
keeps that entry from ever holding a stale key.

</details>

---

## 8. Further reading

- [Kubernetes docs: Server-Side Apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/)
  — `managedFields`, field managers, conflicts and `force`, and the merge strategies
  (`listType: map`/`set`/`atomic`) behind §2.2 and §2.3.
- [KEP-555: Server-Side Apply](https://github.com/kubernetes/enhancements/tree/master/keps/sig-api-machinery/555-server-side-apply)
  — the design rationale, including why ownership is recorded per field and why an
  applier's set is replaced rather than unioned on each apply.
- [Kubernetes: Strategic Merge Patch (design doc)](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-api-machinery/strategic-merge-patch.md)
  — `patchStrategy`, `patchMergeKey` and the `$patch: replace` / `$patch: delete`
  directives used in §3.4.
- [`k8s.io/client-go/applyconfigurations` package documentation](https://pkg.go.dev/k8s.io/client-go/applyconfigurations)
  — the generated apply-configuration types, why every field is a pointer, and the
  `Extract*` helpers this milestone did not need.
- [Go blog: JSON and Go](https://go.dev/blog/json)
  — marshalling rules, `omitempty`, and named types over primitives; the background
  for §3.1's "unset vs zero" argument and §3.4's `corev1.Protocol` note.

---

## Related decisions

[ADR-0013](../adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)
(server-side apply, the field manager, always-force, the exclusive Service port
claim and the co-ownership consequence — **supersedes**
[ADR-0009](../adr/0009-createorupdate-now-server-side-apply-in-m2.md)) ·
[ADR-0014](../adr/0014-status-stays-a-status-update-not-an-apply.md) (status stays
`Status().Update`) · [ADR-0012](../adr/0012-design-flaws-route-back-through-design.md)
(the rule that sent the port-list flaw back through design rather than letting it be
patched in place — §2.3 exists because of it) ·
[Lesson 0002](0002-m1-level-triggered-reconciliation-and-fabricated-state.md) §3.2
(the `CreateOrUpdate` closure contract this milestone deleted) and §3.1 (embedding
is not inheritance — the `Apply` promotion hole in §4.2)
