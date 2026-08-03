# Lesson 0011: Ready is not settled

- **Milestone:** M7a — PRD F11, the chaos/conformance suite. `internal/chaos/`,
  seven files, every one of them a `_test.go` behind `//go:build chaos`, driving
  the operator's whole lifecycle against a real kind cluster: owned objects
  deleted out from under a running manager, a foreign apply manager stealing
  `spec.replicas`, child custom resources deleted under their parents, and the
  manager itself `SIGKILL`ed mid-flight — with the manager built under the **race
  detector**. One command (`make chaos-e2e`), one CI step, ~1m25s measured.
- **Language:** Go 1.26, controller-runtime v0.24.1, apimachinery v0.36.0. ~2,150
  lines of new test code, 166 lines of new bash, and **zero lines changed under
  `internal/controller/`, `cmd/`, `api/` or `config/`**. That last number is a
  design outcome, not an accident: a conformance suite that had to change the
  thing it conforms against would not be measuring the thing.
- **Reading order:** `harness_test.go`'s constant block first — the budgets are
  the suite's argument in miniature → then `waitFor` and `waitQuiescent`, which
  are ~40 lines carrying most of the lesson → then `manager_test.go` from
  `managerProcess` to `launch`, which is where Go's process model shows up →
  then `unwatched_kinds_test.go` top to bottom, which is the one scenario whose
  *premise* is that the operator does nothing → then `auditManagerRun`, which is
  short and exists because of a bug class rather than a bug.

Line numbers below are against the uncommitted M7a tree at `5bed6d5`+dirty;
locate by symbol, because everything in `internal/chaos/` is new and everything
it cites in `internal/controller/` has moved at least once.

---

**Four ideas, and the third one cost a review round.**

The first: **there is a tier of claim below which every test in this repository
was, until now, structurally unable to reach.** envtest starts etcd and
kube-apiserver and stops. No kube-controller-manager, so no ReplicaSet. No
scheduler, so no pod placement. No kubelet, so nothing ever runs. Every
`status.availableReplicas` an envtest test in this repo asserts against is a
number *the test itself wrote* with a `Status().Update`. "Converges" is therefore
the one word in PRD F11 that no existing tier could evaluate, and the entire
justification for a fourth tier is that one word. §1.

The second: **the build tag is a mechanism, not a label.** `make test` is
hardcoded `go test -race -count=1 ./...` with no argument passthrough, so a
package that must never run there cannot be excluded by a flag — and the
alternative everybody reaches for, a `t.Skip` behind an environment variable,
has a failure mode this suite exists to make impossible: it reports success for
having tested nothing. The tag makes the files *not exist* for `./...`, and makes
the preconditions inside them *errors* rather than skips. §2.2.

The third, and the one that cost a review round: **`Ready` is not `settled`, and
a negative assertion needs `settled`.** `TestUnwatchedKinds` was green on its
first run and failed on all six leaves on an immediate second run. The scenario's
premise was right; its settle step was wrong. It waited for status *content*
(`Ready=True`) and called that quiet — but `For()` is registered with **no
predicate**, so the very status write that a wait for `Ready` observes has
already enqueued another pass of the same controller, and that pass re-applies
every object its parent owns. A positive assertion survives that. A negative
assertion ("the deleted object is still gone") is falsified by it. The fix is
`waitQuiescent`: poll `metadata.resourceVersion` and require it unchanged across
three consecutive polls. §2.5, §3.3.

The fourth: **when a system's steady state is "not ready", you assert the
transition, not the state.** A `PaymentStack` in this repository is permanently
`Ready=False`/`ChildNotReady`, because `deriveStackConditions` folds the CNPG
`Cluster` and every Redpanda `Topic` into readiness and nothing in this
environment reconciles either. So the stack scenarios steer by the *offender* —
which child the stack is currently blaming — and assert a round trip: the blame
moves to the deleted app, and moves back to the `Cluster` when the app heals.
`Ready=False` that never moved would have proven nothing. §2.4.

---

## 1. What we built

`internal/chaos` is a Go test package that owns no cluster and no binary. It
receives both from `hack/chaos-e2e.sh`, 166 lines whose entire job is the three
things a Go test cannot own: a kind cluster, the CRDs installed into it, and a
`go build -race -o bin/manager-race ./cmd`. Everything after that — starting the
manager, killing it, restarting it, asserting, and reading its logs back — is Go,
because a failure has to be able to name the scenario that caused it and quote
the manager's log beside it, and `set -euo pipefail` cannot do either.

Fourteen assertions across eight scenarios and one smoke test:

- **S1/S2** — an owned `Deployment` and an owned `Service` deleted out from under
  a live manager, each asserted back as a *new object* (UID differs) carrying
  *real pods* (`availableReplicas >= 1`) inside one 120s budget that covers both
  halves. S2 additionally re-checks ADR-0013's exclusive port claim field by
  field on the recreated Service, because a Service that comes back with two
  ports fails validation on every reconcile after it, forever.
- **S3** — a foreign field manager applies `spec.replicas: 5` with
  `ForceOwnership`, and the operator has to take back both the *value* and the
  *ownership record*. The `managedFields` half is the one that matters: a value
  can be correct while the field belongs to somebody else, which is exactly the
  state the next foreign write turns straight back into drift.
- **S4/S5** — a child `ManagedApp` deleted under its `PaymentStack`, and a child
  `PaymentStack` deleted under its `PreviewEnvironment`. Both are *subtree*
  claims: the delete cascades through bosun's own finalizers before anything can
  be rebuilt. S5 asserts the recreated child's controller owner reference by
  **UID**, because a reference with the right name and a stale UID resolves to
  nothing and silently converts the child into a permanent orphan.
- **S6a–f** — the six owned kinds nothing watches, asserted against their *real*
  contract rather than PRD F11's stated one. Below.
- **S7/S8** — the manager `SIGKILL`ed immediately after a delete, and the manager
  killed *before* the delete so no watch event is ever delivered to anything. S8
  is the only scenario in this repository whose repair path is the informer's
  initial LIST at startup.

Two things the suite deliberately does **not** do. It does not install a
CloudNativePG or Redpanda operator: the vendored CRDs make those objects
creatable, and "creatable" is all a claim about *what bosun wrote* requires. And
it does not change any production code to make itself easier to write — most
visibly in S7, where making the interrupt point deterministic would have needed a
fault-injection hook inside `Reconcile`, which the design review priced and
declined.

The manager runs under `-race` with `GORACE=halt_on_error=1`, which is the pair
that makes a data race *attributable*: the detector aborts the process the
instant it sees one, the liveness check folded into every wait notices within
500ms, and the scenario that provoked the race is the scenario that fails. A race
report at the end of a 16-minute run is a line in a log nobody reads.

---

## 2. The design decision

### 2.1 A Go test package, not a fourth bash scenario

The obvious home existed and was rejected. `hack/preview-e2e.sh` is 514 lines of
bash that already creates a kind cluster, runs the manager out-of-cluster against
it and asserts three scenarios; a fourth would have cost no new machinery at all.
Three properties of the thing being built killed it, and they are worth naming
because they generalise past this repo:

**(a) Independent findings.** `set -euo pipefail` is the discipline that makes
the existing scripts trustworthy — any command that fails ends the run — and it
yields *exactly one finding per run*. With ~14 scenarios that is a strict loss:
scenario 3 failing hides scenarios 4 through 14, so a change that broke four
things reports one, you fix it, and the next run reports the second. Go's
`testing` gives every scenario its own `*testing.T`, and `t.Errorf` continues
where `t.Fatalf` stops, at whatever granularity you choose.

**(b) Structured assertions.** S3's real assertion is on a `managedFields`
entry's `fieldsV1` — nested JSON whose keys are field names prefixed with `f:`.
In bash that means `jq`, a binary used **nowhere** in `hack/`, `.github/` or the
`Makefile`. The engineering standards treat a new dependency as a design
decision, and buying one to parse a field Go already types is not a decision that
survives being written down.

**(c) Conformance means the API.** This is the strongest of the three. A bash
suite that greps for `"replicas"` keeps passing after the field is renamed out
from under it — it is testing strings. A Go suite that imports
`platformv1alpha1` fails to **compile** on API drift. That is the strongest
assertion available in any language, and it is available for free only if the
suite is written in the language the API is defined in.

Two alternatives are worth recording because they look reasonable:

- **A new bash script that does not `set -e`.** Rejected because it
  re-implements a test runner — result accumulation, per-scenario naming, a
  failure summary — in the language with the worst tools for exactly that.
- **Ginkgo**, which kubebuilder scaffolds for e2e suites. Rejected by ADR-0002,
  unchanged: nothing here needs a second test framework, and the table-driven
  subtest shape the house already uses is what S6a–f wants anyway.

The residue is the split you can see in the tree: bash owns *the cluster, the
CRDs and the binary*; Go owns *the manager process and every assertion*. The
manager is on the Go side of that line specifically because killing it is a
scenario step, not setup.

### 2.2 The build tag is a mechanism, not a label

The second half of the decision, and the more interesting one.

```make
test:
	ASSETS=$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path) && \
		KUBEBUILDER_ASSETS=$$ASSETS go test -race -count=1 ./...
```

There is no `$(ARGS)`, no `$(GOFLAGS)`, no way to pass `-run` or `-skip` from a
caller. So a package that must never execute during `make test` cannot be
excluded by a flag — the flag has nowhere to come from. That leaves two
mechanisms, and the choice between them is the decision:

| | `t.Skip` behind an env var | `//go:build chaos` |
|---|---|---|
| Runs under `go test ./...`? | Yes — then skips | No: the files are not in any package `./...` can see |
| Can report success having done nothing? | **Yes** | No |
| Compiled by `go build ./...`, `go vet`, `gopls`? | Yes | **No** |
| Linted? | Yes | Only because `.golangci.yml` now lists the tag |

The repository already contains the env-var idiom, and it is *correct where it
is*:

```go
// internal/controller/managedapp_envtest_test.go
if os.Getenv("KUBEBUILDER_ASSETS") == "" {
	return m.Run()
}
```

That file shares a `go test ./...` with cluster-free packages. A developer with
no envtest binaries should still get the unit tests, so skipping is right. But
the chaos suite is never run by accident — `go test -tags chaos` is a thing you
type on purpose — so there is no run of it that legitimately proves nothing.
`checkPreconditions` therefore **errors** on every way the suite can be pointed
at nothing, and `TestMain` returns 1:

```go
func run(m *testing.M) int {
	if err := checkPreconditions(); err != nil {
		fmt.Fprintf(os.Stderr, "chaos: %v\n", err)
		return 1
	}
	// ...
	return m.Run()
}
```

Two consequences worth internalising. The first is that the tag is load-bearing
in the *linter config* too:

```yaml
run:
  build-tags:
    - chaos
```

Without that line, `golangci-lint` cannot compile the package, produces no
findings for it, and reports a green run that says nothing about ~2,150 lines.
`unused` is the concrete example: a helper nobody calls is invisible to a linter
that never built the file.

The second is the price, recorded honestly in ADR-0060: `go build ./...`, your
editor and `gopls` also ignore the package until told otherwise. A rename in
`internal/controller` can leave `internal/chaos` broken and nothing will say so
until CI's `live-e2e` job runs it. That is a real cost and the ADR carries it as
a re-open trigger — "the first time the tag hides a compile break long enough for
someone to merge it."

### 2.3 The watch gap: documented, not closed

ADR-0055 decided that an owned object is pre-read only if the controller already
`Owns()` it. `SetupWithManager` `Owns()` exactly two kinds:

```go
func (r *ManagedAppReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.ManagedApp{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Complete(r)
}
```

Six more objects — `ServiceMonitor`, `PrometheusRule`, `OpenTelemetryCollector`,
the `<app>-dashboard` `ConfigMap`, the CNPG `Cluster`, the Redpanda `Topic` — are
applied on **every** reconcile pass and watched by **nothing**. And there is no
periodic resync anywhere in this operator: the single `RequeueAfter` in the
repository is the `PreviewEnvironment` TTL, which carries a deadline and never
revisits child state.

Put those two facts together and you get a contract PRD F11 does not describe.
Delete a `ServiceMonitor` and it stays deleted — *not slowly, not eventually,
indefinitely* — until something unrelated reconciles its parent.

The user ruling was: **document the gap, do not close it.** ADR-0055 stands, and
the discrepancy with PRD F11's "owned resources converge within 2 minutes" is
resolved in the ADR's favour. Both the PRD and the ADR were amended to say so.

What makes this interesting as a *testing* decision is what the suite does with
it. The lazy option is to skip the six kinds. The chosen option is to encode the
real contract as **six positive conformance cases** in two halves that only mean
something together:

1. deleted, and left alone through a shared ~10s quiet window, all six stay gone
   — the watch really is absent;
2. the parent is touched, and all six come back inside 30s — the apply really is
   unconditional on every pass, so what is missing is the *trigger*, not the
   convergence.

Half (1) alone would pass against an operator that had never written these
objects at all, which is why half (2) is not optional. And the whole thing is
deliberately fragile in one direction: **a future watch that closed the gap would
fail half (1)**. That is the alarm. A documented limitation that no test would
notice being fixed is a comment; this is a contract.

One quiet window for all six deletes, not six windows. That is faster, and it is
also the stronger control: one stray reconcile of either parent restores *every*
object that parent owns, so a single leaked trigger fails four leaves at once
instead of hiding in whichever kind was not being observed at that moment.

### 2.4 Asserting against a system whose steady state is `Ready=False`

`deriveStackConditions` computes a stack's readiness by traversal, in this order:

```go
offender := ""
for _, app := range stack.Spec.Apps {
	name := childName(stack, app.Name)
	offender = childNotReadyMessage(managedAppKind, name, childConditions[...])
	if offender != "" { break }
}
if offender == "" {
	kind, name := cnpgClusterGVK.Kind, childName(stack, databaseChildSuffix)
	offender = childNotReadyMessage(kind, name, childConditions[...])
}
if offender == "" {
	kind := redpandaTopicGVK.Kind
	for _, topic := range stack.Spec.Messaging.Topics { /* ... */ }
}
```

Apps, then the `Cluster`, then the `Topic`s. Nothing in this repository
reconciles a `Cluster` or a `Topic` — the CRDs are vendored so the objects are
*creatable*, and no operator is installed — so neither ever acquires a status.
A `PaymentStack` here is therefore **permanently** `Ready=False`,
`Progressing=True`, reason `ChildNotReady`. A scenario that waited for
`Ready=True` would time out against a correctly behaving operator.

This is a genuinely common situation and most test suites handle it badly, by
asserting the terminal state they *can* reach and calling it a day. The problem
is that `Ready=False` is true before the scenario, during it, and after it — an
assertion satisfied by a constant proves nothing about the transition.

The suite's answer is to assert **which child is being blamed**, because
`ChildNotReady` is deliberately one reason for every child kind and only the
*message* says which. That gives a moving observable in a system with a fixed
boolean:

```go
// steady state: the app is healthy, so the first child that cannot report is the Cluster
waitForStackOffender(t, ns, stackName, cnpgClusterKind, childDatabase, convergenceTimeout)

// delete the child ManagedApp; blame has to move to it
waitForStackOffender(t, ns, stackName, managedAppKindName, childApp, ...)

// ... and back again once the app is rebuilt and Ready
waitForStackOffender(t, ns, stackName, cnpgClusterKind, childDatabase, ...)
```

Three properties of that round trip are worth stealing:

- **The baseline is waited for, not assumed.** The child app going `Ready` and
  the stack's status catching up are two writes by two controllers, and the
  second trails the first. Reading the offender once, immediately after
  `waitAppReady`, would be racing the stack's own reconcile.
- **The matcher is a prefix, not an equality.** `childNotReadyMessage` has two
  wordings — "reports no Ready condition" for a child with no status at all, "is
  not ready" for one reporting `Ready=False` — and a child moves between them as
  it converges. Which of the two a poll lands on is not something the scenario
  claims anything about; *which child* is:

  ```go
  func offenderNames(message, kind, child string) bool {
  	return strings.HasPrefix(message, kind+" "+child+" ")
  }
  ```

- **The delay in the first transition is the interesting part, and it is
  documented rather than tuned away.** The child `ManagedApp` carries bosun's
  finalizer, so `DELETE` only *starts* a teardown; until it finishes, the stack
  keeps re-applying a terminating object that still reports `Ready=True` from
  before. The blame moves only when the object is really gone and the pass after
  that creates one with no status yet.

### 2.5 The review finding: `Ready` is not `settled`

This is the richest thing in the milestone, and it is a bug in a *test's model of
the system under test* rather than in either.

**The symptom.** `TestUnwatchedKinds` passed on its first run and failed on all
six leaves of `StayDeletedWithNoReconcileOfTheParent` on an immediate second run.
Every object it had just deleted was back.

**The wrong diagnosis** — and it is the one everybody reaches for first — is that
the scenario's premise is false: something *does* watch these kinds, ADR-0055 is
wrong, close the finding by widening the assertion. That would have been a
regression written into a conformance test.

**The right diagnosis** starts by taking the premise seriously and asking what
else could have re-applied the objects. And the answer is: a reconcile of the
parent that was *already queued when the deletes happened*. The apply is
unconditional on every pass. Any in-flight pass restores all six.

So the question becomes: is quiescence — "no pass is in flight" — a state this
operator actually reaches, and did the old settle step establish it?

**Quiescence is genuinely reachable here**, and that is not true of every
operator. Two facts make it true:

```go
// managedapp_controller.go — and paymentstack_controller.go has the twin of this
// Skipping the write when nothing changed is a correctness guard, not an
// optimisation. A Status().Update whose object is byte-identical to the
// stored one is collapsed by the API server, so it does not bump the
// resourceVersion and wakes nobody — but any that does land bumps it, which
// wakes this controller's own watch, which reconciles again.
var statusErr error
if statusChanged {
	if err := r.Status().Update(ctx, &app); err != nil { /* ... */ }
}
```

Both reconcilers guard the status write on a **computed** `statusChanged`. A pass
that finds nothing to change writes nothing, wakes nobody, and the self-wake
chain terminates. And with no periodic resync anywhere, nothing else bumps the
object. So "the operator has nothing left to do" is a real terminal state, and it
is observable.

**The old settle step established status content, never quiescence.** It waited
for `Ready=True`. Three things are wrong with that, and they compound:

1. **`For()` carries no predicate.** `ctrl.NewControllerManagedBy(mgr).For(&ManagedApp{})`
   with no `builder.WithPredicates(...)` enqueues on *every* update event for the
   watched kind, status writes included. So the `Ready=True` write that
   `waitAppReady` observes **is itself a pending enqueue**. The wait returns with
   a reconcile already queued, by construction. `Ready` is not `settled`; it is
   the last interesting thing that happened before one more pass.

2. **The `PaymentStack` was never waited on at all, and it is two passes
   behind.** The stack sees its children through `Owns(&ManagedApp{})`. So the
   child app's final status write → an event → a stack reconcile → the stack
   recomputes its conditions and writes its own status → the stack's own
   predicate-less `For()` watch → one more stack reconcile. Each of those passes
   re-applies the `Cluster` and the `Topic`. A settle step that only watched
   `ManagedApp`s was blind to the writer most likely to be mid-flight.

3. **A negative assertion needs quiescence in a way a positive one does not.**
   This is the general principle. "The Deployment comes back" is satisfied by any
   reconcile at any time — extra passes only help. "The `ServiceMonitor` is still
   gone" is falsified by exactly one. Positive assertions are monotone in
   reconcile count; negative ones are not. Any suite that asserts an absence
   against a level-triggered system needs a quiescence primitive, and almost none
   have one.

The run-to-run difference follows from that. The scenario's correctness depended
on the *accidental* delay contributed by the waits before it — on a cold cluster,
pulling `pause:3.10` takes long enough that the reconcile chain has drained by
the time `waitAppReady` returns. Warm the image cache and that accidental settle
disappears, the deletes land while the chain is still running, and six leaves go
red. A test that passes because the machine was slow is a test that will fail in
CI or fail in a year; either way it is not testing what it claims.

**The fix** is a primitive rather than a longer sleep:

```go
waitQuiescent(t, ns, appName, &platformv1alpha1.ManagedApp{}, quiescenceTimeout)
waitQuiescent(t, ns, stackName+"--api", &platformv1alpha1.ManagedApp{}, quiescenceTimeout)
waitQuiescent(t, ns, stackName, &platformv1alpha1.PaymentStack{}, quiescenceTimeout)
```

All three parents whose reconciles re-apply the six objects: the standalone
`ManagedApp`, the stack's own child `ManagedApp` (whose writes wake the stack),
and the `PaymentStack`. The mechanism is `metadata.resourceVersion` unchanged
across three consecutive 500ms polls — §3.3 takes the implementation apart.

Two things to notice about the fix as an engineering artifact. **It is cheap**:
measured at 0.01–0.02s per parent against a 60s ceiling, because by the time it
runs, the system genuinely is quiet and the three confirming polls are all it
does. The expensive-looking primitive costs nothing in the case it is designed
for, and only costs time when it is actually doing work. And **it is a wait, not
a sleep**: the one bare `time.Sleep` in the suite is `quietWindow`, and it is the
only honest form there — a negative claim has no event to poll for, so you leave
the cluster alone for long enough that a reconcile would have happened by now,
then look once.

**A related fact, corrected during implementation.** The suite provokes a
reconcile by writing an annotation onto the parent. The design document said this
works "because the write bumps the object". It does work, but not for that
reason:

```go
// touchAnnotation is what a scenario writes onto a parent to provoke a reconcile.
// ... Note what this does *not* do: for a custom resource with a status
// subresource the API server increments metadata.generation only when something
// outside metadata changes, so an annotation write leaves the generation exactly
// where it was. It still wakes the controller, because SetupWithManager registers
// For() with no predicate and every update event on the parent is enqueued
const touchAnnotation = "chaos.bosun.dev/touched-at"
```

`metadata.generation` does **not** move on a metadata-only write to a CR with a
status subresource. The touch works purely because `For()` has no
`GenerationChangedPredicate`. That is the *same fact* as the flake's root cause,
seen from the other side: the missing predicate is what makes the trigger
available to the test **and** what makes `Ready` not mean `settled`. Both places
in the code now say so, which is the right outcome — a fact that explains two
behaviours should be written down at both.

The consequence for future work is sharp: adding
`builder.WithPredicates(predicate.GenerationChangedPredicate{})` to `For()` — a
change many operators make for good reasons — would silently break the *second*
half of S6, because the annotation touch would stop waking the controller. The
suite would fail loudly, which is what you want, but the reason would not be
obvious from the failure message alone.

### 2.6 What this suite does not claim

Written down because a conformance suite whose limits are undocumented is a
conformance suite that will be over-trusted.

- **S7's interrupt point is non-deterministic.** The delete and the `SIGKILL` are
  two statements in a test process; the reconcile is in another process. The kill
  may land before the watch event is delivered, mid-apply, or after the apply has
  finished, and nothing here can tell which. What S7 proves is the *union*: a
  manager killed anywhere in that window comes back and converges. It does not
  prove "a half-finished apply is completed after a crash". Making it
  deterministic needs a fault-injection hook in production code, which the design
  review priced and declined.
- **The teardown window is better covered, not fully covered.** §3.5.
- **The test binary itself is not race-instrumented.** `hack/chaos-e2e.sh` runs
  `go test -tags chaos -timeout 20m` with no `-race`; `-race` is on the *manager*
  binary. So the harness's own concurrency (one reaper goroutine per manager
  process) is correct by reasoning rather than by detection. §3.4 gives the
  reasoning; it is short because the design keeps the shared surface at exactly
  one channel.
- **Nothing here proves telemetry flowed.** No Prometheus, no Grafana, no
  OpenTelemetry Operator, no CNPG, no Redpanda. Every assertion about those six
  kinds is a claim about *what bosun wrote*, which is the same bar M6 set.

---

## 3. Go deep-dive

### 3.1 Seven `_test.go` files behind one tag, and a binary that proves its own build flags

Every file in `internal/chaos/` starts identically:

```go
//go:build chaos

// The conformance suite (PRD F11): the operator's lifecycle driven against a
// real kind cluster, ...
package chaos
```

Three mechanics in four lines.

**The constraint syntax.** `//go:build` is the Go 1.17+ form (the old `// +build`
line is gone from modern code). It must appear before the package clause and be
followed by a **blank line** — without the blank line the toolchain would treat it
as the package's doc comment and, worse, `gofmt` would not recognise it as a
constraint. The expression is ordinary boolean syntax: `chaos`, `chaos && linux`,
`!chaos`. It is evaluated by the *build system*, not the compiler, and a file
whose constraint is false is not parsed, not type-checked, and not in the binary.

**The double exclusion.** Every file is *both* `_test.go` *and* tagged. That is
not redundant, it is two different exclusions: the `_test.go` suffix keeps the
files out of `go build ./...`'s object files, and the tag keeps them out of
`go test ./...`. The combination means `internal/chaos` has **no non-test file at
all**, so there is nothing importable — the package exists only as a test binary.
With the tag absent, the directory contains zero buildable Go files, and the go
command's `...` patterns skip such a directory rather than erroring on it. Name
it explicitly (`go test ./internal/chaos/`) with no tag and you get the honest
message instead: `build constraints exclude all Go files`.

**The binary that proves its own build flags.** The suite refuses to run against
a manager that was not race-built — and it does not trust the filename:

```go
info, err := buildinfo.ReadFile(managerBinaryPath)
if err != nil {
	return fmt.Errorf("read the build settings of %s (run `make chaos-e2e`, which builds it): %w",
		managerBinaryPath, err)
}
if !builtWithRace(info) {
	return fmt.Errorf("%s was not built with -race, so this run would audit a binary that "+
		"cannot detect a race (...)", managerBinaryPath)
}
```

```go
func builtWithRace(info *debug.BuildInfo) bool {
	for _, setting := range info.Settings {
		if setting.Key == "-race" {
			return setting.Value == "true"
		}
	}
	return false
}
```

Two packages that look alike and are not: `runtime/debug.ReadBuildInfo()` reads
the build info of **the running binary**; `debug/buildinfo.ReadFile(path)` reads
it out of **another binary on disk**. This needs the second, because the thing
being interrogated is the child it is about to exec. The Go toolchain stamps
build settings into every binary — `-race`, `-tags`, `-ldflags`, `CGO_ENABLED`,
the VCS revision — which is the same table `go version -m ./bin/manager-race`
prints.

The comment on `builtWithRace` carries the subtle part: *a build without the flag
records nothing at all under that key, so an absent setting is "no", not
"unknown"*. That single sentence is the difference between a function that
returns `bool` and one that would have needed to return `(bool, error)`. It is
worth forming the habit of asking that question of every "absent" case you read.

Why bother at all? Because `hack/chaos-e2e.sh` rebuilds the binary every run, but
a hand-run `go test -tags chaos` against whatever is on disk is a sanctioned
path. On it, a stale `bin/manager-race` from an older commit — or a copy of
`make build`'s ordinary `bin/manager` renamed — satisfies `os.Stat` and then
produces a *green race audit of a binary with no detector in it*. That is a false
green in the exact dimension the suite exists to measure, and the build settings
are the one statement of it that cannot be wrong.

### 3.2 `waitFor`: a poll, a three-valued condition, and a liveness check nobody has to remember

```go
func waitFor(t *testing.T, timeout time.Duration, what string, cond func(context.Context) (bool, error)) {
	t.Helper()

	err := wait.PollUntilContextTimeout(t.Context(), pollInterval, timeout, true,
		func(ctx context.Context) (bool, error) {
			if err := managerHealth(); err != nil {
				return false, err
			}
			return cond(ctx)
		})

	switch {
	case err == nil:
		return
	case wait.Interrupted(err):
		t.Fatalf("timed out after %s waiting for %s", timeout, what)
	default:
		t.Fatalf("waiting for %s: %v", what, err)
	}
}
```

**`t.Helper()`.** Marks the function as a helper so that `t.Fatalf`'s reported
file:line is the *caller's*, not this file's. Without it, every failure in the
suite would point at `harness_test.go:221` and you would have to read the message
to find out which scenario failed. Every helper in this package calls it; that is
not decoration, it is what makes a 14-scenario suite navigable.

**`t.Context()`.** Go 1.24 added `T.Context()`, documented as *"a context that is
canceled just before Cleanup-registered functions are called."* Two consequences,
both exploited here. Inside a test it is the right context: if the test ends, the
poll unwinds. Inside a `t.Cleanup` it is **already cancelled**, which is why
`newScenarioNamespace`'s cleanup is explicit about not using it:

```go
t.Cleanup(func() {
	// ... Deliberately not t.Context(), which is already cancelled by the time cleanups run.
	if err := k8sClient.Delete(context.Background(), ns); err != nil && !apierrors.IsNotFound(err) {
		t.Logf("delete namespace %s: %v", name, err)
	}
})
```

A newcomer reaching for `t.Context()` there gets `context canceled` on every
cleanup and no namespace deleted — and because the failure is logged rather than
fatal, the symptom is a *later* scenario seeing a neighbour's objects.

**`wait.PollUntilContextTimeout(ctx, interval, timeout, immediate, cond)`.** The
apimachinery poll loop. `immediate=true` means the condition is invoked once
before the first sleep, which matters when the thing you are waiting for is
usually already true. The condition runs **synchronously on the calling
goroutine** — read `loopConditionUntilContext` and you will see `condition(ctx)`
called inline — which is what makes `t.Fatalf` from *inside* a condition legal.
That is not a small point: `t.Fatalf` calls `runtime.Goexit()`, and calling it
from a goroutine other than the test's is a documented bug (the test would not be
marked failed and the goroutine would leak). `stackOffender` calls `t.Fatalf`
from inside a poll condition, and it is safe only because of that synchronous
invocation.

**The three-valued condition.** `func(ctx) (bool, error)` is the shape, and the
discipline the doc comment states is what makes the suite debuggable:

> `cond` returning an error stops the poll immediately: an error is a fact about
> the cluster that will not change by asking again. A condition that is merely
> not true yet — an object that does not exist, a status not written — returns
> `(false, nil)`.

The two failure messages in the `switch` are the payoff. `wait.Interrupted(err)`
→ "timed out after 30s waiting for X" (you were asking the right question and the
answer never came). Anything else → "waiting for X: <error>" (the question itself
was broken). A suite that folded both into one message would make every real bug
look like a slow cluster.

`wait.Interrupted` rather than `err == wait.ErrWaitTimeout` is required, not
stylistic. The apimachinery docs say so explicitly, and the implementation is
why:

```go
func Interrupted(err error) bool {
	switch {
	case errors.Is(err, errWaitTimeout),
		errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded):
		return true
	default:
		return false
	}
}
```

A poll whose *parent* context is cancelled returns `context.Canceled`, which is
not `ErrWaitTimeout` and never was. Note also the `errors.Is` calls: this is the
`%w`-wrapping machinery from Lesson 0004 doing exactly its job — the poll wraps,
and `Interrupted` unwraps.

**And the liveness check, folded in.** This is the design decision inside the
helper. The manager's health could have been an assertion each scenario calls;
instead it is inside the one thing every scenario already does. The doc comment
states the reasoning better than a summary would:

> The liveness check is folded in here rather than offered as an assertion a
> scenario calls, because every scenario already waits and none of them would
> have to remember this one.

That is a general principle for test infrastructure: **make the cross-cutting
check a property of the primitive, not a call site somebody can forget.** The
concrete payoff is attribution. Under `GORACE=halt_on_error=1` the detector
aborts the manager on the first race; the next poll — at most 500ms later — sees
the process gone and fails *this* scenario with the manager's log tail quoted.
Without it, the same race surfaces as a timeout in whichever scenario happened to
be running when someone finally noticed.

One honest wrinkle: because `wait.Interrupted` also matches `context.Canceled`, a
poll unwound by the test ending reports "timed out after …", which is slightly
misleading. It is harmless here (the test is failing for another reason anyway)
but it is the sort of thing worth knowing before you copy this helper somewhere
it matters.

### 3.3 `waitQuiescent`: a stateful closure, and an interface used as both a type tag and a buffer

The fix from §2.5, in full:

```go
func waitQuiescent(t *testing.T, ns, name string, obj client.Object, timeout time.Duration) {
	t.Helper()

	var last string
	stable := 0

	waitFor(t, timeout, fmt.Sprintf("%T %s/%s to stop being written to", obj, ns, name),
		func(ctx context.Context) (bool, error) {
			if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj); err != nil {
				return false, err
			}

			if rv := obj.GetResourceVersion(); rv != last {
				last, stable = rv, 0
				return false, nil
			}
			stable++
			return stable >= quiescentPolls, nil
		})
}
```

**A closure with state, and why that is idiomatic here.** `last` and `stable` are
declared in `waitQuiescent` and *captured by the poll callback*. Go closures
capture **variables, not values** — the callback and the enclosing function refer
to the same storage — so the counter survives across the poll's repeated
invocations without any struct, receiver, or package-level variable. This is the
same mechanism as JavaScript closures and unlike C++'s `[=]` capture-by-copy.

The alternatives a newcomer might reach for are both worse. A package-level
counter would be shared state across scenarios (and this suite runs them
sequentially only by convention). A little `type quiescenceTracker struct` with a
method would be four times the code to hold two words of state that live for
exactly the duration of one call. The rule of thumb: *if the state's lifetime is
exactly the enclosing call's, a closure is the right container.*

(The Go 1.22 loop-variable change is worth recalling here even though this
snippet does not need it: before 1.22, `for _, c := range cases { go func(){ use(c) }() }`
captured one shared `c`. Since 1.22 each iteration gets its own. The scenarios in
`unwatched_kinds_test.go` close over `c` inside `t.Run` bodies and are correct on
modern Go without the `c := c` dance older code is full of.)

**`obj client.Object` — accept an interface, and use it twice.** `client.Object`
is `metav1.Object` + `runtime.Object`: everything with object metadata and a
`DeepCopyObject`. The parameter does two jobs:

1. **Type tag.** controller-runtime's typed client routes a `Get` by looking the
   Go type up in the scheme via reflection. `&platformv1alpha1.ManagedApp{}` is an
   empty struct whose *type* is the entire routing information — the caller is
   passing a type, and Go's way of passing a type to a non-generic function is to
   pass a zero value of it.
2. **Read buffer.** The same pointer is filled in by every `Get`. The caller's
   object is mutated on each poll, which is fine because the caller does not use
   it afterwards, and it avoids allocating per poll.

`obj.GetResourceVersion()` is promoted from `metav1.ObjectMeta`, which every
generated API type embeds — that is why `client.Object` can require the getter
without any type in this repo implementing it by hand.

`%T` in the message prints the **dynamic** type of the interface value:
`*v1alpha1.ManagedApp`, not `client.Object`. That is the whole reason the message
is legible without a `kind string` parameter.

**Why `resourceVersion` is the right observable.** A `resourceVersion` is an
opaque, server-assigned string that changes on any write **that actually modifies
the stored object**. The second half matters: the API server collapses a write
whose result is byte-identical to what is stored, so a no-op `Update` does *not*
bump it. Combine that with the two facts from §2.5 — every landing write wakes
the controller's own `For()` watch, and the controller only writes when something
changed — and `resourceVersion` holding still is precisely the observable form of
"nobody has anything left to do".

This is exactly HTTP's `ETag` and `If-Match`, and Kubernetes uses it that way too
(`Update` with a stale `resourceVersion` → 409 Conflict). The difference is that
here it is being read as a *liveness* signal rather than a concurrency token.

**Why three polls, and the bit the doc comment leaves implicit.** One poll would
be satisfied by the gap between two writes of a chain still in progress. Three
means `pollInterval*3` = 1.5 seconds of a cluster nobody is writing to, against
controllers that react to their own previous write in milliseconds.

The implicit step is worth making explicit, because it is the actual correctness
argument. What the scenario needs is "**no reconcile pass is in flight**". What
`waitQuiescent` observes is "**no write reached the parent**". Those are not the
same claim: a pass that computes no status change writes nothing to the parent
and still re-applies all six unwatched objects. The bridge is timing, and it is
sound: a non-writing pass is triggered by the previous write and runs within
milliseconds of it, so it lands far inside the 1.5-second stability window. The
chain provably has a *last writing pass*, at most one non-writing pass follows
it, and the window is three orders of magnitude longer than the gap between them.

That is a probabilistic argument dressed in engineering clothes, and it should be
recognised as such — but it is a very different kind of probabilistic from "sleep
5 seconds and hope", because the margin is quantified and the mechanism that
bounds it is named. If the operator ever gains a periodic resync, `waitQuiescent`
stops terminating at all and the failure is loud and immediate, which is the
right way for this assumption to break.

**And the error handling.** Any read error stops the poll:

> Any read error stops the poll rather than counting as "not yet": every caller
> has already waited for this object to exist, so a `NotFound` here is a fact
> about the scenario and not a state it is passing through.

Compare `unwatchedObjectExists`, five files away, where `NotFound` is *the answer
"no"* rather than an error — because both halves of S6 ask the same question and
differ only in the answer they want:

```go
func unwatchedObjectExists(ctx context.Context, k unwatchedKind, ns, parent string) (bool, error) {
	obj := unwatchedObject(k, ns, parent)
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}
```

The `default` branch is doing real work: a kind the cluster does not serve — a
vendored CRD not applied, say — would otherwise read as a permanent, silent "no"
and turn all six absence assertions green against a cluster where bosun could
never have written anything in the first place. That is the single most dangerous
false green available in this scenario, and it is closed by one `switch` arm.

### 3.4 The manager as an operating-system process: zombies, a one-shot broadcast, and a captured local

Every other tier in this repository owns the reconciler as a *Go value*: unit
tests call the pure halves, envtest constructs a reconciler and invokes
`Reconcile` by hand. Neither can be killed. This suite's subject is a real
process, and Go's process model has some sharp edges that this code navigates
deliberately.

```go
type managerProcess struct {
	bin     string
	logPath string
	cmd     *exec.Cmd

	logPaths []string

	// exited is closed once the process has been reaped. It exists because a
	// dead child that nobody has waited for is a zombie, and a zombie accepts
	// signal 0 exactly like a live process — so the kill -0 liveness check
	// would report "alive" precisely when the manager has just crashed, which is
	// the one case it exists to catch. A goroutine per process calls Wait and
	// closes this instead.
	exited chan struct{}
}
```

**The zombie.** This is POSIX, not Go, but Go does not hide it. When a child
exits, its entry stays in the process table until the parent calls `wait(2)` —
that entry *is* the zombie. A zombie has a live PID, so `kill(pid, 0)` succeeds,
so the naive liveness check (`m.cmd.Process.Signal(syscall.Signal(0))`) reports
**alive** for a process that has just crashed. For a suite whose entire premise is
that the race detector will abort the manager, that is the check failing in the
exact case it exists for.

`cmd.Wait()` is Go's reaping call. So the design is a goroutine per process whose
only job is to call it:

```go
	if err := cmd.Start(); err != nil {
		log.Close()
		t.Fatalf("start the manager (%s): %v", m.bin, err)
	}

	m.cmd = cmd
	m.exited = make(chan struct{})
	exited := m.exited
	go func() {
		// The error is the process's own exit status, which every reader of it
		// here gets from cmd.ProcessState instead; what this goroutine is for is
		// reaping the child so the liveness check can tell dead from alive.
		_ = cmd.Wait()
		log.Close()
		close(exited)
	}()
```

**`exited := m.exited` before the goroutine — read that line twice.** The
goroutine closes the *local* `exited`, not `m.exited`. This is not style. `m` is a
pointer, and `restart` reassigns `m.exited = make(chan struct{})` for the next
process. If the goroutine wrote `close(m.exited)`, then a reaper for the *first*
manager that happened to run after a restart would close the *second* manager's
channel — reporting the new, healthy process as dead — and would additionally be
an unsynchronised read of a field the test goroutine writes, i.e. a genuine data
race. Capturing the channel into a local pins each goroutine to the channel it is
responsible for. The same reasoning applies to `cmd`, which `kill` sets to `nil`.

This is the single most important thing to internalise about Go closures over
struct fields: **closing over `m` captures the pointer, so every field access
happens at call time, not at capture time.** In a language with capture-by-value
for the whole receiver (or with immutable bindings) the bug would not exist.

**`chan struct{}` closed as a one-shot broadcast.** `struct{}` is a zero-width
type — a `chan struct{}` carries no data, only the fact of an event. Closing a
channel makes *every* receive on it return immediately, forever, to any number of
receivers. That is the idiomatic Go "this has happened" broadcast: a
`CountDownLatch(1)` in Java, an already-resolved `Promise<void>` in TypeScript, a
set `asyncio.Event` in Python. The analogy breaks in one place worth remembering:
**closing a channel twice panics**, where setting an `Event` twice is a no-op.
`kill`'s early return (`if m.cmd == nil || m.cmd.Process == nil { return }`) plus
`m.cmd = nil` after each kill is what makes "killing twice is harmless" true.

**Reading it without blocking:**

```go
func managerHealth() error {
	m := runningManager
	if m == nil {
		return nil
	}

	select {
	case <-m.exited:
		return fmt.Errorf("the manager exited (%s); last %d lines of %s:\n%s",
			m.cmd.ProcessState, managerLogTailLines, m.logPath, logTail(m.logPath))
	default:
		return nil
	}
}
```

A `select` with a `default` is Go's non-blocking channel operation. If `exited` is
closed, the first case is ready and fires; otherwise `default` runs immediately.
This is the whole liveness check — no signals, no `/proc`, no PID reuse hazard.

**And the memory-model bit.** `cmd.Wait()` populates `cmd.ProcessState`, then the
goroutine closes `exited`. `managerHealth` reads `m.cmd.ProcessState` only in the
branch where the receive from `exited` succeeded. The Go memory model guarantees
that *a close of a channel happens-before a receive that returns because the
channel is closed*, so the read of `ProcessState` is properly ordered after the
write inside `Wait()`. Remove the channel and read `ProcessState` directly and you
have a textbook data race — and, per §2.6, one the detector would not catch here,
because the *test* binary is not race-built. The correctness of this file rests on
the reasoning, which is why the shared surface is kept to exactly one channel.

**`nil` as a legitimate state.** `runningManager` is a package-level `*managerProcess`,
and `nil` means "no manager is running", which S8 depends on:

> nil means no manager is running, which is a legitimate state — a scenario that
> killed the manager and is waiting to observe that nothing converges while it is
> down must not have that wait fail for the kill it just performed.

Two Go points hide in that. A nil pointer of a concrete type is a perfectly
ordinary value to test with `== nil` (unlike a nil *interface* holding a nil
pointer, which is the classic Go trap and is not what this is). And package-level
mutable state is normally a smell — here it is justified in the comment by the
fact that tests in this package never run in parallel, sharing one cluster's
ports, so it is written and read from a single goroutine. That justification is
load-bearing: add `t.Parallel()` to any scenario in this package and this variable
becomes a race.

**Why `go build` and not `go run`.** From the script:

```bash
# -race is the whole point of building rather than reusing bin/manager, and
# building rather than `go run` is what lets the suite kill the process it
# started: `go run` hands back a wrapper whose compiled child outlives it.
go build -race -o "${MANAGER_BIN}" ./cmd
```

`go run` compiles to a temporary binary and execs it as a *child of the go
command*. Killing the `go run` process leaves the actual program running — it
would keep holding `:8080`/`:8081` and keep reconciling. This bites people
constantly in Makefiles and CI; the fix is always to build first.

### 3.5 `auditManagerRun`: `t.Cleanup` ordering, `Goexit`, and a disclosed limit

```go
t.Cleanup(func() {
	// Deferred so that the process dies on every path out of here, including
	// the one where the audit below fails the test: a leaked child still holds
	// the ports, and the failure would surface as the *next* scenario timing
	// out on readiness rather than as this one's finding.
	defer m.kill(t)

	if t.Failed() {
		dumpManagerLog(t, m)
	}
	auditManagerRun(t, m)
})
```

**The hole this closes.** Liveness is otherwise checked only inside `waitFor`, and
every scenario goes on doing things after its last wait — most of all in its own
cleanups, where the namespace delete sends bosun through a finalizer teardown with
no assertion left to notice anything. A race provoked in *that* window aborts the
manager under `halt_on_error=1`, no wait ever runs again, `t.Failed()` stays
`false`, the next test binds the freed ports, and the run reports **green having
thrown away the one finding this suite exists to produce**. That is a false green
of the worst kind: not a missing assertion, but a discovered defect discarded.

The audit is two claims:

```go
func auditManagerRun(t *testing.T, m *managerProcess) {
	t.Helper()

	if err := managerHealth(); err != nil {
		t.Errorf("the manager was already gone when %s ended: %v", t.Name(), err)
	}

	for _, path := range m.logPaths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read the manager log %s back for the race audit: %v", path, err)
			continue
		}
		if strings.Contains(string(content), raceReportMarker) {
			t.Errorf("the race detector reported a data race in %s; last %d lines:\n%s",
				path, managerLogTailLines, logTail(path))
		}
	}
}
```

Note `m.logPaths` — **every** segment, not just the open one. A restart opens a
new log file, so the log of the process that raced is not necessarily the log of
the process running at cleanup time, and the claim being made ("no `DATA RACE` in
any manager log") is about the whole run.

**`t.Errorf` and not `t.Fatalf`, and the `defer` that makes it safe either way.**
`t.Fatalf` calls `runtime.Goexit()`. Inside a cleanup function that terminates the
cleanup — but `runtime.Goexit` *does* run deferred calls on its way out, which is
exactly why `defer m.kill(t)` is a `defer` and not a trailing statement. What
would **not** survive a `Fatalf` is the remainder of the audit: the second and
third log segments would never be scanned. So the choice of `Errorf` is about
completeness of the finding, and the `defer` is about the process dying
regardless. Two mechanisms, two different failure modes, both present.

**The limit, disclosed rather than hidden.** `t.Cleanup` functions run **LIFO**.
In `TestUnwatchedKinds` and the smoke test, `startManager(t)` runs first and
`newScenarioNamespace(t)` second, so:

```
register:  startManager's cleanup  →  namespace's cleanup
run:       namespace's cleanup     →  startManager's cleanup   (LIFO)
```

The namespace delete therefore runs *before* the audit, which is the ordering you
want — the finalizer teardown happens, and then the audit looks. Except that the
namespace delete is **best-effort and not waited on**:

```go
if err := k8sClient.Delete(context.Background(), ns); err != nil && !apierrors.IsNotFound(err) {
	t.Logf("delete namespace %s: %v", name, err)
}
```

The `Delete` returns as soon as the API server has accepted it. The finalizer
teardown it triggers runs asynchronously in the manager, and the audit may read
the logs while that teardown is still in progress. So the audit **races** the
teardown rather than strictly following it.

That is worth stating plainly: `auditManagerRun` is a strict improvement over the
status quo — it converts "the manager died after the last wait" from a silent
green into a failure, and it scans every segment for a marker nothing else looked
for — but it is **not** a proof that the teardown window is fully covered. A race
provoked in the last few hundred milliseconds of a finalizer teardown can still
be missed. Closing that properly would mean waiting for the namespace to actually
disappear (`kubectl wait --for=delete`-shaped, seconds per scenario) or moving the
audit to `TestMain` after `m.Run()`. Neither was in scope; the honest record is
that the window is narrowed, not eliminated.

---

## 4. What would break

### 4.1 Failure modes this design handles

- **A stale manager from a previous run.** Both the script and the suite check
  `127.0.0.1:8080`/`:8081` before starting anything — with a bare TCP connect, not
  an HTTP request, because the metrics endpoint answers an unauthenticated GET
  with 401 and `curl --fail` would call a very-much-taken port free. A leftover
  manager would answer the readiness poll while reconciling somebody else's
  cluster.
- **A non-race binary silently audited.** `buildinfo.ReadFile` + `-race=true`,
  §3.1.
- **A missing cluster, missing CRDs, missing binary, missing kubeconfig.** All
  four are errors with a named fix, never skips. The list-one-`ManagedApp`
  precondition covers the two failure modes that look alike: an unreachable API
  server and a reachable one with no CRDs.
- **A race that halts the manager mid-scenario.** Attributed to that scenario
  within one poll interval, with the log tail quoted.
- **A race that halts the manager after the last wait.** Caught at cleanup by
  `auditManagerRun` (with the caveat in §3.5).
- **A killed manager's ports not yet reclaimed.** `kill` waits for both addresses
  to come free before returning, so the next `launch` cannot fail to bind — that
  failure would otherwise surface as a readiness timeout in an unrelated
  scenario.
- **A `go test` killed outright, orphaning the manager.** The script's `EXIT`
  trap `pkill -f bin/manager-race`s it. Matching on the binary path is safe in a
  way `pgrep go` never is.
- **A delete that did not land in S8.** Read once with the manager down: if the
  Deployment is present and not terminating, every assertion below would have
  passed against an object that was never removed. Explicit, and fatal.
- **A name recreated over a terminating object.** Every recreation assertion
  checks `UID != original` and, for the CRs, `DeletionTimestamp.IsZero()`. A name
  is not an object.
- **A recreated child that is secretly an orphan.** S5 checks the controller
  owner reference's kind, name, `apiVersion` **and UID** — a stale UID resolves to
  nothing, so the child, its apps, its `Cluster` and its PVC would survive their
  parent's deletion forever.

### 4.2 What it does not prove

Beyond §2.6: the six unwatched kinds are proven *creatable and restorable*, not
*correct* — no operator consumes them here. The `PaymentStack` is never proven
`Ready`, by construction. And the timing figures in the README (1–2s for watched
children, 1–2s for child CRs) are measurements from one accepting run on one
developer host, not budgets; the budgets are the constants, and they are several
times the measurements on purpose.

### 4.3 Bugs a Go newcomer would plausibly have written here

1. **`t.Fatalf` from the reaper goroutine.** The one goroutine in this package
   deliberately touches no `*testing.T`. `Fatalf` from a non-test goroutine calls
   `runtime.Goexit()` on the *wrong* goroutine: the test is not marked failed, the
   goroutine vanishes, and the failure is invisible. `t.Errorf` from a goroutine is
   safe (it is mutex-protected); `Fatalf`/`FailNow` are not.
2. **`syscall.Signal(0)` as the liveness check.** The zombie problem, §3.4 — it
   reports "alive" in exactly the case it exists to detect.
3. **`close(m.exited)` instead of `close(exited)`.** A restart makes the reaper
   close the wrong channel, and it is a data race besides.
4. **`cmd.Run()` instead of `Start()` + a reaper.** `Run` blocks until the process
   exits, so `launch` would never return.
5. **`go run ./cmd` instead of building.** Killing the wrapper leaves the manager
   alive and holding the ports.
6. **`t.Context()` inside a `t.Cleanup`.** Already cancelled; every cleanup fails
   with `context canceled`.
7. **`time.Sleep` instead of a poll.** The suite has exactly one sleep and it is
   the one place where a sleep is the *honest* primitive (a negative claim has no
   event to poll for). Everywhere else a sleep would be either flaky or slow, and
   usually both on different machines.
8. **`err == wait.ErrWaitTimeout`.** Misses `context.Canceled` and
   `context.DeadlineExceeded`, and the poll may wrap.
9. **`append(unwatchedKinds, topicEntry)`.** See §6 — the code writes
   `append(append([]unwatchedKind{}, unwatchedKinds...), …)` for a reason.
10. **Asserting the value without asserting the ownership in S3.** The whole point
    of server-side apply is *who owns the field*; a corrected value with the field
    still credited to the foreign manager is a bug that reproduces on the next
    foreign write.
11. **`entry.FieldsV1.Raw` instead of `GetRawBytes()`.** Direct field access is
    deprecated: the representation behind it is a build-tagged choice inside
    apimachinery and is no longer guaranteed to be that field.
12. **Adding `t.Parallel()` to the scenarios.** They share one cluster, two fixed
    ports and one package-level `runningManager`. Parallelism here is not a speedup,
    it is four distinct races.

---

## 5. Compared to what you know

**Build tags vs. test tags/markers/profiles.** JUnit's `@Tag`, pytest's markers
and Maven profiles all filter at *selection* time: the class is still compiled,
still imported, still on the classpath. A Go build tag filters at *compilation*
time — the file does not exist for the toolchain, so it cannot be run by any
means, and equally it cannot be type-checked, refactored by your IDE, or seen by
`go vet`. That is a strictly bigger hammer than `@Tag`, and it is the reason
ADR-0060 has to record the editor cost as a consequence rather than a footnote.
The closest mainstream analogue is a C `#ifdef` or a TypeScript file excluded by
`tsconfig`'s `exclude` — and in both of those, as here, the excluded code rots
silently.

**`chan struct{}` closed as a broadcast vs. `CountDownLatch(1)`.** Receiving from
a closed channel is awaiting an already-resolved promise: it returns immediately,
to everyone, forever. Where the analogy breaks: closing twice **panics**, and a
`nil` channel blocks forever rather than erroring — two failure modes a
`CountDownLatch` or a JS `Promise` simply does not have.

**`select { case <-ch: default: }` vs. `Future.isDone()`.** Same intent,
different shape. Go has no "is this channel ready" predicate; the non-blocking
select *is* the predicate, and it composes with N channels where `isDone()` does
not.

**`t.Cleanup` vs. `@AfterEach` / pytest fixture finalizers / Jest `afterEach`.**
Closest to pytest: registration-order LIFO, dynamically registered from inside the
test, and nested (a subtest's cleanups run when the subtest ends). Unlike
`@AfterEach`, which is declared statically on the class and cannot be conditional
on what the test actually created. The LIFO ordering is exactly what §3.5's
disclosed limit turns on, and it is the same reasoning as Python's
`contextlib.ExitStack`.

**`exec.Cmd` vs. `ProcessBuilder` / `subprocess.Popen` / `child_process.spawn`.**
`Start` ≈ `Popen(...)`, `Wait` ≈ `Popen.wait()`, `Run` ≈ `subprocess.run()`. The
zombie hazard is identical in Python (which is why `Popen.__del__` warns about
un-reaped children) and hidden in Java (the JVM reaps for you with an internal
process-reaper thread). Go makes it your problem, which is why the goroutine-per-
process pattern is the idiom.

**The race detector vs. what you have elsewhere.** It is ThreadSanitizer, and it
is **dynamic**: it reports only races on code paths actually executed, with
actual interleavings actually observed. That is precisely why it is worth pairing
with an e2e workload rather than with unit tests — the manager under a real
cluster's watch traffic exercises interleavings no unit test creates. Java has no
equivalent in the standard toolchain; the nearest cultural analogue is running
with assertions plus a stress test, which finds far less.

**`resourceVersion` vs. `ETag`/`If-Match`.** Mechanically identical for
concurrency control (`Update` with a stale value → 409, same as a failed
`If-Match` → 412). What is *not* mainstream is using it as a **quiescence
signal**, which is what `waitQuiescent` does. The nearest analogue is polling a
database row's `updated_at`/`xmin` to decide that a background job has finished.
Where it breaks down: `resourceVersion` is opaque and not ordered across
different resources, so you cannot compare two objects' versions or do arithmetic
on them — only equality against the same object's earlier read is meaningful.

**"Assert the transition, not the state" vs. what you already do.** This is the
same instinct as asserting on emitted events rather than on final state in an
event-sourced system, or asserting that a circuit breaker *opened* rather than
that it *is open*. §2.4 is that instinct applied to a Kubernetes status condition
whose boolean is pinned by the environment.

---

## 6. Gotchas & idioms

- **`//go:build` needs a blank line before `package`.** Without it the constraint
  is parsed as the package doc comment and the file is built unconditionally —
  silently.
- **A directory with no buildable files is skipped by `...`, not reported.**
  `go test ./...` says nothing about `internal/chaos` without the tag. Name the
  package explicitly to get `build constraints exclude all Go files`.
- **An absent build setting is "no", not "unknown".** `go build` records `-race`
  only when the flag was given, which is what makes `builtWithRace` returnable as
  a plain `bool`.
- **`debug/buildinfo` reads *another* binary; `runtime/debug` reads *this* one.**
  Easy to grab the wrong one from autocomplete.
- **`t.Context()` is cancelled just before cleanups run** (Go 1.24+). In a cleanup
  you want `context.Background()`.
- **`t.Helper()` changes the reported file:line, nothing else.** Forgetting it in a
  wait helper makes every failure in the suite point at the same line.
- **Closures capture variables, and a captured `*T` gives you field access at call
  time.** `exited := m.exited` before `go func(){ … }()` is the fix, and it looks
  like noise until you have been bitten.
- **Closing a channel twice panics.** Guard with a nil-out (`m.cmd = nil`) or a
  `sync.Once`.
- **`append` to a package-level slice can alias its backing array.** The suite
  writes:
  ```go
  cases := append(append([]unwatchedKind{}, unwatchedKinds...), unwatchedKind{ /* Topic */ })
  ```
  The inner `append` copies into a fresh array first. `append(unwatchedKinds, …)`
  happens to be safe *today* because that literal has `len == cap`, but the moment
  someone adds an element in a way that leaves spare capacity, the scenario would
  scribble into shared package state. Copy first; it is one allocation and it
  removes a whole class of bug.
- **`if len(cases) != 6` inside the test is not paranoia.** It is what turns "the
  table grew and nobody updated the scenario" into a named failure instead of a
  quietly weaker test.
- **Subtracting elapsed time from a budget can go negative** —
  `restorationTimeout-time.Since(touched)`. `context.WithTimeout` with a negative
  duration yields an already-expired context, so the wait fails immediately. That
  is the *intended* outcome: the shared budget is the claim.
- **`%T` prints the dynamic type of an interface value.** Free, legible messages
  from a `client.Object` parameter with no extra `kind string`.
- **`bodyclose` cannot see through a branch.** Hence
  `//nolint:bodyclose // closed below` on the `http.Get` whose body is closed
  inside `if err == nil`. Suppressions should always carry the reason, as this one
  does.
- **`t.Fatalf` from inside a poll condition is safe here only because the
  condition runs on the calling goroutine.** Check that property before copying the
  pattern to a poll helper that spawns.
- **A nil `*T` is not a nil interface.** `runningManager == nil` is a plain
  pointer comparison and behaves as expected; the classic trap only appears when a
  nil pointer is *stored in* an interface.

---

## 7. Check yourself

1. Delete the three `waitQuiescent` calls from `TestUnwatchedKinds`, leaving the
   two `waitAppReady`s and the `waitForStackOffender`. Which subtests fail, and
   on which machine? Then answer the harder half: name the *two* distinct writers
   whose in-flight passes could restore the six objects, and say for each one how
   many reconcile passes behind the `waitAppReady` it is and why.

2. Add `builder.WithPredicates(predicate.GenerationChangedPredicate{})` to
   `For(&platformv1alpha1.ManagedApp{})` in `SetupWithManager`. Predict, before
   running anything: which chaos scenarios fail, which pass, and which envtest
   tests in `internal/controller` notice. Then explain why the answer for
   `touchParent` is what it is, in terms of when the API server increments
   `metadata.generation`.

3. Replace the `exited chan struct{}` and its reaper goroutine with
   `func (m *managerProcess) alive() bool { return m.cmd.Process.Signal(syscall.Signal(0)) == nil }`.
   The suite still passes on a clean run. Describe the exact sequence of events,
   starting from a data race inside the manager, that ends with the run reporting
   green — and say which of `waitFor` or `auditManagerRun` would have caught it if
   the other had not.

4. Change `auditManagerRun`'s three `t.Errorf` calls to `t.Fatalf`. Given that
   `startManager`'s cleanup body is `defer m.kill(t)` followed by the audit: does
   the manager still get killed? Does the second log segment still get scanned?
   Does the *namespace* still get deleted? Answer each in terms of what
   `runtime.Goexit` does and does not run, and in terms of `t.Cleanup`'s ordering.

5. `waitQuiescent` observes writes *to the parent*, but the property the scenario
   needs is *no reconcile pass in flight*. Construct a concrete interleaving in
   which the observed property holds and the needed one does not, and then say
   what in this operator's design bounds the gap between them. Finally: what
   single change to `internal/controller` would make `waitQuiescent` never return,
   and how would that failure present?

<details>
<summary>Answers</summary>

**1.** The six leaves of `StayDeletedWithNoReconcileOfTheParent` fail; the
`AreRestoredWhenTheParentIsReconciled` half still passes (extra reconciles only
help a positive assertion). *Which machine* is the point: on a cold cluster the
image pull inside `waitAppReady` supplies an accidental settle and the run may go
green, so the test is machine- and cache-dependent — which is how the original
flake presented (green first run, red on an immediate second run against a warm
cluster). The two writers: (i) the `ManagedApp` controller itself, exactly one
pass behind, because `For()` has no predicate and the `Ready=True` status write
`waitAppReady` observed is itself an update event that enqueues another pass; and
(ii) the `PaymentStack` controller, at least two passes behind, because it sees
the child app through `Owns(&ManagedApp{})` — the child's status write enqueues a
stack reconcile, which writes the stack's own status, which its own predicate-less
`For()` watch turns into a further stack reconcile. Every one of those passes
re-applies the `Cluster` and the `Topic`.

**2.** `TestUnwatchedKinds`'s restoration half (`AreRestoredWhenTheParentIsReconciled`)
fails, all six leaves, with a timeout: `touchParent` writes only an annotation,
and for a CR with a status subresource the API server increments
`metadata.generation` **only** when something outside `metadata` and `status`
changes — so the generation does not move, the predicate filters the event, and no
reconcile happens. S1–S5, S7 and S8 keep passing: they are driven by `Owns()`
watches on children and by object *creation*, neither of which the predicate on
`For()` touches. The envtest suites also keep passing, because they either call
`Reconcile` by hand or create objects (generation 1 is a change from nothing).
That asymmetry is the lesson: the predicate would be invisible to every existing
tier and visible only to the tier that pokes the parent.

**3.** The manager races; `GORACE=halt_on_error=1` aborts it; the process becomes a
zombie because nobody called `Wait`. `Signal(0)` on a zombie returns `nil`, so
`alive()` reports true. `waitFor`'s folded liveness check therefore never fires;
the scenario's condition may still be satisfied (the cluster state the manager
already wrote is still there) or it times out with a misleading "timed out waiting
for X" instead of "the manager exited". At cleanup, `auditManagerRun` calls
`managerHealth`, which under this change also reports healthy — so the liveness
half of the audit misses it too. **The log scan is what still catches it**, which
is precisely why `auditManagerRun` scans for `DATA RACE` rather than only asking
whether the process is up. If the log scan were also removed, the run reports
green with the finding discarded.

**4.** *Manager killed:* **yes** — `runtime.Goexit` runs deferred functions on its
way out, and `defer m.kill(t)` is registered before the audit runs. *Second log
segment scanned:* **no** — `Goexit` terminates the cleanup function's body, so the
loop stops at the first failing segment. *Namespace deleted:* **yes, and it already
was** — `t.Cleanup` runs LIFO, and `newScenarioNamespace`'s cleanup was registered
after `startManager`'s, so it ran *first*, before this function ever started. Also
worth noticing: `Goexit` in one cleanup does not prevent the *other* registered
cleanups from running, so nothing else is lost. The real cost of `Fatalf` here is
exactly one thing — an incomplete race audit across segments — which is why the
code uses `Errorf`.

**5.** Interleaving: the controller's last *writing* pass updates the status at
`t=0`; the resulting watch event enqueues one more pass; `waitQuiescent`'s three
confirming polls happen at `t=0.5/1.0/1.5s` and see an unchanged
`resourceVersion` because that final pass computes `statusChanged == false` and
writes nothing — yet that pass still executed `ensureOwnedObjects` and re-applied
all six unwatched objects. The observed property held; the needed one did not, for
however long that pass ran. What bounds the gap: the trailing non-writing pass is
triggered by the preceding write and starts within milliseconds of it, while the
stability window is `pollInterval * quiescentPolls` = 1.5s — three orders of
magnitude of margin — and the `statusChanged` guard means the chain provably has a
last writing pass followed by at most one non-writing one. The change that breaks
it: add any periodic resync — `SyncPeriod` on the manager's cache, or a blanket
`RequeueAfter` on a successful reconcile. Then `resourceVersion` may still hold
still (a resync that changes nothing writes nothing), but the *needed* property is
gone forever, and S6's absence assertions become genuinely unprovable rather than
merely hard. If the resync also wrote status, `waitQuiescent` would never see three
stable polls and would fail at `quiescenceTimeout` with "…to stop being written
to", which is a loud and correct way for the assumption to break.

</details>

---

## 8. Further reading

- [Go command: Build constraints](https://pkg.go.dev/cmd/go#hdr-Build_constraints)
  — the normative rules for `//go:build`: placement before the package clause, the
  required blank line, and the expression grammar.
- [`testing`](https://pkg.go.dev/testing) — read `T.Cleanup` (LIFO, nested),
  `T.Context` (cancelled just before cleanups), `T.Helper`, and the paragraph on
  `FailNow`/`Fatal` being goroutine-restricted. Four doc paragraphs that explain
  most of `manager_test.go`.
- [The Go Memory Model](https://go.dev/ref/mem) — the channel section is short and
  contains the guarantee §3.4 leans on: a close happens-before a receive that
  returns because of it.
- [Data Race Detector](https://go.dev/doc/articles/race_detector) — how `-race`
  works, the `GORACE` options including `halt_on_error`, and the explicit statement
  that it finds only races that actually occur at runtime.
- [`os/exec`](https://pkg.go.dev/os/exec) — `Cmd.Start` vs `Cmd.Run` vs `Cmd.Wait`,
  and the note that `Wait` releases the resources associated with the process.
- [Kubernetes API concepts: resource versions](https://kubernetes.io/docs/reference/using-api/api-concepts/#resource-versions)
  — the semantics `waitQuiescent` depends on, including their opacity and the fact
  that they must not be compared across resources.
- [`sigs.k8s.io/controller-runtime/pkg/predicate`](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/predicate)
  — `GenerationChangedPredicate` and its documented caveat about status and
  metadata updates; the exact knob §2.5 and question 2 are about.

---

## Related decisions

The M7a decisions this lesson explains are recorded as
[ADR-0060](../adr/0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md)
(the chaos suite is a Go package behind a `chaos` build tag, not a third bash
script — §2.1 and §2.2, including the tag-vs-env-guard argument and the six
rejected alternatives) and
[ADR-0061](../adr/0061-a-negative-assertion-settles-on-quiescence-not-readiness.md)
(a negative assertion settles on quiescence, not on readiness — §2.5 and §3.3,
the review finding and the `waitQuiescent` primitive it produced).

The standing decisions this milestone tests against:

[ADR-0055](../adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)
(an owned object is pre-read only if the controller already `Owns()` it — amended
in this milestone to name its unwatched consequence, and pinned as conformance by
S6a–f: §2.3) ·
[ADR-0013](../adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)
(the exclusive Service port claim, re-checked field by field on a *recreated*
Service in S2, and the `managedFields` ownership assertion in S3) ·
[ADR-0042](../adr/0042-the-ttl-and-the-adoption-refusal-are-proven-on-a-live-cluster.md)
(the live-cluster tier this suite adds a level above) ·
[ADR-0002](../adr/0002-stdlib-testing-no-ginkgo.md) (stdlib `testing` with
table-driven subtests — the shape S6a–f takes) ·
[ADR-0006](../adr/0006-out-of-cluster-run-target-no-rbac-markers.md) (the manager
runs out-of-cluster on const addresses, which is why both e2e suites are steps of
one CI job rather than two parallel jobs) ·
[ADR-0023](../adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
(vendored CRDs stay out of the kustomize overlay — why `hack/chaos-e2e.sh` applies
five of them by file, and with `--server-side` because CNPG's schema exceeds the
annotation limit a client-side apply would need) ·
[ADR-0024](../adr/0024-flat-app-list-with-deterministic-child-names.md) (the doubled
dash the suite composes every child name with)

The prior art these lessons build on:

[Lesson 0002](0002-m1-level-triggered-reconciliation-and-fabricated-state.md)
(level-triggered reconciliation and the limits of fabricated state — this
milestone is the answer to that lesson's closing complaint, and §2.5's self-wake
chain is its `Owns()` discussion seen from the test side) ·
[Lesson 0007](0007-m4b-proving-an-absence.md) (proving an absence — §2.3's six
positive conformance cases are that lesson's principle applied to a *behaviour*
rather than a file, and §2.5 is why an absence assertion needs a quiescence
primitive that a presence assertion does not) ·
[Lesson 0008](0008-m5a-a-deadline-is-not-a-poll-and-a-name-is-not-a-guarantee.md)
(a deadline is not a poll — the same distinction, here as `quietWindow` being the
one honest sleep in a suite of polls) ·
[Lesson 0010](0010-m6-a-watch-is-a-read-budget.md) (a watch is a read budget —
§2.3 is the operational half of that decision: the six kinds it declined to watch
are the six this suite has to write a different contract for)
