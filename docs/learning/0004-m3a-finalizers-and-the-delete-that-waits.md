# Lesson 0004: Finalizers, and the delete that waits

- **Milestone:** M3a — a `platform.bosun.dev/managedapp-teardown` finalizer on the
  `ManagedApp` CR, plus explicit single-pass teardown of the owned Deployment and
  Service
- **Language:** Go 1.26 (controller-runtime v0.24.1, client-go / k8s.io/api
  v0.36.0, apimachinery v0.36.0)
- **Reading order:** `internal/controller/managedapp_controller.go` — the two
  new constants (`:37-51`, `:69-88`), then `Reconcile`'s two new branches
  (`:143-185`), then `ensureFinalizer` (`:255`) and `tearDown` (`:283`) →
  `managedapp_envtest_test.go` from `:1750` to `:2359`, which is the whole
  teardown suite in reading order, including its three fake-client seams

---

## 1. What we built

Until this milestone, deleting a `ManagedApp` was somebody else's problem. The
Deployment and the Service each carry an owner reference back to the CR
(`managedapp_objects.go:282-295`), so the API server's garbage collector reaps
them once the owner is gone. That works. It is also completely invisible: the GC
runs on its own schedule, emits nothing, and there is no instant at which an
operator can say "the app is gone". The CR itself vanishes the moment `kubectl
delete` returns, while its Deployment may still have Pods terminating a second
later. Nothing is wrong, and nothing is observable.

M3a adds a **finalizer** — a string in `metadata.finalizers` that the API server
treats as a veto on removal. Once bosun stores
`platform.bosun.dev/managedapp-teardown` on a `ManagedApp`
(`managedapp_controller.go:51`), a `DELETE` no longer removes the object. The API
server stamps `metadata.deletionTimestamp` and leaves the CR in place, readable,
in the state `kubectl` renders as `Terminating`. It stays there until every
finalizer on the list is gone. So the CR's *disappearance* becomes a statement:
bosun's cleanup completed. That is the entire product of this milestone — not a
new capability, a new **observable**.

The cleanup itself is `tearDown` (`managedapp_controller.go:283`): delete the
Deployment, delete the Service, then remove the finalizer, all in **one**
`Reconcile` pass. Each delete that actually removed something writes a log line
and a `Normal Deleted` event; a delete that comes back `NotFound` is silently
treated as success. If either delete is rejected, the finalizer stays on, the
error is returned so the workqueue backs off, and a single `Warning
ReconcileFailed` event carries the reason on the object itself. On a live kind
cluster the happy path is 0.146 s from `kubectl delete` to the shell prompt, with
both children `NotFound` afterwards, exactly two `Owned object deleted` log
lines, one `ManagedApp teardown complete`, two `Normal Deleted` events, and zero
warnings. The unhappy path was proved too: with the manager stopped, `kubectl
delete` hangs (exit 124 on a timeout) with the `deletionTimestamp` set, the
finalizer held, and both children still running — and the CR is released ~0.49 s
after the manager comes back, of which 269 ms is the reconcile itself.

The test package went from 32 top-level tests to 42. That ratio — one production
helper of 25 lines and two branches in `Reconcile`, against ten new tests and
three new fake-client seams — is the real shape of this milestone, and §4 is
about why.

---

## 2. The design decision

### 2.1 Teardown is one pass, not two

This is the decision the rest of the milestone hangs off, so it goes first.

The textbook finalizer protocol in most operator tutorials is two-phase: on the
first reconcile of a terminating object, issue the deletes and **return without
removing the finalizer**; on some later reconcile, check whether the children are
actually gone, and only then release. It reads as obviously safer — you never
promise cleanup you have not verified.

Bosun does not do that. `tearDown` deletes both children and removes the
finalizer in the same pass. The reasoning is in the doc comment at
`managedapp_controller.go:270-282`, and it is worth unpacking because it is a
statement about the API server, not about style:

**There is no interval to wait through.** An object is removed from etcd
synchronously with an accepted `DELETE`, *unless* one of two things is true: it
carries a finalizer of its own, or the caller requested foreground cascading
deletion (`propagationPolicy: Foreground`, which makes the API server add
`foregroundDeletion` to the object's own finalizer list and hold it open until
its dependents are gone). Neither owned kind here carries a finalizer, and bosun
issues a plain `r.Delete` with no `client.PropagationPolicy` option. So a `nil`
return from `r.Delete` already means the object is out of etcd. A second pass
would poll for a condition that was true before the first pass returned.

**And the second pass has nothing to wake it.** This controller never returns a
`RequeueAfter` — that was M1's decision, and lesson 0002 §2 explains why
level-triggered watches beat polling. The only thing that could enqueue the
terminating CR again is the `Owns()` watch firing on the child's own `Delete`
event. Watch events are not a delivery guarantee: an informer can drop and
resync, a manager can restart between the delete and the event, an event can be
coalesced. Miss it, and the CR sits in `Terminating` forever behind a finalizer
that nothing will ever remove again — the exact failure mode that makes people
hate finalizers, and one that requires a human with `kubectl patch --type=merge
-p '{"metadata":{"finalizers":null}}'` to clear. So the two-pass protocol would
have **bought a brand-new terminal failure mode in order to wait for an interval
that does not exist.** Rejected.

The alternative on the other side — **no finalizer at all**, which is what M1 and
M2 shipped and what `docs/adr/0001` originally reasoned for — fails the
milestone's actual requirement. It gives no blocking, no per-object narration
that outlives the CR, and nothing testable: in envtest there is no
kube-controller-manager and therefore no garbage collector at all
(`managedapp_envtest_test.go:1750-1757`), so "the children are gone afterwards"
would be a claim no test in this repo could make. Rejected.

**Re-open trigger.** Single-pass teardown is correct *because of a property of
the two kinds being deleted*, not because two-pass is wrong in general. The first
owned kind that carries its own finalizer, or does not delete instantly, breaks
the argument: a PVC (which carries `kubernetes.io/pvc-protection` while a Pod
mounts it), a `type: LoadBalancer` Service (whose cloud controller finalizes it
while the load balancer is deprovisioned), or M3b's CloudNativePG `Cluster`. When
one of those arrives, this decision is re-opened, and the version that replaces
it will need the wake-up mechanism the current one is allowed to do without.

### 2.2 `NotFound` is success — the load-bearing property

Single-pass teardown is only safe if it is safe to run **twice**, because it
will be. Two reconciles of the same CR can be in flight (a CR update event and a
child delete event both enqueue it); a manager can be killed after the deletes
and before the finalizer removal; an informer cache can serve a CR that etcd no
longer holds. Every one of those produces a second entry into `tearDown` with
some or all of its work already done.

The property that makes re-entry a no-op is that every write in `tearDown`
treats `NotFound` as success:

- the Deployment delete (`managedapp_controller.go:295-297`)
- the Service delete (same closure, so the same line)
- the finalizer-removal `Update` (`managedapp_controller.go:336-338`)

**The real bug found mid-milestone was that this had been applied to two of the
three and missed on the third.** The deletes tolerated `NotFound`; the removal
`Update` did not. The symptom is not a wedge — the next pass's own `Get` would
return `NotFound` and `Reconcile` would exit early — but it is a lie in the
telemetry: a completed teardown counted in
`controller_runtime_reconcile_errors_total`, a `Warning ReconcileFailed` event
attached to a CR that successfully finished, and a requeue for work that was
done. The class of bug is worth naming because it recurs: **a tolerance rule
applied to "the writes" rather than to "each write" gets applied to the ones that
look alike and missed on the one that looks different.** The two deletes look
like deletes. The `Update` looks like an update. It is neither — it is the third
delete in disguise, because on a terminating object removing the last finalizer
*is* what performs the deletion.

### 2.3 The removal `Update`'s outcome table

The finalizer-removal `Update` at `managedapp_controller.go:325` is the one write
in the controller whose every possible outcome had to be classified deliberately,
because it is the write that can wedge a CR. Optimistic concurrency is doing all
the work here, so this table is the core of the milestone:

| Outcome | Verdict | Why |
|---|---|---|
| `nil` | success | The finalizer is stored off. If it was the last one, the API server finishes the delete and the CR is gone. |
| `NotFound` | **success, silently** | The API server only drops a deleting object once its **last** finalizer is off. A CR that is no longer there is therefore proof that bosun's finalizer is already gone — removed by an earlier pass whose cache this one lagged behind. And this pass's two deletes already returned success-or-`NotFound`, so nothing is owed. Returning an error here would count a completed teardown as a failure. |
| `Conflict` (409) | **real error, return it** | A 409 means the API server compared `resourceVersion`s against a *stored* object — so the CR still exists. The next pass re-`Get`s it and converges three ways: the finalizer is still present (idempotent re-run against a fresh RV), or it is already off but a foreign finalizer holds the CR (`RemoveFinalizer` no-ops, the `Update` is a byte-identical write the API server collapses), or the CR is gone (`Reconcile`'s own `client.IgnoreNotFound` at `:140` ends the pass). None of the three wedges. |
| `Invalid` (422) | unreachable on this path | 422 on a finalizer write is what you get for *adding* a finalizer to a deleting object, or for an unqualified finalizer name. Here the list is only ever shortened, and a concurrent foreign change to the list is caught by the `resourceVersion` as a `Conflict` first. |
| `Forbidden`, throttling, timeouts, transport errors | real errors, return them | The rate limiter retries with backoff; the finalizer stays on; the CR stays visible in `Terminating`. |

The second row is the one that looks reckless — "swallow `NotFound` on a write"
is normally how you paper over a bug. What makes it safe is a property of
optimistic concurrency that is easy to miss: **name reuse cannot fool it.** Delete
a `ManagedApp` called `checkout` and immediately create a new one with the same
name, and the two objects share nothing but a key: the new one has a fresh
`resourceVersion` and a fresh `UID`. The stale in-memory object bosun holds
carries the old RV, so its `Update` is rejected as a `Conflict`, never applied to
the new object. There is no path on which swallowing `NotFound` strips a finalizer
off a CR the operator has just created.

### 2.4 A third write idiom, on purpose

Before this milestone the controller had exactly two ways to write:
server-side apply for owned objects (lesson 0003) and `Status().Update` for the
CR's status (ADR-0014). The finalizer is a third: a plain `r.Update` on the CR's
own metadata, guarded by `controllerutil.ContainsFinalizer`
(`managedapp_controller.go:255-265`). Three idioms in one 600-line file wants a
justification.

*Rejected: apply the CR.* Server-side apply would need a generated
`ManagedAppApplyConfiguration`, which this repo does not generate (the
`applyconfiguration-gen` step is not wired into `make generate`), and it would
have bosun take a field-manager claim on `metadata.finalizers`. That claim is
actively wrong: `metadata.finalizers` is a `listType: set` of plain strings with
no merge key, so bosun's claim is over *the whole list*, and the first time
another controller adds its own finalizer, bosun's next apply removes it —
silently, as a consequence of the apply protocol's "stop sending a field you
previously claimed and it is deleted" rule (lesson 0003 §5). A plain `Update`
against the object the cache just handed us is **additive**: the list bosun sends
is the list it read plus one entry.

*Rejected: `Status().Update`.* Not a trade-off, an impossibility. The status
subresource endpoint ignores every change outside `.status` (and the main
resource endpoint ignores changes to `.status` — that is the point of a
subresource). `metadata.finalizers` cannot be written through it at all.

**The `ContainsFinalizer` guard is required, not defensive.** An `Update` issued
on every pass is a write per reconcile per object; the shape it invites is a
`For()` watch fed by the controller's own writes, which is the same failure the
conditional `Status().Update` at `:210-215` exists to avoid. Worth being precise
about the mechanism, because the code comment states it in its simplest form: the
API server *does* collapse a byte-identical update — the etcd storage layer
compares the serialised object with what it holds and returns the existing object
without bumping the `resourceVersion` — so an unguarded add against an unchanged
object would not, by itself, close the loop. The loop needs one more ingredient,
and they are all things a real cluster has: a mutating admission webhook that
rewrites something on every update, a defaulting change between versions, a read
from a lagging cache that rewinds a field another writer just set. The guard is
what makes that entire line of reasoning unnecessary — and it also removes an
API round-trip from every steady-state reconcile, which is what
`managedapp_envtest_test.go:921-925` pins with `mutations == 0` on an unchanged
pass.

The asymmetry is the interesting part: **the removal `Update` at `:325` is
deliberately not gated** on `RemoveFinalizer`'s `bool` return. That is not an
oversight, and the reason is worth holding onto — `Add`/`RemoveFinalizer`'s bool
describes *the local slice*, not the stored object. Gate the removal on it and
you introduce this: a pass whose cached read has already lost the finalizer (the
cache saw a newer version) while etcd still holds it would find
`RemoveFinalizer` returning `false`, skip the only write that could release the
CR, and return `nil` — a wedged CR reported as a successful teardown. The
symmetric stale read on the *add* path is self-healing (a later watch event
delivers the truth and a later pass adds the finalizer), so the same predicate is
worth an early return there and worth ignoring here. Asymmetric cost, asymmetric
guard.

### 2.5 The event outlives the CR

`tearDown` emits both a log line and a `Normal Deleted` event per object removed
(`managedapp_controller.go:304-305`). That looks redundant until you ask where
each one goes. The log line goes to the manager's stderr, which belongs to
whoever runs the operator. The event is a **`corev1.Event` object in the
ManagedApp's own namespace**, with its own TTL (an hour by default), which
`kubectl describe` renders and which any operator with read access to that
namespace can find — *after* the CR it describes is gone. For a teardown, that is
the only surviving record. Hence `reasonDeleted` (`:88`) as `reasonCreated`'s
bookend.

This had to be reconciled with a rule the controller already held: it
deliberately does **not** emit an event when it corrects drift on an owned object
(`managedapp_controller.go:563-574`). The rule those two decisions actually share
is about **unboundedness**, not about frequency. Drift correction can fight
another writer indefinitely; each round *succeeds*, which resets the workqueue's
rate limiter, so the events come at whatever cadence the other writer sets, with
no ceiling. That is a stream. Teardown is not.

The amendment made later in the milestone is the more subtle half, and it is
stated in general form at `:69-87` for a reason. The failure paths *do* emit
`Warning ReconcileFailed` — on a rejected child delete, on a rejected finalizer
add. Those are bounded by two independent mechanisms: a failing pass returns an
error, so it repeats at the workqueue's **exponential backoff** (controller-
runtime's default limiter settles around one attempt every ~16 minutes), and
client-go's **`EventCorrelator`** aggregates repeats of the same
(object, reason, message) into one `Event` object with a rising `count`, which
`kubectl describe` shows as a single line. So the rule to carry forward is:
**success-path events must be bounded by something other than the workqueue;
failure-path events are already bounded by it.** Not "at most twice per CR
lifetime" — that happens to be true of `Deleted` today and stops being true the
moment a CR owns a variable number of children.

### 2.6 Nothing is written to a doomed object

The deletion branch returns at `managedapp_controller.go:164`, before the status
block. A terminating `ManagedApp` therefore gets **no `Status().Update` and no
condition**, ever. Two reasons, and the first is enough: a status written to an
object the API server is about to remove is a write nobody will read, racing the
removal for nothing — and if it lands after the finalizer comes off, it is a
`Conflict` or a `NotFound` that would be reported as a reconcile failure.

The second is why there is no `Terminating` condition either, despite it being
the obvious thing to add. A condition is only worth writing if someone can read
it. With single-pass teardown there is no interval during which anyone could: the
same `Reconcile` that would set it removes the finalizer a few hundred
microseconds later, and the CR is gone. A `Terminating` condition is a thing you
add when teardown *waits* — which is the same trigger that re-opens §2.1.

The scope of this decision is **conditions and status writes**, and it is
important that it does not swallow events. The `Deleted` and `ReconcileFailed`
events emitted from the deletion branch are separate API objects, written by the
recorder against the CR as a reference; they are not a `Status().Update` racing
the removal, and they survive it. That distinction is exactly why the deleting
exit can be silent in one vocabulary and loud in the other.

### 2.7 Where `NotFound` is swallowed on the add path: the call site

`ensureFinalizer` returns its error wrapped and unclassified (`:262`). The
`NotFound` tolerance lives at the **call site**, in `Reconcile`
(`managedapp_controller.go:172-185`):

```go
if err := r.ensureFinalizer(ctx, &app); err != nil {
	err = client.IgnoreNotFound(err)
	if err != nil {
		r.Recorder.Event(&app, corev1.EventTypeWarning, reasonReconcileFailed, err.Error())
	}
	return ctrl.Result{}, err
}
```

Putting the swallow inside the helper — `if apierrors.IsNotFound(err) { return
nil }` — is the shape a reader expects, and it is wrong. `ensureFinalizer`
returning `nil` means "the finalizer is on the object", and `Reconcile` acts on
that by falling through to `ensureOwnedObjects`. On the vanished-CR path that
would **create a Deployment and a Service owned by a UID that no longer exists**.
The API server accepts it happily — owner references are not validated against a
live owner at admission time — and the garbage collector, which resolves owners
by UID, finds nothing to resolve. On a real cluster the objects are orphaned
until a human notices; in envtest, where there is no GC at all, they simply stay.

So the swallow and the **early return** are one decision with two halves, and the
early return is the load-bearing one. This is not theoretical: the mutation that
removes the early return fails
`TestReconcileCreatesNoOwnedObjectsWhenTheManagedAppVanishesBeforeTheFinalizerLands`
(`managedapp_envtest_test.go:2226`) with `applies = 2` and both children present
in the namespace.

The same paragraph explains two smaller shapes that look like inconsistencies:

- **`tearDown` deliberately does not use `client.IgnoreNotFound`** even though it
  is exactly the "treat NotFound as nil" helper. `IgnoreNotFound` collapses
  "I deleted it" and "it was already gone" into the same `nil`, and the contract
  needs to tell them apart: only the former writes the log line and the `Deleted`
  event. So `tearDown` keeps the raw error and branches on
  `apierrors.IsNotFound` itself (`:295`, `:336`). An accepted deviation from the
  house helper, for a reason the helper cannot express.
- **`ensureFinalizer`'s warning uses `err.Error()`, not the flattened form.**
  That helper returns exactly one `fmt.Errorf` or `nil` — never an
  `errors.Join` — so there is no newline to flatten. The flattening at `:162` is
  scoped to the one call site that can produce a join.

### 2.8 What this milestone does not claim

Being explicit about non-claims is how a design stays honest under review. Every
item here was written down as a deliberate limit, not discovered afterwards.

- **This is not a correctness fix.** Owner references already garbage-collect
  both children (`managedapp_objects.go:282-295`,
  `WithController(true).WithBlockOwnerDeletion(true)`). The explicit deletes
  duplicate the platform's own GC, on purpose, for observability — and as the
  seam M3b's ordered teardown will hang off.
- **No ordering is claimed** between the Deployment and the Service. A Service
  selects Pods by label; there is no reference relationship in either direction,
  and deleting either first is equally correct. Ordering becomes a real question
  in M3b, where a stack composes resources that genuinely depend on one another.
- **`BlockOwnerDeletion` is orthogonal** to all of this. It constrains *foreground*
  cascading deletion only — it tells the GC to keep the owner alive until that
  dependent is gone — and bosun never requests foreground propagation. It is
  inherited from M2's apply configuration and does nothing on this path.
- **The deletes carry no UID precondition.** A Deployment recreated under the
  same name inside teardown's sub-second window would be deleted by bosun. The
  fix is `client.Preconditions{UID: &liveUID}`, which needs a `Get` first; the
  window is short enough and the scenario contrived enough that it was not worth
  the extra read on every teardown.
- **A CR deleted before its first reconcile never gets a finalizer.** There is no
  admission hook putting it there; the finalizer lands on the first pass. Delete
  faster than that and the CR is removed outright and the children fall back to
  the garbage collector — which is exactly the case
  `TestReconcileCreatesNoOwnedObjectsWhenTheManagedAppVanishesBeforeTheFinalizerLands`
  exercises. Accepted.
- **422 on the add path is deliberately unhandled.** If a CR is already
  terminating under someone *else's* finalizer, adding one is rejected
  (`metadata.finalizers: Forbidden: no new finalizers can be added if the object
  is being deleted`) as a 422, which `client.IgnoreNotFound` correctly does not
  swallow. The pass returns one counted error, and the next pass — which now sees
  the `deletionTimestamp` — takes the teardown branch and converges. One error,
  then correct behaviour, was judged better than a special case.

---

## 3. Language deep-dive

### 3.1 `!app.DeletionTimestamp.IsZero()` — a method call on a nil pointer

```go
// managedapp_controller.go:147
if !app.DeletionTimestamp.IsZero() {
```

Three Go mechanics stack up in that one line, and a newcomer would write it
differently.

**`DeletionTimestamp` is a pointer.** In `metav1.ObjectMeta` the field is
`DeletionTimestamp *Time`, because the API needs to distinguish "not set" from
"the zero time", and because `omitempty` on a struct value does not work — Go's
`encoding/json` has no notion of an empty struct, so the only way to make a
struct field omissible is to make it a pointer. (Lesson 0003 §3.1 makes the same
argument for every field of an apply configuration.)

**So the obvious code is `app.DeletionTimestamp != nil`.** That is what most
people write first, and it is not wrong — but it is not what the ecosystem
writes, and the reason is the third mechanic.

**`IsZero` has a pointer receiver that handles nil explicitly:**

```go
// k8s.io/apimachinery/pkg/apis/meta/v1/time.go:61
func (t *Time) IsZero() bool {
	if t == nil {
		return true
	}
	return t.Time.IsZero()
}
```

In Go, calling a method on a nil pointer is **legal**. A method with a pointer
receiver is just a function whose first parameter is the pointer; `nil` is a
perfectly good value for that parameter, and the call only panics if the body
dereferences it. This is one of the sharpest divergences from Java/C#, where
`obj.method()` on a null reference is an NPE at the call site by definition,
because dispatch goes through the object. Go's dispatch for a concrete type is
static — the compiler knows it is calling `(*Time).IsZero` and passes the pointer
as an argument.

(The distinction to keep separate: this works because `app.DeletionTimestamp` has
a **concrete** pointer type. A nil *interface* value has no method table at all,
and calling through it panics. A non-nil interface holding a nil pointer,
however, dispatches fine and behaves exactly like the above — which is the whole
`nil != nil` interface trap from lesson 0001 §6.)

The payoff is that `IsZero()` covers both "unset" and "set to the zero time" in
one call, so the idiom is total over the field's real domain, while `!= nil`
covers only one of them. Kubernetes code uses `IsZero()` uniformly; matching it
means a reader does not have to stop and check whether you meant something
different by the deviation.

One more thing hides in this line: **there is no `Terminating` phase field to
read.** The `deletionTimestamp` is the entire signal. `kubectl` synthesises the
word "Terminating" for display; nothing in the API stores it. A controller that
waited for a status to say "terminating" would wait forever.

### 3.2 `deleteOwned`: a closure, and why `errors.Join` here rather than early return

```go
// managedapp_controller.go:291-315
objectMeta := metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}

deleteOwned := func(kind string, obj client.Object) error {
	err := r.Delete(ctx, obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete %s %s: %w", kind, key, err)
	}

	log.Info("Owned object deleted", "kind", kind, "name", app.Name)
	r.Recorder.Eventf(app, corev1.EventTypeNormal, reasonDeleted, "Deleted %s %s", kind, app.Name)
	return nil
}

if err := errors.Join(
	deleteOwned("Deployment", &appsv1.Deployment{ObjectMeta: objectMeta}),
	deleteOwned("Service", &corev1.Service{ObjectMeta: objectMeta}),
); err != nil {
	return err
}
```

**The closure captures five things** — `r`, `ctx`, `log`, `key`, `app` — by
reference to the enclosing variables, not by value. Go closures capture
*variables*, so the compiler performs escape analysis and moves any captured
variable that outlives the frame to the heap; here the closure never escapes
`tearDown`, so the compiler can keep everything on the stack and inline the
calls. The reason to write it as a closure rather than a method on `*ManagedAppReconciler`
is that its only job is to avoid writing the same eight lines twice with `kind`
substituted, and every other input it needs is already in scope. A method would
have to re-derive `log` and `key` and take `app` as a parameter, which is more
surface area for the same behaviour. This is the Go equivalent of a private local
lambda in Kotlin or a nested function in Python, and it is idiomatic in exactly
this situation: local, used twice, not part of the type's contract.

**The `client.Object` parameter is an interface, satisfied implicitly.** Both
`*appsv1.Deployment` and `*corev1.Service` have `GetName`, `DeepCopyObject`,
`GetObjectKind`, and so on — through embedded `metav1.ObjectMeta` and
`metav1.TypeMeta` — so both satisfy `client.Object` without ever naming it. The
"accept interfaces, return structs" idiom shows up here in miniature: the
parameter type is the smallest interface that lets `r.Delete` do its job.

**The struct-literal stub is a complete DELETE request.** `r.Delete` needs
exactly two things from the object: its GVK (which it derives from the Go type
via the scheme) and its name/namespace. Everything else is ignored. So a
`&appsv1.Deployment{ObjectMeta: objectMeta}` with nothing else set produces
`DELETE /apis/apps/v1/namespaces/<ns>/deployments/<name>`. Reading the live
object first would only tell you whether the request is a no-op, which the
`NotFound` response already tells you — one round trip instead of two.

**`objectMeta` is copied, not shared.** Go struct assignment into a composite
literal is a value copy, so the Deployment and the Service each hold their own
`ObjectMeta`. Note precisely *why* that is safe here and not in general: the copy
is **shallow**. `ObjectMeta` contains `Labels map[string]string`, `Finalizers
[]string`, `OwnerReferences []OwnerReference` — reference types that would be
aliased between the two copies. Here they are all nil, so there is nothing to
alias. Set `Labels` on that shared literal and mutate it through one of the two
objects, and the other would see it. This is the same class of trap as the
slice-aliasing rules in lesson 0002 §3.2, and it is the single most common way
Go's "everything is a value" model bites someone coming from a language where
objects are always references.

**`errors.Join` over early return, and why the difference is real.** The obvious
sequential form is:

```go
if err := deleteOwned("Deployment", dep); err != nil {
	return err
}
if err := deleteOwned("Service", svc); err != nil {
	return err
}
```

That returns on the first failure, so a Deployment blocked by an admission
webhook prevents the Service from even being *tried*. The teardown then makes no
progress at all for as long as the policy stands, instead of the partial progress
it could make — and the error names one problem when there may be two.

`errors.Join` avoids that for a reason grounded in the language spec rather than
in the library: **the operands of a call are fully evaluated before the call
happens**, and the Go spec fixes the order — "all function calls, method calls,
and receive operations are evaluated in lexical left-to-right order". So both
`deleteOwned` calls run, Deployment first, and only then does `errors.Join`
combine their results. This is exactly the property that `&&`/`||` do *not* have
(they short-circuit) and the reason a `deleteA() == nil && deleteB() == nil`
formulation would silently reintroduce the early-return behaviour.

`errors.Join`'s contract fills in the rest: it returns `nil` if every argument is
`nil`, and otherwise a `*joinError` wrapping the non-nil ones. The happy path
therefore costs no allocation and needs no special-casing. `errors.Is` and
`errors.As` traverse a join (they walk the `Unwrap() []error` method), so
classification still works through it — which matters because `Reconcile` returns
this error and controller-runtime inspects it.

The `%w` verb in `fmt.Errorf("delete %s %s: %w", ...)` is what keeps that chain
intact. `%v` would render the API error into a string and destroy the wrapping;
`%w` stores the error and gives the result an `Unwrap() error` method. In this
file that is not cosmetic — see §3.3.

### 3.3 Error classification through wrapping: `IsNotFound` vs `IgnoreNotFound`

Three lines in this milestone classify Kubernetes API errors, and they are
deliberately not the same:

```go
// managedapp_controller.go:295 — inside deleteOwned, on the raw error
if apierrors.IsNotFound(err) { return nil }

// managedapp_controller.go:336 — on the removal Update's raw error
if apierrors.IsNotFound(err) { return nil }

// managedapp_controller.go:178 — at the call site, on an already-wrapped error
err = client.IgnoreNotFound(err)
```

`client.IgnoreNotFound` is literally three lines around the same predicate:

```go
// sigs.k8s.io/controller-runtime/pkg/client/interfaces.go:214
func IgnoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
```

and `IsNotFound` unwraps:

```go
// k8s.io/apimachinery/pkg/api/errors/errors.go:817
func reasonAndCodeForError(err error) (metav1.StatusReason, int32) {
	if status, ok := err.(APIStatus); ok || errors.As(err, &status) {
		return status.Status().Reason, status.Status().Code
	}
	return metav1.StatusReasonUnknown, 0
}
```

Read that expression carefully, because it is a compressed Go idiom doing two
things. `err.(APIStatus)` is a **type assertion with the comma-ok form** — a
direct "does this concrete value implement `APIStatus`?" check, cheap, no
allocation. If that fails, `errors.As(err, &status)` walks the `Unwrap()` chain
looking for the first error in it that implements the interface, assigning it to
`status` by pointer. And the `ok ||` short-circuit means the walk only happens
when the direct assertion fails. `errors.As` is the *only* correct way to
classify a wrapped error — the pre-1.13 idiom `err == ErrNotFound` or a string
match on `err.Error()` breaks the moment anyone adds context.

The consequence for `Reconcile:178` is a load-bearing dependency most people
would not notice: **`ensureFinalizer` wraps with `%w`, and if it wrapped with
`%v`, `client.IgnoreNotFound` at the call site would stop recognising the
error.** A vanished CR would then be reported as a reconcile failure, get a
`Warning ReconcileFailed` event on an object nobody can read, and be counted in
the error metric. The `%w` in `fmt.Errorf("add finalizer to ManagedApp %s: %w",
...)` at `:262` is not cosmetic — it is the reason a classification 90 lines away
still works. This is the single most important Go error-handling rule for a
senior engineer to internalise: **`%w` is a data-structure decision, not a
formatting one.** It is the difference between a linked list of errors and a
string.

Two smaller things in the same lines:

- **`apierrors.IsNotFound(nil)` returns `false`.** That is what makes the
  ordering in `deleteOwned` safe — `if IsNotFound(err)` before `if err != nil` —
  even though the first branch inspects a value that is usually nil. It reads
  strangely to anyone expecting a nil guard first, and it is correct.
- **`err = client.IgnoreNotFound(err)` reassigns; it does not shadow.** Inside
  `if err := ...; err != nil { ... }` the `err` is scoped to the `if` statement,
  so the assignment mutates that scoped variable and the `return ctrl.Result{},
  err` two lines later returns the *ignored* value. Write `err :=
  client.IgnoreNotFound(err)` instead — one extra colon — and you declare a
  second variable in the inner block, the outer `err` keeps the `NotFound`, and
  every deleted-early CR is reported as a reconcile failure. `go vet` does not
  flag it. This is Go's most reliable footgun, and the reason `-shadow` exists as
  an opt-in analyzer.

### 3.4 `controllerutil`'s three finalizer helpers, and the bools nobody uses

```go
// managedapp_controller.go:255-265
func (r *ManagedAppReconciler) ensureFinalizer(ctx context.Context, app *platformv1alpha1.ManagedApp) error {
	if controllerutil.ContainsFinalizer(app, managedAppFinalizer) {
		return nil
	}

	controllerutil.AddFinalizer(app, managedAppFinalizer)
	if err := r.Update(ctx, app); err != nil {
		return fmt.Errorf("add finalizer to ManagedApp %s: %w", client.ObjectKeyFromObject(app), err)
	}
	return nil
}
```

The three helpers are thin by design:

```go
// sigs.k8s.io/controller-runtime/pkg/controller/controllerutil/controllerutil.go
func AddFinalizer(o client.Object, finalizer string) (finalizersUpdated bool)
func RemoveFinalizer(o client.Object, finalizer string) (finalizersUpdated bool)
func ContainsFinalizer(o client.Object, finalizer string) bool
```

All three take `client.Object` and operate on the `[]string` behind
`GetFinalizers()`/`SetFinalizers()`. They are **pure in-memory mutations** — none
of them talks to the API server. That is the single most important thing to
internalise about this API, and it is where a newcomer's bug lives: `AddFinalizer`
followed by no `Update` compiles, runs, passes any test that inspects the
in-memory object, and stores nothing. The object bosun holds is a local struct
decoded from a watch event; mutating it is as consequential as mutating a DTO.

Both mutating helpers return a `bool` that this code ignores in both places, for
different reasons:

- On the **add** path, the information is already had: `ContainsFinalizer`
  guarded the call, so `AddFinalizer` returns `true` by construction. Reading the
  return would be asking a question already answered.
- On the **removal** path (`:324`), ignoring it is the deliberate choice
  explained in §2.4 — the bool describes the local slice, and the write has to be
  issued against the server regardless.

Go lets you discard return values silently, unlike Rust's `#[must_use]` (which
would make both of these a warning) or Java's `@CheckReturnValue`. That freedom
is why the *reason* for discarding belongs in a comment when it is not obvious,
which is what `:324`'s surrounding block does.

**The finalizer string is kind-qualified for two independent reasons.**
`platform.bosun.dev/managedapp-teardown` (`:51`) has a domain prefix because the
API server *validates* it: `metadata.finalizers` entries must be qualified names
(`<domain>/<name>`), and an unqualified one is rejected outright — the exception
being the handful of legacy `kubernetes.io/...`-style built-ins. And it names the
*kind*, not just the operator, because a second CRD in the same group later needs
its own: a shared `platform.bosun.dev/teardown` across two kinds gives you no way
to tell, from the object, which controller still owes work.

**Treat the string as immutable, exactly like `fieldManager`.** Rename it in a
later release and every CR created by the old version keeps a finalizer string
that no running controller recognises. Nothing will ever remove it. Every one of
those CRs wedges in `Terminating` on the next delete, and the fix is manual.
There is no migration path that does not involve a one-shot job patching the old
string off every existing object — which is why the constant carries that warning
in its doc comment (`:47-50`).

### 3.5 `strings.ReplaceAll` on a joined error, and the fake recorder's channel

```go
// managedapp_controller.go:161-162
r.Recorder.Event(&app, corev1.EventTypeWarning, reasonReconcileFailed,
	strings.ReplaceAll(err.Error(), "\n", "; "))
```

This is the entire reason `strings` is imported by this file, and it is three
language facts in a trench coat.

`errors.Join`'s `Error()` method concatenates its members **separated by
newlines** — that is specified behaviour, not an implementation detail. So the
one shape that produces a multi-line error here is "both child deletes were
rejected". An `Event` message with a newline in it is stored fine by the API
server and then wrecks the rendering: `kubectl describe` lays events out as a
table, one row per event, and a newline splits the row — at precisely the moment
an operator is reading that table to find out why a CR will not go away. So the
message is flattened to `"; "`.

`strings.ReplaceAll` returns a **new string**; Go strings are immutable byte
slices with no in-place mutation available. It allocates only if a replacement
actually occurs (the implementation returns the original string's header when
`Count` is zero), so the single-child path pays nothing.

The interesting part is on the test side. That transform is load-bearing and was,
for most of the milestone, **completely unpinned**: no test reached the
both-children-rejected join, so `ReplaceAll` could have been deleted and the
whole suite would have stayed green. What closed it:

```go
// managedapp_envtest_test.go:2093-2119
type rejectingOwnedDelete struct {
	client.Client

	rejectService bool
}

func (c rejectingOwnedDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	switch owned := obj.(type) {
	case *appsv1.Deployment:
		return apierrors.NewForbidden(...)
	case *corev1.Service:
		if c.rejectService {
			return apierrors.NewForbidden(...)
		}
	}
	return c.Client.Delete(ctx, obj, opts...)
}
```

Two Go mechanics worth naming. The **embedded `client.Client`** is the decorator
idiom lesson 0002 §3.1 covers: embedding an interface in a struct promotes all
its methods, so `rejectingOwnedDelete` satisfies `client.Client` while defining
exactly one method itself, and every other call falls through to the real client.
The **type switch with binding** — `switch owned := obj.(type)` — declares
`owned` with the matched concrete type in each case arm, which is why
`owned.Name` type-checks in both arms despite meaning two different structs.
(Note the `*corev1.Service` arm has no `return` when `rejectService` is false; it
falls out of the switch to the delegating call at the bottom. Go's `switch` does
not fall *through* between cases without an explicit `fallthrough`, so leaving an
arm without a return simply exits the switch — which is what is wanted here.)

And the assertion in the test that consumes it:

```go
// managedapp_envtest_test.go:2199-2211
var warning string
select {
case warning = <-recorder.Events:
default:
	t.Fatal("no event recorded, want a Warning naming both rejected deletes")
}

if strings.Contains(warning, "\n") { ... }
if !strings.Contains(warning, "; ") { ... }
```

`record.FakeRecorder`'s `Events` is a **buffered channel of strings**. A bare
`<-recorder.Events` on an empty channel would block forever, and a Go test that
blocks does not fail — it hangs until the package timeout, ten minutes later,
with a panic dump instead of an assertion. The `select` with a `default` arm is
the standard **non-blocking receive**: if no case is ready, `default` runs
immediately. This is the same primitive used for non-blocking sends into a
metrics channel or a "drop if the consumer is behind" queue, and it is the first
thing to reach for whenever a channel operation appears in test code.

The other half of that snippet is a testing-craft point: it reads the raw event
string rather than going through the suite's `recordedReasons` helper (`:437`),
because that helper keeps only the type and the reason — and the *message* is the
whole claim. A test asserting on the reason could never have caught a missing
`ReplaceAll`. §4.3 has the mutation proof.

---

## 4. What would break

### 4.1 The failure modes this design handles

Each of these has a named test, which is the point.

| Failure | What happens | Pinned by |
|---|---|---|
| Manager killed between the deletes and the finalizer removal | Restart re-enters `tearDown`, both deletes return `NotFound` silently, the removal succeeds, CR released | `TestTeardownIsIdempotentWhenTheOwnedObjectsAreAlreadyGone` (`:1886`) |
| Two reconciles of the same terminating CR in flight | The second reads a stale cache, deletes nothing, its removal `Update` returns `NotFound`, which is success; exactly one write, no `Deleted` event | `TestTeardownDoesNotErrorWhenTheManagedAppIsAlreadyGone` (`:1997`), asserting `counts.mutations == 1` |
| Removal `Update` rejected for any other reason (409 modelled) | Error returned, finalizer stays stored, CR stays in `Terminating`, workqueue backs off | `TestTeardownKeepsTheFinalizerWhenTheRemovalUpdateFails` (`:2054`) |
| A child delete rejected by policy | Finalizer stays on, one `Warning ReconcileFailed` on the CR, error returned for backoff | `TestTeardownReportsAWarningWhenAnOwnedDeleteIsRejected` (`:2131`) |
| *Both* children rejected | Same, and the joined message reaches the recorder on one line | `TestTeardownReportsASingleLineWarningWhenBothOwnedDeletesAreRejected` (`:2175`) |
| CR deleted before its first reconcile | Add returns `NotFound`, swallowed, pass returns early, **zero applies**, no warning | `TestReconcileCreatesNoOwnedObjectsWhenTheManagedAppVanishesBeforeTheFinalizerLands` (`:2226`) |
| Finalizer add rejected for any other reason | Error returned *and* announced, and still no children created | `TestReconcileReportsAWarningWhenTheFinalizerCannotBeAdded` (`:2289`) |
| A terminating CR reconciled again before it is released | No apply at all — the deletion branch precedes convergence | `TestReconcileDoesNotRecreateOwnedObjectsWhileTerminating` (`:2326`) |

The three seams that make the unreachable states reachable are worth studying as
a set, because between them they cover every way a controller's view can
disagree with reality:

- `staleManagedAppCache` (`:1940`) — the read is stale. It serves a snapshot for
  `ManagedApp` and passes everything else through to the real API server, which
  is what produces the `NotFound` on the write. Note the `DeepCopyInto` at
  `:1956`: without it, the reconciler's own `RemoveFinalizer` would mutate the
  snapshot and a later pass would read the mutation, so the fake would quietly
  stop being a *stale* cache.
- `conflictingManagedAppUpdate` (`:1966`) — the write loses a race. It returns a
  real `apierrors.NewConflict`, not a sentinel, so the production code's
  classification is exercised rather than bypassed.
- `rejectingOwnedDelete` (`:2093`) — the write is refused by policy, repeatably,
  which is what an admission webhook or an exhausted quota looks like and what
  distinguishes a wedge from a transient failure.

All three are installed by reassigning `reconciler.Client` **mid-test**, after
the setup passes have run unobstructed. That ordering is deliberate and appears
as a comment on each one: the finalizer these tests need on the CR has to have
been stored by a pass that was not being sabotaged.

### 4.2 Falsification over coverage

Every claim in this milestone was validated by **mutating the production code and
watching the right test fail**, not by counting covered lines. Coverage tells you
a line executed; it cannot tell you whether any assertion depends on what the
line did. Three episodes from this milestone, all of them evidence:

**The ordering falsification.** Moving the deletion branch to *after*
`ensureOwnedObjects` — i.e. converging a terminating CR before tearing it down —
made `TestReconcileDoesNotRecreateOwnedObjectsWhileTerminating` fail on exactly
its specified message, **while the end-to-end teardown test stayed green**. That
is the whole argument for that test existing as a separate test rather than
another assertion on the big one: the mutated controller re-applies both children
and then deletes them again, so the cluster afterwards is byte-identical. The
only observable that discriminates is the *write*, which is why the assertion is
on the `applies` counter (`:2347`) rather than on any object's absence.

**The `ReplaceAll` falsification.** Stripping `strings.ReplaceAll` from `:162`
fails the new both-children test on the literal embedded newline **while the
single-child test stays PASS**. Before that test existed, the transform was
unpinned — deletable, with a green suite. This is the clearest possible
demonstration that *what you assert on* matters more than *whether the line ran*:
the single-child test executed line 162 on every run and asserted on the event's
reason, which the mutation does not change.

**The negative control that had no right to fail.**
`TestTeardownKeepsTheFinalizerWhenTheRemovalUpdateFails` passed *before* the
`NotFound`-tolerance fix went in — correctly, because the pre-fix code also
returned an error on a `Conflict`. Its job is to stop "NotFound is success" from
becoming "failure is success"; it is a guard against a future mutation, not a
reproduction of a present bug. Its evidence therefore had to come from mutation
instead: change `if apierrors.IsNotFound(err)` at `:336` to `if err != nil` and
it fails. The general rule: **a reviewer must not read a passing negative control
as a skipped step.** Demand the mutation result instead.

### 4.3 A test can assert an ordering its body cannot observe

One test in this milestone was renamed, and the rename is the lesson.
`TestReconcileAddsTheFinalizerBeforeCreatingOwnedObjects` became
`TestReconcileStoresTheFinalizerAndConvergesBothOwnedObjectsInOnePass`
(`:1769`), because the body observes only the **end state**: after one pass the
CR carries the finalizer and both children exist. That end state is identical
whichever order the two steps ran in. The old name claimed a property no
assertion in the function could distinguish.

The ordering *is* covered — by
`TestReconcileCreatesNoOwnedObjectsWhenTheManagedAppVanishesBeforeTheFinalizerLands`,
whose `applies == 0` (`:2253`) is the only assertion in the suite that
discriminates on it — and the renamed test's doc comment now says so and points
at it (`:1763-1768`).

**A name that over-claims is a defect**, and a nastier one than a missing test,
because it is the artefact a future reader trusts when deciding whether a
property is already covered. Rename, and put the real coverage's location in the
comment.

### 4.4 The negative control on the test recipe itself

The last thing worth pinning is not code, it is the command. With a *relative*
`KUBEBUILDER_ASSETS`, this envtest suite hard-fails —
`unable to start control plane ... no such file or directory` — rather than
green-skipping. That is the property that makes a green `make test` mean
something: the suite cannot pass without a real API server having started.

The contrast is a bare `go test ./...`, which silently skips every envtest case
and prints a cheerful `ok`. If you take one habit from this section: **before
trusting a green run, break the environment on purpose and confirm it goes
red.** A test harness that degrades quietly is worse than no harness, because it
produces confident wrong answers.

### 4.5 Bugs a Go newcomer would plausibly have written here

Ordered roughly by how likely they are and how long they take to find.

1. **`AddFinalizer` with no `Update`.** Compiles, runs, mutates a local struct,
   stores nothing. Every in-memory assertion passes. Only a test that re-reads
   from the API server catches it — which is exactly why `:1784-1787` reads the
   CR back rather than inspecting the object the reconciler mutated, and says so
   in a comment.
2. **`err := client.IgnoreNotFound(err)` instead of `err =`.** Shadowing inside
   the `if` block. `go vet` is silent. Every early-deleted CR becomes a reported
   reconcile failure. §3.3.
3. **Wrapping with `%v` instead of `%w`.** Kills `errors.As` and therefore
   `IsNotFound` classification 90 lines away, in a helper the author never looked
   at. §3.3.
4. **Swallowing `NotFound` inside `ensureFinalizer`.** The intuitive refactor —
   "classification belongs with the operation" — and it creates orphaned children
   owned by a dead UID. §2.7.
5. **Removing the finalizer before checking the deletes succeeded.** The
   `errors.Join` result *must* gate the removal (`:312-322`). Release the CR with
   a Deployment still running and there is no object left to retry against and no
   record that anything is owed; the GC will not help, because the owner is gone
   and the reference is now dangling.
6. **`if app.DeletionTimestamp != nil`** — works, but diverges from every other
   operator in the ecosystem for no benefit, and misses the set-to-zero case.
   §3.1.
7. **A shared, non-nil `ObjectMeta` literal across both stubs.** Safe today
   because all its reference fields are nil; a landmine the moment someone adds
   `Labels:` to it. §3.2.
8. **A bare `<-recorder.Events` in a test.** Hangs the package for ten minutes
   instead of failing in milliseconds. §3.5.

### 4.6 One process note

Two findings in this milestone traced to **design** gaps rather than
implementation slips: the missing `NotFound` tolerance on the removal `Update`
(§2.2), and the unpinned `ReplaceAll` (§4.2). Both were routed back to the
architect with the finding attached, rather than patched in place by whoever
found them — the rule this repo records as
[ADR-0012](../adr/0012-design-flaws-route-back-through-design.md).

The empirical result is what makes the rule worth keeping: **both times, the
architect found a second, symmetric defect the original finding had not named.**
The `NotFound` report named the removal `Update`; the response also produced the
call-site-vs-helper analysis in §2.7. The `ReplaceAll` report named a missing
test; the response also produced the `rejectService` seam and the
assert-on-the-message-not-the-reason rule. A finding that traces to a design
assumption is evidence that the assumption was wrong *somewhere*, and the person
who wrote the assumption is best placed to find where else.

---

## 5. Compared to what you know

**A finalizer is a durable `defer`.** That is the closest single sentence. Go's
`defer` (and Java's `try`/`finally`, and Python's `with`) runs cleanup when a
frame exits, in-process, guaranteed only if the process survives. A finalizer
runs cleanup when an *object* exits, out-of-process, and is guaranteed *because*
it does not depend on any process surviving — the string sits in etcd, so a
manager that dies mid-teardown comes back to exactly the state it left. Where the
analogy breaks: `defer` cannot fail meaningfully (a panic in a deferred call
takes the whole frame), while a finalizer's cleanup is fallible, retried, and
observable, and its failure mode is "the object is stuck visible" rather than
"the cleanup was skipped". Stuck-and-visible is a much better failure than
silently-skipped, and that trade is the entire design.

**It is emphatically not `Object.finalize()` / `Cleaner` / `__del__`.** Those run
best-effort, on a GC thread, at an unspecified time, and cannot prevent the
object from being collected. A Kubernetes finalizer *prevents* removal
indefinitely and runs in a control loop you wrote. The naming collision is
unfortunate and worth actively resisting: if you carry the JVM intuition across,
you will underestimate both the guarantee and the wedge risk.

**Rust's `Drop` is the better ancestor, and its limitations explain the design.**
`Drop::drop` is deterministic, unlike a finalizer in a tracing GC — but it takes
`&mut self`, returns `()`, and cannot be `async`. That is why Rust codebases with
fallible or awaitable cleanup end up with an explicit `close().await?` and `Drop`
as a last-resort warning. Kubernetes hit the same wall at the distributed scale:
cleanup that can fail and must be retried cannot be a destructor, so it is a
separate control loop with a durable flag. The `deletionTimestamp` is the flag;
`Reconcile` is the retry loop.

**`resourceVersion` is an ETag, and 409 is a failed compare-and-swap.** If you
have used JPA's `@Version`, HTTP `If-Match`, or a DynamoDB conditional write, you
already have the whole model: the client sends the version it read, the server
rejects the write if it has moved, and the client re-reads and retries. The
Kubernetes-specific twist worth internalising is that **the 409 itself carries
information about existence** — the server could only have compared versions
against a stored object, so a `Conflict` proves the object is there. §2.3's table
is built on that single inference.

**`NotFound` as success on a delete is REST's idempotency rule.** A `DELETE`
returning 404 on the second call is the textbook example of an idempotent
operation whose *response* is not idempotent. Same rule here, extended: the
finalizer removal is also a delete in disguise, so it gets the same tolerance.

**Owner references are reference counting, not tracing GC.** The API server's
garbage collector maintains a graph keyed by owner **UID** and deletes a
dependent when its owners are gone. Two consequences that trip people up: the
reference resolves by UID, so a same-named replacement owner does *not* adopt the
old children (a dangling reference is dangling forever), and there is no
tracing/mark phase that would eventually notice unreachable objects. That is why
§2.7's "children owned by a dead UID" is a permanent leak rather than a delayed
collection.

**The `EventCorrelator` is Sentry's issue grouping, for Kubernetes.** Repeated
(object, reason, message) tuples collapse into one `Event` with a `count` and a
`lastTimestamp` rather than N objects, with an aggregation and a rate limit on
top. If you have reasoned about log-spam controls or alert dedup windows, §2.5's
"failure paths are already bounded" is the same argument you have made before.

**Where the whole model has no mainstream analogue.** The thing that has no
counterpart in a monolith is that **the delete is a request, not an action**.
`kubectl delete` writes an intention; some other process decides when it takes
effect; and the object remains fully readable in the meantime. Every framework
you know models delete as either synchronous or a soft-delete flag your own code
must remember to filter on. Here the flag (`deletionTimestamp`) is universal,
enforced by the platform, and the filtering (`if !...IsZero()`) is the first
branch of every controller in the ecosystem. The nearest thing in ordinary
engineering is the outbox/tombstone pattern — write the intent durably, let a
worker complete it, delete the row when the worker confirms — which is exactly
what this is, with etcd as the outbox and the finalizer list as the set of
outstanding workers.

---

## 6. Gotchas & idioms

- **Method calls on nil pointers are legal.** `(*metav1.Time).IsZero` exploits it
  deliberately. The panic comes from dereferencing, not from calling. Distinct
  from calling a method on a **nil interface**, which panics because there is no
  method table — see lesson 0001 §6 for the `nil != nil` interface trap.
- **`ObjectMeta` copies are shallow.** Reusing one literal across two objects is
  fine only while its maps and slices are nil. This is the same aliasing rule as
  slices; the value/reference boundary in Go runs *through* structs, not around
  them.
- **`errors.Join(nil, nil)` is nil.** No allocation, no special case needed at
  the call site. And `errors.Is`/`As` traverse joins via `Unwrap() []error`, so
  classification survives joining as well as wrapping.
- **Call arguments are fully evaluated, left to right, before the call.** That is
  what makes `errors.Join(a(), b())` run both. `&&`/`||` are the exception, and
  reaching for them here would silently restore early-return behaviour.
- **`apierrors.IsNotFound(nil) == false`**, so classifying before nil-checking is
  safe and reads oddly. Same for every `Is*` helper in that package.
- **`err = f(err)` vs `err := f(err)` inside an `if` block.** One line, opposite
  behaviour, no vet warning. When a block reassigns an error it intends to
  return, it is worth a comment saying so.
- **`%w` builds a data structure; `%v` builds a string.** Wrap when any caller
  might classify. In a controller, assume they will.
- **Discarded bools are invisible in Go.** `AddFinalizer`/`RemoveFinalizer` both
  return one, and there is no `#[must_use]` to make you notice. When you drop a
  return value for a reason, write the reason down.
- **Finalizer strings must be qualified names** (`domain/name`), and are
  effectively immutable once shipped. Same operational status as the field
  manager string from lesson 0003.
- **`Event` vs `Eventf`.** `Eventf` takes a format string and args; `Event` takes
  a pre-built message. `:305` uses `Eventf` because the message is templated per
  kind; `:161` uses `Event` because the message is an error string that must not
  be re-interpreted as a format (an error containing a literal `%s` would
  otherwise render as `%!s(MISSING)`).
- **A `select` with `default` is a non-blocking channel operation.** In test code
  it is the difference between an assertion failure and a ten-minute hang.
- **The type switch binds a new variable per arm.** `switch owned := obj.(type)`
  gives `owned` a different static type in each case; an arm with no `return`
  exits the switch rather than falling through.
- **Embedding an interface in a struct is the decorator idiom** and satisfies the
  whole interface while you implement one method. The hole it leaves — a method
  added to the interface later is promoted, not overridden, and your seam
  silently stops seeing those calls — is the same one lesson 0003 §4.2 hit with
  `Apply`.

---

## 7. Check yourself

1. Move `ensureFinalizer` *above* the `!app.DeletionTimestamp.IsZero()` branch,
   so it runs on every pass including terminating ones. In the ordinary case
   (bosun's finalizer already stored), what does it do and what does the API
   server do? Now construct the case where it is not a no-op, say what the API
   server returns, and explain why the controller wedges rather than recovering.

2. Change `ensureFinalizer`'s `fmt.Errorf("add finalizer to ManagedApp %s: %w",
   ...)` to use `%v`. Nothing in that function's behaviour changes. Which test
   fails, on which assertion, and what is the production symptom for a user who
   deletes a `ManagedApp` two milliseconds after creating it?

3. Make the removal `Update`'s `NotFound` a returned error instead of a success
   (`:336-338`). Which test fails? Then reason about the *production* impact, and
   be precise: does the CR wedge, and if not, what exactly does the operator see
   and for how long?

4. Replace the `errors.Join(deleteOwned(...), deleteOwned(...))` with two
   sequential early-return blocks. Which of the eight teardown tests fail, and on
   which specific assertion? (There is exactly one, and the answer explains why
   that test pins two things at once.)

5. `tearDown`'s deletes carry no UID precondition (§2.8). Write the exact
   interleaving in which that causes bosun to delete a Deployment it does not
   own, say which two-line change would close it, and give the cost of that
   change on every teardown — including the failure mode the extra call
   introduces.

<details>
<summary>Answers</summary>

**1.** In the ordinary case it is a no-op: the CR already carries the finalizer,
`ContainsFinalizer` returns `true`, `ensureFinalizer` returns `nil` without any
API call, and the pass proceeds into the deletion branch as before. The case
where it is *not* a no-op is a `ManagedApp` that is terminating under someone
else's finalizer while bosun's has never been stored — for example a CR deleted
before bosun's first reconcile but held open by another controller's finalizer,
or one bosun already released while a foreign finalizer remains. Then
`ContainsFinalizer` is `false`, `AddFinalizer` mutates the local slice, and the
`Update` is rejected by API-server validation:
`metadata.finalizers: Forbidden: no new finalizers can be added if the object is
being deleted`, surfaced as a 422 `Invalid`. `client.IgnoreNotFound` does not
swallow a 422, so the error is returned and announced — and crucially the pass
returns *before* the deletion branch, so `tearDown` never runs. Every subsequent
pass repeats it identically, because the rejection is deterministic: the CR is
never torn down and bosun never stops reporting errors. The current ordering has
no such state, because a terminating CR reaches `tearDown` before anything tries
to write to its finalizer list.

**2.** `TestReconcileCreatesNoOwnedObjectsWhenTheManagedAppVanishesBeforeTheFinalizerLands`
(`:2226`) fails, on two assertions: `Reconcile error = %v, want nil` and the
"want no `Warning ReconcileFailed`" check at `:2276`. The mechanism is in §3.3 —
`client.IgnoreNotFound` calls `apierrors.IsNotFound`, which reaches the API error
through `errors.As` and therefore through the `Unwrap` chain that only `%w`
creates. With `%v` the wrapped error is an opaque string, classification returns
`StatusReasonUnknown`, and the `NotFound` is treated as a real failure. The
production symptom: a user who creates and immediately deletes a `ManagedApp`
gets a `Warning ReconcileFailed` event, a bump in
`controller_runtime_reconcile_errors_total`, and a requeue — for a CR that was
correctly handled. Not a wedge (the retry's own `Get` returns `NotFound` and
exits at `:140`), but a permanently misleading error signal on a routine
operation, and one that will be indistinguishable from real failures on a
dashboard.

**3.** `TestTeardownDoesNotErrorWhenTheManagedAppIsAlreadyGone` (`:1997`) fails on
its `duplicate teardown Reconcile error = %v, want nil`. Production: the CR does
**not** wedge, because the CR is already gone — that is the premise of the path.
What the operator sees is a `Warning ReconcileFailed` event attached to a CR that
no longer exists (the API server accepts an Event whose `involvedObject` is gone,
so the event is created and lingers for its TTL, findable via
`kubectl get events` but with nothing to `describe`), plus one counted error in
the reconcile-error metric and one backed-off requeue that then finds `NotFound`
at `:140` and exits cleanly. So the impact is bounded to a single spurious
error+event per duplicate pass, lasting one event TTL — which is precisely the
kind of bug that is never urgent enough to fix and permanently degrades trust in
the error metric.

**4.** `TestTeardownReportsASingleLineWarningWhenBothOwnedDeletesAreRejected`
(`:2175`), on the `strings.Contains(warning, "; ")` assertion at `:2209`. With
early return the Service delete is never attempted, so `tearDown` returns a
single `fmt.Errorf` rather than a join; the message has no newline (so the first
assertion still passes) and no `"; "` (so the second fails). That test therefore
pins two things at once: that both deletes are attempted, and that the joined
message is flattened. The other seven pass — including the single-child rejection
test, which never had a second failure to lose.

**5.** The interleaving: bosun's teardown deletes the Deployment; between that
`DELETE` and bosun's Service delete, something recreates a Deployment with the
same name in the same namespace — a human re-applying a manifest, or a
`ManagedApp` of the same name recreated and reconciled by a second manager
replica. Bosun's *next* pass (or, with a slower API server, this one) issues a
`DELETE` by name that the API server happily applies to the new object, because
name is the only identity in the request. The fix is
`r.Delete(ctx, obj, client.Preconditions{UID: &live.UID})`, which makes the API
server reject the delete with a `Conflict` when the stored UID differs — but the
UID has to come from somewhere, so it requires a `Get` per child first: two extra
reads on every teardown, and a new decision about what to do when *that* `Get`
returns `NotFound` (answer: the same silent success, so the tolerance rule from
§2.2 now has five sites instead of three, which is precisely the shape of the bug
that milestone found). It was rejected on that cost/benefit, and written down as
a non-claim rather than left implicit.

</details>

---

## 8. Further reading

- [Kubernetes docs: Finalizers](https://kubernetes.io/docs/concepts/overview/working-with-objects/finalizers/)
  — the `deletionTimestamp` mechanism, why an object with finalizers is not
  removed, and the owner-reference interaction behind §2.1 and §2.8.
- [Kubernetes blog: Using Finalizers to Control Deletion](https://kubernetes.io/blog/2021/05/14/using-finalizers-to-control-deletion/)
  — a worked walkthrough of the stuck-object failure mode, including what it takes
  to unwedge one by hand; read it as the cost side of §2.1's rejected two-pass
  design.
- [Kubernetes docs: Garbage Collection](https://kubernetes.io/docs/concepts/architecture/garbage-collection/)
  — owner references, UID-based resolution, and the foreground/background/orphan
  propagation policies that §2.1 and §2.8 turn on.
- [Go blog: Working with Errors in Go 1.13](https://go.dev/blog/go1.13-errors)
  — `%w`, `errors.Is`, `errors.As` and the unwrapping chain that §3.3 depends on.
- [The Go Programming Language Specification: Order of evaluation](https://go.dev/ref/spec#Order_of_evaluation)
  — the left-to-right, all-operands-first rule that makes `errors.Join(a(), b())`
  attempt both deletes in §3.2.
- [`controllerutil` package documentation](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/controller/controllerutil)
  — `AddFinalizer`/`RemoveFinalizer`/`ContainsFinalizer` and their in-memory-only
  contract from §3.4.

---

## Related decisions

The five ADRs this milestone produced map one-to-one onto §2:

[ADR-0016](../adr/0016-single-pass-teardown-behind-a-finalizer.md) (teardown is a
single pass, gated by a finalizer — §2.1, §2.2) ·
[ADR-0017](../adr/0017-teardown-is-reported-with-events-not-only-logs.md)
(teardown is reported with Events, including a Warning on its failure paths —
§2.5) ·
[ADR-0018](../adr/0018-finalizer-written-with-a-guarded-metadata-update.md) (the
finalizer is written with a guarded metadata `Update`, a third write idiom —
§2.3, §2.4) ·
[ADR-0019](../adr/0019-no-condition-and-no-status-write-while-terminating.md) (no
condition and no status write while terminating — §2.6) ·
[ADR-0020](../adr/0020-notfound-on-the-finalizer-add-is-swallowed-at-the-call-site.md)
(the `NotFound` on the finalizer add is swallowed at the call site, not inside the
helper — §2.7)

And the prior art they build on:

[ADR-0012](../adr/0012-design-flaws-route-back-through-design.md) (design-traced
findings route back through design — §4.6 is the second and third time it paid
off) · [ADR-0014](../adr/0014-status-stays-a-status-update-not-an-apply.md)
(status stays `Status().Update`, the second of the three write idioms §2.4
distinguishes) ·
[ADR-0013](../adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)
(server-side apply and the field manager, the third idiom — and the source of the
owner references §2.8 says this milestone deliberately duplicates) ·
[Lesson 0003](0003-m2-server-side-apply-and-what-a-field-manager-owns.md) §2.2
(the request body *is* the ownership claim — why applying `metadata.finalizers`
would delete other controllers' entries) and §4.2 (the interface-embedding hole
the three new fake clients inherit) ·
[Lesson 0002](0002-m1-level-triggered-reconciliation-and-fabricated-state.md) §2
(level-triggered watches and the absence of `RequeueAfter`, which is what makes
§2.1's two-pass design unwakeable) and §3.1 (the decorator client these seams
extend)
