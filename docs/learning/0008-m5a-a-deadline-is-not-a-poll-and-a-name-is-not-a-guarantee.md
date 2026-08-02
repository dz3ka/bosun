# Lesson 0008: A deadline is not a poll, and a name is not a guarantee

- **Milestone:** M5a — a `PreviewEnvironment` CRD whose spec is a TTL and an
  inlined `PaymentStackSpec` template, a third reconciler that applies one child
  stack named `<env>--stack`, derives its expiry from
  `creationTimestamp + ttlMinutes`, asks to be woken exactly once at that
  deadline, and then **deletes itself** — after which its own finalizer runs the
  teardown a `kubectl delete` would have run
- **Language:** Go 1.26, controller-runtime v0.24.1. ~2,900 new lines: 108 of API
  types, 505 of reconciler, 217 of builders/derivations, and 1,685 of test.
  `cmd/main.go` gains 15 lines to wire the third reconciler and hand it
  `time.Now`.
- **Reading order:** `api/v1alpha1/previewenvironment_types.go` in full (it is
  short, and the two field comments *are* two design decisions) → then
  `internal/controller/previewenvironment_objects.go`, whose package comment
  makes a claim worth pausing on: this file is **clock-free** → then
  `previewenvironment_controller.go`, top to bottom, because the order of its
  three exits is load-bearing and reading it out of order hides that → then
  `previewenvironment_envtest_test.go:893-1041`, the two adoption tests, which
  are the milestone's centre of gravity → then `:68-104`, the eleven lines of
  fake clock everything else rests on.

**Two ideas, and they are not the same idea.** The first: *this operator's other
two controllers are purely level-triggered, and a deadline is the one thing a
watch cannot deliver* — so M5a introduces the only `RequeueAfter` in the codebase
and has to argue why that is not the polling ADR-0008 rejected. The second, and
the richer one: *a derived name buys disjointness, not a guarantee.* `--stack`
makes a collision improbable; only an ownership check makes it impossible, and
the ownership check has to be **the same function** on the way in and on the way
out or the two halves drift into disagreeing about what "ours" means. §2.2 is the
first; §2.4 through §2.6 and §3.3 are the second.

---

## 1. What we built

A `PreviewEnvironment` is a `PaymentStack` with an expiry date. Its spec has
exactly two fields: `ttlMinutes` (an integer, defaulted to 60, bounded 1-10080)
and `template`, which is a `PaymentStackSpec` **inlined verbatim** — the same
block `config/samples/platform_v1alpha1_paymentstack.yaml` holds, pasted into a
different kind. Applying one gets you a stack; walking away gets you nothing,
because an hour later the operator deletes the environment and everything under
it.

The reconciler is the third in the package and is structurally the other two,
stage for stage: fetch, the terminating exit, the finalizer, converge, one status
write. It adds one stage, and that stage is the milestone. After the terminating
exit and *before* the finalizer, it reads a clock once, computes
`remaining := expiresAt(env).Sub(now)`, and if that is `<= 0` it issues
`r.Delete(ctx, &env)` — a `DELETE` on the object it is currently reconciling.
Because the converging path put a finalizer on that object, the `DELETE` does not
remove it; it stamps a `deletionTimestamp`, which wakes the controller, which
takes the *terminating* exit, which tears the child stack down and only then
removes the finalizer. Expiry does not get its own teardown path. It gets the one
that already existed, by the simple expedient of doing what a human would have
done.

The child stack is named `<env.Name>--stack`, applied under its own field manager
with `ForceOwnership`, and — this is the part a reviewer had to find — it is
**never adopted**. Before every apply, `ensureChildStack` reads whatever is
standing at that name and refuses to write unless
`metav1.GetControllerOf(existing)` names this environment's UID. Absent → create.
Ours → apply. Anything else → the pass fails with `refusing to adopt it`, the
`Ready` condition goes False, a Warning event is emitted, and the foreign object
is not touched by so much as a `resourceVersion` bump. The same predicate guards
the teardown: an object bosun did not create is not an object bosun deletes.

---

## 2. The design decision

### 2.1 The seam is a clock, because Go gives you no other one

`time.Now` is a package-level function in the standard library. Go has no
monkeypatching, no `jest.useFakeTimers()`, no `freezegun`, no `Clock.fixed()` you
can slip into a static field. If a function calls `time.Now()` directly, **there
is no way to test it against any instant other than the present** short of
sleeping. That is not a style preference in Go; it is the mechanical situation,
and it is why the clock had to become a field on the struct:

```go
type PreviewEnvironmentReconciler struct {
	client.Client
	Recorder record.EventRecorder
	Now      func() time.Time
}
```

The alternative that lost is **sleeping in the test**. `ttlMinutes` has
`Minimum=1`, so the shortest legal TTL is sixty seconds, and `creationTimestamp`
is assigned by the API server and immutable — there is no combination of legal
writes that produces an already-expired environment. A sleep-based suite would
therefore cost a minute per expiry case, of which there are five, and the
boundary case ("exactly at the deadline") would be *unreachable*: you cannot make
a real clock read a specific nanosecond on demand. The injected clock does not
merely make the tests faster. It makes two of them possible.

The second alternative — and the more interesting one — is
`k8s.io/utils/clock.Clock`, an interface the repo already has transitively
through controller-runtime, which ships a `testing.FakeClock` with `Step`,
`Sleep`, `NewTimer` and `Waiters`. It lost on a narrow and checkable ground:
**this controller never sleeps and never holds a timer.** It reads the wall clock
once per pass and hands the waiting to the workqueue via `RequeueAfter`. The
whole of the `Clock` interface it would use is `Now()`, and a one-method
interface in Go has a smaller form — a function value. The trigger for switching
is written down rather than guessed at: the day this controller needs a `Timer`
or a `Sleep`, `func() time.Time` stops being sufficient and `clock.Clock` wins
outright, along with a `FakeClock` that already understands waiters.

### 2.2 `RequeueAfter` as a deadline, not a poll

ADR-0008 states flatly that "`Reconcile` never returns `RequeueAfter`", and
rejects it explicitly as a mechanism for polling a rollout: `Owns()` is the level
trigger, and re-reading a Deployment on a timer is re-implementing a watch badly.
M5a returns one anyway, and the distinction it rests on is worth stating
precisely, because "we made an exception" is not an argument:

- **A poll** asks the same question at a fixed interval and mostly gets the same
  answer. Its cost is `O(objects × ticks)` and it exists because the questioner
  has no better way of learning that something changed. That is the thing
  `Owns()` replaces, and it is what ADR-0008 rejected.
- **A deadline** asks to be woken once, at a computed instant, because a specific
  future event has no watch behind it. Its cost is `O(objects)` over the whole
  lifetime of the object. The passage of time generates no `watch` events; there
  is no informer for "it is now 11:30".

The two are distinguishable in code, not just in prose, and the test
(`previewenvironment_envtest_test.go:448-479`) is written to distinguish them:

```go
if result.RequeueAfter <= 0 || result.RequeueAfter > ttl {
	t.Errorf("RequeueAfter = %v, want it in (0, %v] ...", result.RequeueAfter, ttl)
}
if want := ttl - elapsed; result.RequeueAfter != want {
	t.Errorf("RequeueAfter = %v, want %v (the TTL minus the time already spent)", ...)
}
```

The window `(0, ttl]` is the *contract*: not positive means either never
(`RequeueAfter: 0` disables the timed requeue entirely) or a hot loop; longer
than the TTL means an environment outlives its deadline. The exact-value check is
the *discriminator*: a fixed 30-second poll sits comfortably inside that window
and would pass the first assertion. The follow-up in
`TestPreviewEnvironmentReconcileIsIdempotent` closes it from the other side — the
third pass, ten simulated minutes later, must ask for exactly ten minutes less
than the second did. A requeue that does not shrink is "a fixed interval wearing
the deadline's clothes".

### 2.3 Delete-self is the timer's terminal state

At expiry the controller could have done either of two things, and the one it
does is the less obvious one.

**Rejected: delete the child stack directly and mark the environment done.** This
needs a second teardown path — one for expiry, one for `kubectl delete` — kept in
step with each other for ever. It also leaves the `PreviewEnvironment` object
lying around in a permanent post-expiry state that the status vocabulary
(ADR-0010: `Ready` and `Progressing`, nothing else) has no word for, and it means
`kubectl delete previewenvironment` and a TTL running out leave the cluster in
*different* states.

**Chosen: the environment deletes itself.** `r.Delete(ctx, &env)` on the object
under reconciliation. Its own finalizer catches the delete and the terminating
exit — which already existed, and which is exercised by
`TestPreviewEnvironmentTeardownWaitsForItsStack` — does the teardown. The
consequence worth internalising is that **expiry adds no teardown code at all**.
It adds one branch that issues a `DELETE` and an event, and reuses everything
downstream. The property that falls out for free is that a TTL elapsing and a
human running `kubectl delete` are the same operation, which is why the operator
runbook has one procedure instead of two.

The ordering that makes this safe is the expiry check sitting **before**
`ensureFinalizer`. An environment whose TTL was already over on its first pass —
a manifest applied from a branch nobody merged, or a controller that was down
while the deadline went by — has no finalizer stored, so its `DELETE` removes it
outright rather than marking it, and it never reached `ensureChildStack`, so it
owns nothing to orphan.
`TestPreviewEnvironmentCreatesNoStackWhenItIsAlreadyExpired` asserts exactly
that: zero stacks, zero applies, zero mutations, and
`previewEnvironmentIsGone == true` rather than a `deletionTimestamp`.

### 2.4 Recompute, don't stamp — which is an application, not a new decision

The expiry is **never written to status**. `expiresAt(env)` recomputes it from
`creationTimestamp + ttlMinutes` on every call.

This is ADR-0027 (`status` is `observedGeneration` plus two-state conditions and
nothing else) and lesson 0002's fabricated-state warning applied to a new field,
not a fresh argument. But the *concrete* failure a stamped `status.expiresAt`
would produce here is sharper than the general principle and worth having in
mind:

> `ttlMinutes` is a **mutable spec field**. Somebody extends a preview they are
> still debugging from 60 to 180. A stamped expiry answers with whatever the TTL
> was when it was written, and the operator collects an environment whose spec
> says it has two hours left.

`TestExpiresAtIsRecomputedAfterATTLEdit` is that sentence as three lines of Go:
read the expiry, edit the TTL, read it again, assert the second is two hours
after the first. Note the test's own comment about why the table-driven
`TestExpiresAt` was not sufficient — the table varies the spec *before* the first
call, which a stamped implementation would also pass. The shape a stamped expiry
gets wrong is two reads of the *same object* straddling an edit.

The second, quieter payoff is restart safety. Nothing about the deadline lives in
process memory or in a status field, so a manager that restarts mid-TTL derives
the same instant on its first pass and requeues for what is left. There is no
timer to reconstruct because there was never a timer to lose.

### 2.5 `ttlMinutes` as an integer, and `template` as an inlined spec

Both API decisions turn on the same fact about custom resources, and it is a fact
that surprises people arriving from typed HTTP APIs: **the API server never calls
your Go type's `UnmarshalJSON`.** A CR is stored as unstructured JSON and
validated against the CRD's OpenAPI schema. Whatever parsing logic lives on the
Go side runs in the *client*, long after the write was accepted.

- **A duration string (`"1h30m"`) loses.** Nothing at the boundary can check it.
  `ttlMinutes: "abc"` would be admitted by any `type: string` schema and would
  fail inside the operator, on a pass whose only recourse is a `Ready=False`
  condition the person who applied it has already stopped watching. An integer
  with `Minimum=1, Maximum=10080` is checked completely, at the boundary, by the
  server. The unit goes in the field name so that `60` needs no legend. (A
  `Pattern` on a duration string is possible and was still worse: you would be
  re-deriving Go's duration grammar in a regex, and the two would drift.)
- **A reference to an external template object loses.** `templateRef:
  {name: standard-preview}` is the more "enterprise" shape and it costs a second
  CRD, a second watch, an unresolvable-reference state, and a preview that is no
  longer self-contained — deleting it would leave the template, and creating one
  would require editing something else first. The inlined `PaymentStackSpec` buys
  something concrete instead: **controller-gen copies PaymentStack's entire
  validation into this CRD verbatim** — both name patterns, the storage-size
  pattern, and both CEL uniqueness rules from ADR-0029 — and the API server
  applies PaymentStack's defaults to `spec.template` on write. A template is
  therefore *checked and completed* before any child object is built from it,
  which is why `desiredPaymentStack` has nothing to validate and why every
  builder dereferences `*Replicas` and `*Port` with no nil check.

`TestPreviewEnvironmentDefaultsEveryOptionalField` measures the half that is easy
to get wrong: the defaults being applied are the ones **copied into this CRD's
schema**, not the ones on the PaymentStack CRD, which never sees an object of
this kind. And `TestPreviewEnvironmentRejectsZeroTTL` is its negative control, in
the same shape lesson 0007 §3.4 argued for: a schema that was registered but not
enforced would make every defaulting assertion pass vacuously, so something has
to prove the server says no. `ttlMinutes: 0` reaching `Minimum=1` and returning
`Invalid` is that proof — and it is also the entire reason `TTLMinutes` is
`*int32` rather than `int32`, since without the pointer "unset" and "zero" are
the same value and an explicit `0` would be silently replaced by the default 60.

### 2.6 The child's name, and the two things it does and does not buy

This is the milestone's centre of gravity, and the shape of the finding matters
as much as the fix.

`previewStackName(env)` returns `env.Name + "--" + previewStackChildSuffix`.
ADR-0024's doubled dash, because suffixes contain no `--` and both sides of the
joint are alphanumeric, so the last `--` is always the separator and the parent's
name is recoverable from the child's. Every site that names the child goes
through that function — the builder, the label value, the not-ready message, and
**the `Get` teardown starts from**. Teardown recomputes the name rather than
listing, which is §2.7.

**What the suffix buys: disjointness from the likely collision.** M4a's GitOps
layer delivers a deliberately environment-neutral `PaymentStack` called
`payments` into every namespace it manages
(`config/gitops/base/paymentstack.yaml`). Nothing stops somebody opening a
`PreviewEnvironment` called `payments` beside it. Without the suffix those are
one object; with it they are two, and
`TestPreviewEnvironmentChildDoesNotCollideWithTheGitOpsStack` fails the day the
child's name goes back to being borrowed.

**What the suffix does not buy: a guarantee.** Nothing stops a human from naming
a stack `foo--stack`. A suffix lowers a probability. It is not a contract, and
the consequence of treating it as one is not a stale field or a confusing status
— it is data loss. The apply goes out with `ForceOwnership`, so over a foreign
stack it would replace the spec **and stamp bosun's controller reference onto
it**, after which teardown would look at that reference, recognise its own, and
delete the stack, its `ManagedApps`, and its `Cluster` with the PVC inside.

So the guarantee is a **read before the write**, and the crucial part of the
argument is what that read is for:

> It decides whether this environment may write to that name at all — not *what*
> to write.

That distinction is why it does not contradict the "apply unconditionally, never
read-before-write" rule the other two controllers follow. The rule forbids
reading to compute a diff, because server-side apply already owns that
comparison, field manager by field manager. It does not forbid reading to answer
an authorisation question the API server has no way to answer for you.

Three alternatives were weighed and each loses for a different reason:

- **Suffix only, no guard.** Rejected: it still adopts-and-destroys a stack
  literally named `<env>--stack`. It converts a likely collision into an unlikely
  one and calls that a fix. The probability is lower; the failure mode is
  identical.
- **Guard only, no suffix.** Rejected: the guard is read from the `Owns()`
  informer cache, so it has a lag window — a stack created milliseconds ago may
  not be in the cache yet, and the apply would go out believing the name was
  free. The suffix does not close that window; it makes it *empty*, because the
  likely real collision (`PreviewEnvironment/payments` beside
  `PaymentStack/payments`) is now two names. Cache lag is only dangerous when
  something is actually racing you for that name.
- **Create-then-Apply**, i.e. a `Create` first so that `AlreadyExists` is an
  atomic server-side answer, then apply on subsequent passes. Rejected
  explicitly, and this is the most Kubernetes-specific of the three trade-offs: a
  `Create` records an **`Update`-type entry in `managedFields`** that the next
  `Apply` must then take over. That is a real change to the server-side-apply
  ownership path lesson 0003 spent a milestone establishing, taken on to close a
  window the `--stack` suffix already makes empty.

### 2.7 One predicate, two directions — and why that is a contract

```go
func controlledByEnvironment(obj metav1.Object, env *platformv1alpha1.PreviewEnvironment) bool {
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.UID == env.UID
}
```

`ensureChildStack` refuses to **apply** over an object it answers false for.
`tearDownStack` refuses to **delete** one. They call the same function, and that
is a property of the design rather than a tidiness preference: the set bosun
collects must be exactly the set bosun created, and two separately-written
predicates that mean to say the same thing will eventually disagree — one gets a
`Kind` check added, the other gets relaxed to match on name, and the gap between
them is an object that bosun will write to but not clean up, or clean up but
never write to.

The identity is the **UID**, not the name (ADR-0028): a name is reusable the
moment an environment is deleted, so a reference matched by name would let a new
`PreviewEnvironment/pr-42` adopt — and then collect — the stack its predecessor
left behind. `TestPreviewEnvironmentWillNotAdoptAStackItDoesNotControl` runs
exactly that case as its second table row: same name, different UID.

That test also runs *both directions in one case*. Each row refuses the apply,
then advances the clock past the deadline and drives two more passes, asserting
that the environment collects itself and the foreign stack is still untouched.
The two halves of the shared-predicate contract are pinned by one test on
purpose, because a regression in either half loses the object.

**And the way the defect was found is the transferable part.** It was found by a
reviewer *after* the code passed its own tests — a green suite that reasoned
about the right thing at the wrong layer. The fix was then proven the only way a
fix to a defect like this can be proven: **revert exactly the two behavioural
bits and watch the tests fail in the defect's shape.** Not "a test failed" —
`assertStackUntouched` reported the foreign `payments` stack's spec replaced by
the environment's template, and its `ownerReferences` rewritten to point at the
`PreviewEnvironment`. That is the difference between a test that covers a line
and a test that would have caught the bug. If you write a regression test and
never run it against the broken code, you have written a test that passes; you
have not established that it fails.

---

## 3. Go deep-dive

### 3.1 A function value as a dependency, and the method-value trap underneath it

```go
// previewenvironment_controller.go:81
Now func() time.Time
```

```go
// cmd/main.go
previewReconciler := &controller.PreviewEnvironmentReconciler{
	Client:   mgr.GetClient(),
	Recorder: mgr.GetEventRecorderFor("previewenvironment-controller"),
	Now:      time.Now,
}
```

**`time.Now` with no parentheses is a value.** Functions in Go are first-class:
`time.Now` has type `func() time.Time` and is assigned like any other value.
There is no lambda, no `Supplier<Instant>`, no wrapper — the standard library
function *is* the production implementation of the seam. A one-method interface
in Go usually wants to be a function type, and this is the canonical case.

Now the test side, which is where the language does something a newcomer will get
wrong at least once:

```go
// previewenvironment_envtest_test.go:77-83
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) set(instant time.Time)   { c.now = instant }
func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }
```

```go
// :97-102
clock := &fakeClock{now: time.Now()}
reconciler := &controller.PreviewEnvironmentReconciler{
	Client:   writeCountingClient{Client: envtestClient(t), counts: counts},
	Recorder: recorder,
	Now:      clock.Now,
}
```

`clock.Now` — again with no parentheses — is a **method value**. Go builds a
closure that captures the receiver *at the point the method value is created* and
returns a `func() time.Time`. That is the whole seam: the reconciler holds a
function, the function holds a `*fakeClock`, and `clock.advance(10 *
time.Minute)` on line 553 of the test is visible to the reconciler on line 555
because both are looking at the same pointed-to struct.

**The trap is the receiver type.** Write it with a value receiver instead —

```go
func (c fakeClock) Now() time.Time { return c.now }   // value receiver
clock := fakeClock{now: start}                        // value variable
Now: clock.Now,                                       // captures a COPY, right here
```

— and the method value captures a **copy of the struct** at bind time. Every
subsequent `clock.advance(...)` mutates a struct the reconciler has never heard
of, and `Now` returns the same instant for the life of the test. The insidious
part is which tests still pass: everything anchored with `clock.set(...)`
*before* the reconciler is built, plus `CreatesNoStackWhenItIsAlreadyExpired` if
you happened to set the clock first, would go green.
`ReconcileIsIdempotent`'s third pass and
`DeletesItselfWhenTheTTLElapses` would fail, and the failure would look like a
bug in the reconciler rather than in the fixture. This is the same
pointer-vs-value method-set mechanic lesson 0001 covered for `SchemeBuilder`,
in the form where it silently produces wrong test results rather than a compile
error.

**Two more things about that field.** It is documented as *required and required
to be non-nil*, and the enforcement is a panic: calling a nil `func` value is a
nil pointer dereference. That is a deliberate choice over a nil check that
defaults to `time.Now`, on the grounds that a controller which silently invents
its own clock is a controller that quietly never collects anything — the same
argument the `Recorder` field makes next to it. And the `fakeClock` has **no
mutex**, which is safe only because every `Reconcile` in this file is invoked
directly from the test goroutine and no test here runs a manager. On a real
manager, `Reconcile` runs on worker goroutines; a `fakeClock` shared with a
running manager would be a data race, and `go test -race` would say so. The
comment states the precondition rather than paying for a mutex that no current
test needs, which is a defensible shortcut *because it is written down*.

### 3.2 One clock reading, one subtraction, and the `time` package's sharp edges

```go
// previewenvironment_controller.go:146-152
now := r.Now()
remaining := expiresAt(&env).Sub(now)

if remaining <= 0 {
```

```go
// previewenvironment_objects.go:76-78
func expiresAt(env *platformv1alpha1.PreviewEnvironment) time.Time {
	return env.CreationTimestamp.Add(time.Duration(*env.Spec.TTLMinutes) * time.Minute)
}
```

**`env.CreationTimestamp.Add(...)` is method promotion through embedding.**
`metav1.Time` is `struct { time.Time }` — an embedded field, not a named one — so
every method on `time.Time` is promoted onto `metav1.Time`. `Add` therefore
resolves to `time.Time.Add` and returns a plain `time.Time`, **not** a
`metav1.Time`. That is the correct outcome here (nothing downstream wants the
serialisation wrapper) but it is worth knowing it is promotion and not a method
`metav1` wrote: `Add`, `Sub`, `Before`, `After` and `Unix` all come through, and
`Equal` and `IsZero` are the ones `metav1.Time` **overrides**, which is §3.6.

**`time.Duration(*ttl) * time.Minute` — the conversion goes on the count.**
`time.Duration` is a defined type over `int64` counting nanoseconds, and
`time.Minute` is an untyped-constant-turned-`Duration` equal to `6e10`. Go has no
implicit numeric conversion, so `*env.Spec.TTLMinutes * time.Minute` does not
compile — `int32` and `Duration` are different types. The two places a newcomer
lands after that compile error are:

- `time.Duration(*ttl * 60) * time.Second` — works, but only accidentally: it
  does the arithmetic in `int32` first, and for a bound of 10080 it fits. Raise
  the bound and it silently overflows.
- `time.Duration(*ttl * int32(time.Minute))` — `int32(time.Minute)` is
  `int32(60000000000)`, which does not fit in an `int32` at all. This is a
  compile-time constant-overflow error if written as a constant and a silently
  wrong value if the operand is a variable.

The idiom is: **convert the scalar, then multiply by the unit constant.** It
reads as dimensional analysis (`count × unit`) and it does the arithmetic in
`int64`.

**`Sub` returns a `Duration`, so `remaining <= 0` is an `int64` comparison.** No
`Before`/`After` needed, and the boundary is unambiguous:
`expiresAt(env).Sub(now) <= 0` puts "exactly at the deadline" on the *expired*
side, which `TestTheExpiryBoundary` pins with five rows including the exact
instant. That test is also a small lesson in what *not* to extract: there is no
`hasExpired(env, now) bool` helper, because a one-line wrapper with a single call
site hides which side of the boundary the `<=` falls on. The test expresses the
boundary exactly as the reconciler expresses it.

**The monotonic clock, and why it does not bite here.** A `time.Time` returned by
`time.Now()` carries both a wall-clock reading and a **monotonic** reading, and
`Sub` uses the monotonic one *only when both operands have it*. `expiresAt`
derives from `creationTimestamp`, which came off the wire and has no monotonic
component, so this subtraction is pure wall clock. That is the right answer for a
deadline that must survive a process restart — a monotonic reading is meaningless
across restarts, and meaningless between the API server's host and the operator's
— but it means the correctness of the TTL depends on **clock agreement between
the API server that stamped `creationTimestamp` and the host running the
operator**. That is an honest limitation, not a bug, and it is §4.2.

### 3.3 The tagless switch, `metav1.Object`, and a nil check that is not optional

```go
// previewenvironment_controller.go:350-362
var existing platformv1alpha1.PaymentStack
switch err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: name}, &existing); {
case apierrors.IsNotFound(err):
	// Nothing at that name: the apply below creates it, and creating is the one
	// case where there is no owner to check.
case err != nil:
	return nil, fmt.Errorf("get the PaymentStack of PreviewEnvironment %s: %w", ...)
case !controlledByEnvironment(&existing, env):
	return nil, fmt.Errorf(
		"PaymentStack %s/%s already exists and is not controlled by PreviewEnvironment %s; refusing to adopt it",
		env.Namespace, name, env.Name)
}
```

Five distinct pieces of Go here, and four of them are places a newcomer goes
wrong.

**`switch <init>; {` is `switch <init>; true {`.** A `switch` with an init
statement and no tag expression evaluates each `case` in order as a boolean and
runs the first that is true. It is an if/else-if chain that scopes `err` to the
switch and lines the branches up so a reader can see there are exactly four
outcomes. The `existing` variable is declared *outside* the switch precisely
because it must outlive it.

**Case order is semantics, not style.** `apierrors.IsNotFound(err)` must come
before `case err != nil`, because a `NotFound` **is** a non-nil error. Swap them
and every absent child becomes a hard failure, the environment never gets a stack
at all, and the pass fails for ever with a message about a `Get`. This is the
single most common Kubernetes-client bug in Go, and the `switch` form makes the
ordering visible in a way `if err != nil { ... } else if ... ` does not.

**An empty case body is not fallthrough.** Go does not fall through between cases
unless you write `fallthrough`. So the first case's body — a comment and nothing
else — means "this is a recognised outcome, deliberately handled by doing
nothing, and here is why", and execution continues *after* the switch. The same
device appears in `tearDownStack`, where the "not controlled by us" case has an
empty body with eight lines of comment, and the fall-through-to-after-the-switch
is load-bearing: refusing to delete a foreign stack must not wedge the
environment, so the pass goes on to remove its own finalizer and let the object
go.

**`func controlledByEnvironment(obj metav1.Object, ...)` takes an interface.**
`metav1.Object` is the metadata accessor interface (`GetName`, `GetUID`,
`GetOwnerReferences`, …), and `*PaymentStack` satisfies it **implicitly**,
through the promoted pointer-receiver methods of its embedded `metav1.ObjectMeta`
— nobody wrote `implements`. This is "accept interfaces, return structs" doing
real work: the predicate is written once and applies to any Kubernetes object,
which is what lets both call sites share it.

The consequence a newcomer hits as a compile error: both call sites pass
`&existing` and `&stack`, never `existing`. `ObjectMeta`'s accessors have
**pointer receivers**, so they are in the method set of `*PaymentStack` and not
of `PaymentStack`. A value does not satisfy the interface. The error message
("PaymentStack does not implement metav1.Object (method GetName has pointer
receiver)") is one of the better ones Go produces, and understanding *why* is the
method-set rule: `T`'s method set contains only value-receiver methods; `*T`'s
contains both.

**`ref != nil &&` is load-bearing.** `metav1.GetControllerOf` returns
`*metav1.OwnerReference` and returns **nil** when no owner reference has
`Controller: true` — which is exactly the GitOps case, a stack nothing controls.
Go's `&&` short-circuits, so `ref != nil && ref.UID == env.UID` is safe; drop the
guard and every foreign, uncontrolled stack panics the reconcile with a nil
dereference. Depending on how the manager is configured that is either a failed
pass or a dead process, and either way it is a worse outcome than the refusal it
was supposed to produce. `types.UID` is a defined `string` type, so `==` is an
ordinary string comparison.

### 3.4 `*env.Spec.Template.DeepCopy()` — and why plain assignment is a bug

```go
// previewenvironment_objects.go:147
Spec: *env.Spec.Template.DeepCopy(),
```

Read the precedence carefully: this is `*(env.Spec.Template.DeepCopy())` — call
the generated deep-copy, which returns `*PaymentStackSpec`, then dereference it
to get a value to store in the child's `Spec` field.

The version a newcomer writes is `Spec: env.Spec.Template`, and it compiles, and
it produces a correct-looking object, and **`TestDesiredPaymentStackClaimsExactlyItsOwnFields`
still passes** because the serialised JSON is byte-identical. What breaks is
aliasing. Go struct assignment is a **shallow copy**: every field is copied, but
a `[]PaymentStackApp` field copies only the slice *header* (pointer, length,
capacity), so both structs index into the same backing array. `*int32` fields
copy the pointer. Mutate `child.Spec.Apps[0].Name` and you have rewritten the
`PreviewEnvironment` you read it from.

`TestDesiredPaymentStackSharesNoPointersWithTheEnvironment` is fourteen lines
that state exactly that:

```go
stack := desiredPaymentStack(env)
stack.Spec.Apps[0].Name = "rewritten"
*stack.Spec.Database.Instances = 99

if env.Spec.Template.Apps[0].Name != "checkout" { ... }
if *env.Spec.Template.Database.Instances != 1 { ... }
```

Note what this test is protecting against: **nothing that happens today**. The
current reconciler builds the child, converts it to unstructured, applies it, and
never mutates it. The aliasing is latent. The test exists because the day
somebody adds a "normalise the template before applying" step, the bug it creates
is a `PreviewEnvironment` whose *spec* silently changed — which will read as an
API-server or a user problem for a long time before anyone suspects a builder.
This is the class of test worth writing precisely when it cannot currently fail.

For a Rust reader: this is the exact hazard ownership eliminates. `env.spec.template`
would either move (and the compiler would stop you using `env` afterwards) or
require an explicit `.clone()`. Go gives you the shallow copy for free and leaves
the depth to you, which is why generated `DeepCopy` methods exist on every
Kubernetes API type in the first place.

### 3.5 The `(ctrl.Result, error)` contract, and where a `RequeueAfter` is legal

```go
// previewenvironment_controller.go:250-261
if err := errors.Join(ensureErr, statusErr); err != nil {
	return ctrl.Result{}, err
}

return ctrl.Result{RequeueAfter: remaining}, nil
```

**Every error path in this function returns a zero `Result`, and that is not
laziness.** controller-runtime **drops** a `Result` returned beside a non-nil
error and logs a warning: an error already earns a rate-limited retry from the
workqueue, and honouring a `RequeueAfter` as well would mean two competing
schedules for the same key. So `return ctrl.Result{RequeueAfter: remaining}, err`
is not "belt and braces", it is a line that does nothing but produce a log
warning. The retry the error earns re-runs `Reconcile`, which re-reads the clock,
which re-derives the deadline — the recompute-don't-stamp decision paying off
again.

`ctrl.Result{}` is the zero value and means "do not requeue". This is Go's
zero-value-is-useful design showing up in an API contract: the do-nothing result
requires no constructor and no `nil`.

**`errors.Join(ensureErr, statusErr)` returns nil when both are nil**, which is
what makes `if err := errors.Join(...); err != nil` a legitimate combined check
rather than a wrapper that always looks non-nil. Covered in lesson 0004 §3;
mentioned here only because it is what lets one `if` cover two independent
failures without losing either.

And the small pessimism the code admits to: `remaining` was computed *before* the
applies, so by the time it is returned it is a few milliseconds stale — the
requeue lands marginally early. That is the correct direction to be wrong in.
Waking early costs one extra pass that recomputes and requeues again; waking late
keeps an expired environment alive.

### 3.6 The message that must not contain the time

```go
// previewenvironment_objects.go:211-212
message := fmt.Sprintf("the stack is ready; the environment expires at %s",
	expiresAt(env).UTC().Format(time.RFC3339))
```

`derivePreviewEnvironmentConditions` takes **no clock**, and the `Ready` message
quotes an **absolute instant**, never a countdown. That is not cosmetic, and the
reasoning chains three separate mechanisms together:

1. `Reconcile` only writes status when something changed
   (`if statusChanged { r.Status().Update(...) }`).
2. Every status write bumps `resourceVersion`, which fires this controller's own
   `For()` watch, which schedules another reconcile.
3. This is the only controller that *also* wakes itself on a timer.

A message reading `expires in 47m12s` would differ on every pass, flip the
`statusChanged` gate every time, and turn (2) into a loop bounded by nothing — a
status write feeding the watch that produced it, on top of the timed requeue. An
RFC3339 instant is byte-identical on every pass that observed the same object, so
the gate holds.

The test that proves it is the shape worth stealing:

```go
// previewenvironment_envtest_test.go:553-579 (abridged)
clock.advance(10 * time.Minute)
thirdResult, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
...
if counts.mutations != 1 {
	t.Errorf("status writes across both passes = %d, want 1: the Ready message quotes an absolute "+
		"instant, so ten more minutes changes no byte of the status", counts.mutations)
}
if stored := getPreviewEnvironment(...); stored.ResourceVersion != versionBefore { ... }
```

Ten minutes pass *between two otherwise identical passes*. A countdown message
would pass every other test in the file and fail this one. Note also the
counters are **cumulative, not reset** — "the status-write count stays at one" is
only sayable against a counter that carried the earlier write forward, which is
the control-pass discipline this suite has used since lesson 0002.

One more `metav1` sharp edge appears in the same test:

```go
if !after.LastTransitionTime.Equal(&ready.LastTransitionTime) {
```

`metav1.Time.Equal` takes a **pointer** and is nil-safe — it is one of the
methods `metav1.Time` overrides rather than promotes, precisely so that comparing
two possibly-nil timestamps does not panic. And in the cluster-free tests,
`if got := expiresAt(env); !got.Equal(tc.want)` uses `time.Time.Equal` rather
than `==` for the standard reason: `==` on `time.Time` compares the monotonic
reading and the `*Location` pointer as well as the instant, so two `time.Time`s
denoting the same moment can compare unequal. **Never use `==` on a `time.Time`.**

---

## 4. What would break

### 4.1 Failure modes this design handles

| Failure | What happens | Pinned by |
|---|---|---|
| A `PaymentStack` at the child's name that nothing controls (ArgoCD's) | Pass fails with `refusing to adopt it`; the foreign object's `resourceVersion`, spec and owner refs are unchanged | `previewenvironment_envtest_test.go:907` row 1 |
| A `PaymentStack` at the child's name controlled by a *previous* environment of the same name | Same refusal — the UID differs, so it is not ours | `:907` row 2 |
| That refusal happening again on the way out, at expiry | `tearDownStack` falls through to the finalizer without deleting; the environment goes, the stack stays | `:979` |
| A `PreviewEnvironment/payments` beside the GitOps `PaymentStack/payments` | Two objects, not one: the child is `payments--stack` | `:1006` |
| An environment whose TTL was already over on its first pass | Deleted outright, no finalizer, no child, zero applies | `:693` |
| The TTL elapsing on a converged environment | Self-`DELETE`, exactly one `Expired` event, no status write, `RequeueAfter: 0` | `:615` |
| A second pass landing before the informer sees the `deletionTimestamp` | Re-enters the expiry branch, re-issues a harmless `DELETE`, narrates twice at most — bounded by the cache | `previewenvironment_controller.go:169-176` |
| `ttlMinutes` edited on a live environment | The deadline moves, in both directions, because the expiry is derived | `previewenvironment_objects_test.go:158` |
| `ttlMinutes: 0` | Rejected `Invalid` by the API server (the `*int32` makes explicit-zero distinguishable from unset) | `api/v1alpha1/previewenvironment_envtest_test.go:101` |
| A child stack still terminating when the environment is deleted | Teardown waits; the waiting pass emits no event and writes nothing | `previewenvironment_envtest_test.go:742` |
| A third controller reusing a sibling's field manager | Unit test fails on the collision | `previewenvironment_objects_test.go:72` |
| `Expired` leaking into the condition vocabulary | All four derivation cases checked for it as a reason *and* as a type | `:413` |
| Ten simulated minutes passing between two converged passes | No status write, no `resourceVersion` bump, no event, `RequeueAfter` shrinks by exactly ten minutes | `previewenvironment_envtest_test.go:491` |

### 4.2 What this does not prove

- **No `PaymentStack` controller runs in envtest.** Every child status in the
  file is fabricated by the test (`markChildStackReady`), and the "still
  terminating" state is produced by a test-owned finalizer standing in for the
  child's real one. The environment's *reaction* to a child is proven; the
  child's behaviour is not.
- **The tests' client is uncached.** `envtestClient` is `client.New(...)`, a
  direct API client — so the informer-lag window §2.6 reasons about does not
  exist in these tests. What they prove is the **predicate**, not the race the
  suffix exists to make empty. There is no test that could prove the latter
  without a real manager and deliberate timing.
- **`RequeueAfter` accuracy is untested and untestable here.** The tests assert
  the *value returned*, not that the workqueue honours it. In production it is a
  `AddAfter` on a delaying queue and is subject to ordinary scheduling delay; an
  environment is collected *within* a scheduling delay of its deadline, not at
  it.
- **Clock skew is unmodelled.** `expiresAt` mixes an instant the API server
  stamped with a reading from the operator's host. A host whose clock is two
  minutes fast collects every environment two minutes early. Nothing here
  detects that.
- **Nothing exercises two managers.** With leader election off, or a split-brain,
  two reconcilers would both notice the expiry and both issue the `DELETE`. That
  is idempotent (the second gets `NotFound`, which is swallowed) but it is
  reasoned, not tested.
- **`previewStackName` has no length guard.** The `--stack` suffix eats seven of
  the 63 characters a label value allows, so a long environment name composes
  past the limit seven characters sooner than before. ADR-0024's known gap,
  inherited rather than introduced, and the injectivity test does not check
  length.
- **A skipped suite reads as a pass.** Unchanged from lesson 0007 §3.4: an unset
  `KUBEBUILDER_ASSETS` turns every envtest file in this milestone into a silent
  green SKIP.

### 4.3 The bugs a newcomer would plausibly have written here

1. **`time.Sleep` in the tests instead of an injected clock.** Five minutes of
   suite time, and the exactly-at-the-deadline case is simply unreachable. §2.1.
2. **A value receiver on `fakeClock`.** The method value captures a copy; the
   clock freezes; the failures point at the reconciler. §3.1.
3. **`Spec: env.Spec.Template`.** Shallow copy — the child's slices alias the
   `PreviewEnvironment`'s. Invisible today, and a silent spec rewrite the day
   anything mutates the child. §3.4.
4. **`case err != nil` before `apierrors.IsNotFound(err)`.** Every absent child
   becomes a permanent hard failure. §3.3.
5. **Dropping the `ref != nil` guard** in `controlledByEnvironment`. Nil
   dereference on exactly the input the check exists for — a stack nothing
   controls. §3.3.
6. **The suffix without the guard, or the guard without the suffix.** The first
   lowers a probability and calls it a fix; the second leaves the informer-lag
   window open on the collision most likely to actually happen. §2.6.
7. **Two ownership predicates, one per direction.** They agree today. §2.7.
8. **Naming the child at the write site with `previewStackName(env)` and at the
   read site with a literal `env.Name + "--stack"`.** Compiles, works, and
   diverges the first time the suffix changes — leaving a stack that will never
   be torn down.
9. **Finding the child with a `List` and a label selector.** The name is derived
   and therefore *known*; a typed cached `Get` answers "does it exist" and "is it
   ours" in one call, and a selector scan re-opens the question of identity that
   the derivation already closed.
10. **Stamping `status.expiresAt`.** Fabricated state (lesson 0002), stale the
    moment somebody extends a TTL. §2.4.
11. **`RequeueAfter` as a fixed poll (`30 * time.Second`).** Passes the window
    assertion, fails the exact-value one, and costs a wake-up per object per tick
    for the lifetime of every environment. §2.2.
12. **Returning a `Result` beside a non-nil error.** Silently discarded plus a log
    warning. §3.5.
13. **A countdown in the `Ready` message.** Passes every test in the file except
    the idempotence one, and produces a self-feeding write loop in production.
    §3.6.
14. **`ttlMinutes int32` instead of `*int32`.** `0` becomes indistinguishable from
    unset and is silently defaulted to 60. §2.5.
15. **`ttlMinutes` as a duration string.** Unvalidatable at the boundary, because
    the API server never calls your `UnmarshalJSON`. §2.5.
16. **Deleting the child at expiry instead of deleting self.** Two teardown paths
    to keep in step, and `kubectl delete` no longer means the same thing as a TTL
    elapsing. §2.3.
17. **Putting the expiry check *after* `ensureFinalizer`.** An already-expired
    environment would create a five-child stack and then delete its own owner.
    §2.3.
18. **`==` on a `time.Time`.** Compares the monotonic reading and the location
    pointer too. §3.6.
19. **`time.Duration(*ttl * int32(time.Minute))`.** Overflows before the
    conversion. §3.2.
20. **Writing the adoption regression test without first reverting the fix.** You
    will have written a test that passes, not a test that catches the bug. §2.7.

---

## 5. Compared to what you know

**`Now func() time.Time` is constructor-injected `java.time.Clock`, and the
injection is not optional.** In Java you *could* call `Instant.now()` and reach
for PowerMock; in Python `freezegun` patches the module; in JS
`jest.useFakeTimers()` swaps the global. Go offers none of these — you cannot
rebind `time.Now` from a test, full stop. The analogy therefore breaks in a
useful direction: in most languages clock injection is good practice you can skip
under deadline pressure, and in Go it is the only seam that exists. The
compensating simplification is that the injected thing does not have to be an
interface; a `func` field is the whole of it.

**`RequeueAfter` is an SQS visibility timeout, or a self-re-arming `setTimeout` —
not a cron.** The reconciler asks the workqueue to hand this key back after a
delay, and the *next* pass decides whether to ask again. Where the analogy
breaks: the workqueue **deduplicates by key**. Five requeues for the same object
collapse into one entry, which is why a spurious extra requeue is cheap here and
would be a leak in a naive timer-per-object design. It is also why a fixed-interval
poll is worse than it looks — it does not stack up, it just never stops.

**Recompute-don't-stamp is a computed column versus a denormalised one.** You
have made this call in a database: store `expires_at`, or derive it from
`created_at + ttl` at read time. The forces are identical (indexability and read
cost versus staleness on update), and here the read cost is one addition and
there is nothing to index, so denormalising buys nothing and costs consistency.
Where Kubernetes sharpens it: `status` is a *published API surface* that clients
poll, so a stale stamped field is not just wrong internally — it is wrong in
something a user is looking at with `kubectl get -o yaml`.

**The adoption refusal is a compare-and-swap on ownership, or an `If-Match`
header — except it is not atomic.** The check reads a cache and the write happens
afterwards, so it is *advisory*, which is exactly why §2.6 argues the suffix and
the guard are both necessary and neither is sufficient. The genuinely atomic
version is `Create`-first, letting `AlreadyExists` be the server's answer, and
that was rejected for a Kubernetes-specific reason (a `Create` writes an
`Update`-type `managedFields` entry the next apply must take over). If you have
ever chosen between `INSERT ... ON CONFLICT` and `SELECT` then `INSERT`, this is
that decision with an extra term in it.

**TTL-based collection is Redis `EXPIRE` or a DynamoDB TTL attribute, except the
deletion is a first-class, observable, *blockable* operation.** Redis evicts;
nothing watches, nothing can object, nothing runs afterwards. Here the `DELETE`
sets a `deletionTimestamp`, a finalizer holds the object open, a controller tears
down a subtree, and only then does the object leave etcd. That is why "delete
yourself" is a sane terminal state for a timer in Kubernetes and would be an
absurd one in Redis.

**`metav1.Object` accepted as a parameter is Go's structural typing.** The
closest familiar thing is a TypeScript interface — `*PaymentStack` satisfies it
because it has the methods, not because anyone declared a relationship. Where it
breaks down for a Java or C# reader: satisfaction is checked at the *assignment*,
so an interface is a contract the consumer declares, not one the producer
publishes. That is what makes "accept interfaces, return structs" possible at
all.

---

## 6. Gotchas & idioms

- **You cannot patch `time.Now` in Go.** Inject a `func() time.Time` (or a
  `clock.Clock` if you need timers) or accept that the code is untestable off the
  present instant.
- **A method value captures its receiver at bind time.** `clock.Now` with a
  pointer receiver on a pointer variable is a live view; with a value receiver on
  a value it is a snapshot, and the snapshot compiles.
- **Calling a nil `func` field panics.** Same as a nil interface method call —
  and a deliberate contract if you document the field as required.
- **`metav1.Time` embeds `time.Time`**, so `Add`/`Sub`/`Before` are promoted and
  return plain `time.Time`. `Equal` and `IsZero` are overridden — and
  `metav1.Time.Equal` takes a **pointer** and is nil-safe.
- **Never `==` on a `time.Time`.** It compares the monotonic reading and the
  `*Location` too. Use `.Equal`.
- **`time.Now()` carries a monotonic reading; a decoded timestamp does not.**
  `Sub` uses monotonic only when both operands have it. Deadlines derived from
  stored timestamps are wall-clock, which is correct across restarts and
  vulnerable to skew.
- **Convert the scalar, then multiply by the unit:** `time.Duration(n) *
  time.Minute`. Converting the product overflows.
- **`switch <init>; { case ... }` is a scoped, ordered if/else-if chain.** Case
  order is semantics when the predicates overlap.
- **`apierrors.IsNotFound(err)` must be tested before `err != nil`.** NotFound is
  a non-nil error.
- **An empty `case` body is "handled by doing nothing", not fallthrough.** Go
  never falls through without `fallthrough`, so the comment-only case is
  idiomatic and execution resumes after the switch.
- **Struct assignment is a shallow copy.** Slice headers, maps and pointers
  alias. That is what generated `DeepCopy` methods are for, and
  `*x.DeepCopy()` is the idiom for "give me a value, not a pointer".
- **Only `*T` satisfies an interface whose methods have pointer receivers.**
  `metav1.Object` is the one you will hit first in Kubernetes code.
- **`metav1.GetControllerOf` returns nil** when nothing is the controller. Guard
  before dereferencing; `&&` short-circuits.
- **`ctrl.Result{}` is "do not requeue"**, and a non-zero `Result` returned beside
  a non-nil error is **discarded** — the error's own rate-limited retry wins.
- **`errors.Join(nil, nil)` is nil**, which is what makes it usable as a combined
  guard.
- **A status message containing "now" defeats a write-only-when-changed gate**,
  and on a self-requeueing controller that is an unbounded loop. Quote instants,
  not durations.
- **A regression test you never ran against the broken code is a test that
  passes.** Revert the fix, watch it fail in the defect's exact shape, restore.

---

## 7. Check yourself

1. Change `fakeClock`'s methods to value receivers and `clock` to a `fakeClock`
   value rather than a `*fakeClock`, leaving `Now: clock.Now` unchanged. Does it
   compile? Which of the six envtests in the file fail, and — more usefully —
   which ones **still pass**, and why does that make this the nastiest of the
   twenty bugs in §4.3?

2. Replace `Spec: *env.Spec.Template.DeepCopy()` with `Spec: env.Spec.Template`.
   Predict, before running: which unit test fails? Which unit test does **not**?
   Does any envtest fail? Explain the last answer in terms of what the reconciler
   does with the object `desiredPaymentStack` returns, and say what would have to
   change in the reconciler for the envtests to start failing too.

3. Revert both behavioural bits of the naming rule at once — make
   `previewStackName` return `env.Name`, and delete the
   `case !controlledByEnvironment(&existing, env)` arm from `ensureChildStack`,
   leaving `tearDownStack`'s intact. Name the two envtests that fail and quote,
   from the assertion messages, the two distinct kinds of damage they report. Now
   restore only the guard (still no suffix): which of the two still fails, and
   what does that tell you about which mechanism is the *contract* and which is
   the *probability*?

4. Change the converging exit to
   `return ctrl.Result{RequeueAfter: remaining}, errors.Join(ensureErr, statusErr)` —
   i.e. return the requeue on the error path too. Which test in the file catches
   it? (Look carefully — the answer may be "none".) What actually happens on a
   real manager, and why is the outcome arguably *worse* than a test failure?

5. Add `ExpiresAt *metav1.Time` to `PreviewEnvironmentStatus`, stamp it on the
   first converging pass, and change `expiresAt` to return the stamped value when
   it is set. Which existing test fails immediately? Now write the sequence of
   `kubectl` commands a user would run to produce a wrong collection, and say
   which of the two ADRs this violates — and why the answer is "both, for
   different reasons".

<details>
<summary>Answers</summary>

**1.** It compiles — that is the whole problem. `clock.Now` on a value with a
value receiver is a legal method value; Go copies the receiver at bind time. The
tests that **still pass**: `ReconcileCreatesItsStack` (never advances the clock),
`RequeuesForTheRemainingTTL` (sets the clock once, before the reconciler is
built — if the fixture sets it before construction; if after, this one fails
too), `TeardownWaitsForItsStack` (sets once), and
`ChildDoesNotCollideWithTheGitOpsStack`. The ones that fail:
`ReconcileIsIdempotent` (its third pass advances by ten minutes and expects
`RequeueAfter` to shrink; it will not), `DeletesItselfWhenTheTTLElapses` (the
clock never reaches the deadline, so the pass converges instead of expiring and
`deletionTimestamp` is nil), `CreatesNoStackWhenItIsAlreadyExpired` and the
expiry sub-test of `WillNotAdoptAStackItDoesNotControl` (same reason). It is the
nastiest bug in the list because the failures all name reconciler behaviour —
"deletionTimestamp = nil, want the expired environment deleted" — and none of
them names the fixture. You would go looking in `Reconcile` for a bug that is in
eleven lines of test helper.

**2.** `TestDesiredPaymentStackSharesNoPointersWithTheEnvironment` fails on both
assertions. `TestDesiredPaymentStackClaimsExactlyItsOwnFields` **passes** — the
serialised document is byte-identical, because aliasing is invisible to JSON. No
envtest fails, because the reconciler's only use of the returned struct is
`runtime.DefaultUnstructuredConverter.ToUnstructured(...)` followed by an
`Apply`; it never mutates the child, so the shared backing array is never
written through. The envtests would start failing the moment the reconciler
mutated the built object — normalising a field, injecting a label into
`Spec.Apps`, sorting the topic list — at which point the observable symptom would
be the `PreviewEnvironment`'s own **spec** changing without anyone writing to it.

**3.** `TestPreviewEnvironmentWillNotAdoptAStackItDoesNotControl` fails first, at
`t.Fatal("Reconcile error = nil, want the pass to fail rather than apply over a
foreign PaymentStack")` — with the guard gone the apply succeeds. Its
`assertStackUntouched` sub-test reports the two kinds of damage separately: the
**spec** comparison fails (the foreign stack's `gitops-only` app and
`delivered-by-argocd` cluster ref replaced by the environment's template) and the
**ownerReferences** comparison fails ("an apply under ForceOwnership would have
stamped bosun's controller reference on"). `TestPreviewEnvironmentChildDoesNotCollideWithTheGitOpsStack`
fails at "PaymentStacks in the namespace = [payments], want two". Restore only
the guard: the collide test **still fails** (with the suffix gone there is still
only one object, and the environment now refuses to converge at all), and the
adoption test passes again. That asymmetry is the answer: the guard is the
contract — it is what makes destruction impossible — and the suffix is the
probability, which is what makes the contract almost never have to fire. Neither
substitutes for the other.

**4.** **None.** Every test that asserts on `RequeueAfter` does so on a pass that
returned a nil error, so no assertion observes the error-path `Result`. On a real
manager, controller-runtime discards the `Result` and logs a warning per
occurrence, then applies the exponential backoff the error earns. The outcome is
worse than a test failure in two ways: the behaviour is *correct* (the backoff
retry re-reads the clock, so nothing is lost), which means nobody has a reason to
investigate; and the log fills with warnings that train operators to ignore
warnings from this controller. A line that does nothing but produce noise is
harder to remove later than a line that breaks something.

**5.** `TestExpiresAtIsRecomputedAfterATTLEdit` fails immediately: the second
read returns the stamped value, so `after` equals `before` rather than
`before + 2h`. The user sequence:
`kubectl apply -f env.yaml` (TTL 60) → wait for the controller to converge and
stamp → `kubectl patch previewenvironment pr-42 --type=merge -p
'{"spec":{"ttlMinutes":180}}'` → `kubectl get previewenvironment pr-42 -o yaml`
shows `spec.ttlMinutes: 180` → sixty minutes later the environment and its whole
stack are gone. It violates **ADR-0027** because `status` acquires a field that
is neither `observedGeneration` nor a two-state condition, and it violates the
fabricated-state principle of **lesson 0002** for a different reason: the stamped
field is not a *derived observation* of the world, it is a cached copy of a
computation over data the API server already stores — which means there are now
two sources of truth for one fact and no mechanism keeping them equal.

</details>

---

## 8. Further reading

- [Go spec: Method values](https://go.dev/ref/spec#Method_values) — the two
  paragraphs that explain why `clock.Now` on a value receiver captures a copy,
  and why the pointer-receiver form does not. §3.1 in one page.
- [Go docs: `time.Time` — monotonic clocks](https://pkg.go.dev/time#hdr-Monotonic_Clocks)
  — the package documentation's own section on when `Sub` uses the monotonic
  reading, why `==` is wrong, and what stripping the monotonic component means.
- [controller-runtime: `reconcile.Result`](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/reconcile#Result)
  — the `RequeueAfter` contract, including the documented behaviour when a
  non-zero `Result` is returned beside a non-nil error.
- [Kubernetes docs: Owners and Dependents](https://kubernetes.io/docs/concepts/architecture/garbage-collection/#owners-dependents)
  — what `ownerReferences[].controller` and `blockOwnerDeletion` actually do, and
  why the UID rather than the name is the identity §2.7 matches on.

---

## Related decisions

M5a introduced no new ADR at the time of writing; every decision above is either
an **application** of an existing one or a **scoped departure** from one, and the
departure is the `RequeueAfter`:

[ADR-0008](../adr/0008-conditions-derived-from-rollout-state.md) ("`Reconcile`
never returns `RequeueAfter`", and the explicit rejection of timed requeues as a
*poll* — §2.2 is the argument that a deadline is a different mechanism, and it is
the one thing in this milestone that most deserves an ADR of its own) ·
[ADR-0027](../adr/0027-stack-status-is-two-state-conditions-and-no-counts.md)
(`status` is `observedGeneration` plus two-state conditions and nothing else —
§2.4 is that rule refusing an `expiresAt` field) ·
[ADR-0024](../adr/0024-flat-app-list-with-deterministic-child-names.md) (the
doubled-dash derived child name — extended here to a second parent kind, with the
seven-character budget and the length gap inherited unchanged) ·
[ADR-0028](../adr/0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md)
(the controller reference's **UID** is the identity, not the name — §2.7's
predicate, and the reason the adoption test's second row exists) ·
[ADR-0013](../adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)
(a third, distinct field manager, pinned by a unit test) ·
[ADR-0022](../adr/0022-unstructured-apply-for-kinds-without-apply-configurations.md)
(unstructured apply for kinds with no generated apply configuration — bosun's own
types included) ·
[ADR-0016](../adr/0016-single-pass-teardown-behind-a-finalizer.md) and
[ADR-0019](../adr/0019-no-condition-and-no-status-write-while-terminating.md)
(single-pass teardown, and no status write while terminating — §2.3's expiry
reuses both rather than adding a path) ·
[ADR-0017](../adr/0017-teardown-is-reported-with-events-not-only-logs.md) (events
bounded by the object, not by the workqueue — why the waiting pass is silent and
why `Expired` fires at most twice) ·
[ADR-0010](../adr/0010-no-degraded-condition-in-m1.md) (two condition types, which
is why `Expired` is an event reason and never a condition) ·
[ADR-0029](../adr/0029-name-uniqueness-by-cel-not-listtype-map.md) (the CEL
uniqueness rules that `controller-gen` copies into this CRD along with the rest of
`PaymentStackSpec` — §2.5)

The prior art these lessons build on:

[Lesson 0002](0002-m1-level-triggered-reconciliation-and-fabricated-state.md)
(level-triggered reconciliation and the limits of fabricated state — §2.4 is that
warning applied to a derived deadline, and §3.6's write-only-when-changed gate is
the same mechanism seen from the loop-safety side) ·
[Lesson 0003](0003-m2-server-side-apply-and-what-a-field-manager-owns.md) (what a
field manager owns, and why a `Create` before an `Apply` leaves an `Update`-type
`managedFields` entry — the reason §2.6's third alternative loses) ·
[Lesson 0004](0004-m3a-finalizers-and-the-delete-that-waits.md) (the finalizer
and the delete that waits — the machinery §2.3's expiry reuses wholesale, and the
`NotFound`-is-success rule that makes a re-entered teardown converge) ·
[Lesson 0005](0005-m3b-composing-kinds-you-have-no-types-for.md) §2 (fixing at the
layer where the invariant is provable, and the observation that a green suite and
a reasoned ADR still missed a collision — §2.7 is the second instance of exactly
that, found the same way) ·
[Lesson 0007](0007-m4b-proving-an-absence.md) §3.4 (the negative control that
makes every other assertion in a schema suite non-vacuous — §2.5's zero-TTL
rejection is that pattern, and §3.4's aliasing test is its cousin: a test whose
value is that it *cannot* fail today)
