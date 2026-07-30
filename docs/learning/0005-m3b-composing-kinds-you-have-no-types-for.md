# Lesson 0005: Composing kinds you have no types for, and proving a name is unique

- **Milestone:** M3b — a `PaymentStack` CRD and controller that composes child
  `ManagedApp`s, a CloudNativePG `Cluster` and Redpanda `Topic`s in one
  declarative object, with cross-resource status aggregation, orphan reaping and
  two-phase ordered teardown
- **Language:** Go 1.26 (controller-runtime v0.24.1, client-go / k8s.io/api
  v0.36.0, apimachinery v0.36.0). **Zero new `require` lines in `go.mod`** — that
  is a design outcome, not a coincidence, and §2.2 is about it.
- **Reading order:** `api/v1alpha1/paymentstack_types.go` in full (219 lines, and
  the two `Pattern` markers at `:47` and `:132` are half of §2.1's fix) →
  `internal/controller/paymentstack_objects.go` — `childName` (`:97`), then the
  three builders (`:170`, `:226`, `:269`), then `deriveStackConditions` (`:379`)
  → `internal/controller/paymentstack_controller.go` — `Reconcile` (`:75`),
  `tearDownOrdered` (`:241`), `ensureStackChildren` (`:400`),
  `reapOrphanedChildren` (`:506`) → the tests, of which the two that carry the
  most argument are `TestChildNameIsInjectiveOverDistinctStackSuffixPairs`
  (`paymentstack_objects_test.go:116`) and
  `TestTwoStacksWithOverlappingNamesOwnDistinctChildren`
  (`paymentstack_envtest_test.go:470`)

---

## 1. What we built

`ManagedApp` (M1–M3a) is a leaf: one CR, two children, both of them built-in
Kubernetes kinds this repo compiles against. `PaymentStack` is the first
*composite* — one CR that fans out into a variable number of children across
three kinds, two of which bosun has no Go type for at all. A stack declares a
flat list of apps, one required database block and one required messaging block
holding topics; the controller turns that into N `ManagedApp`s, one CloudNativePG
`Cluster` and M Redpanda `Topic`s, aggregates their conditions into the stack's
own `Ready`, reaps the children the spec stopped declaring, and takes the whole
thing apart in a chosen order when the stack is deleted.

Three things about the milestone's shape are worth stating before any code. The
first is that **no CloudNativePG or Redpanda operator runs anywhere in it**. Only
their CRDs do — vendored verbatim under `config/crd/vendor/` and handed to
envtest as a second `CRDDirectoryPaths` entry
(`managedapp_envtest_test.go:137-145`). That gives the acceptance bar a real API
server enforcing two foreign schemas, including their CEL rules, with no operator
to reconcile anything behind them. It also means those two kinds are
**permanently statusless** under this milestone, and every design decision about
status had to be honest about that rather than pretend a `Ready` would eventually
arrive (§2.7).

The second is that the milestone's most important defect was found in review, not
in a test, and the fix did not go where the bug was observed. Two stacks in one
namespace — `payments` declaring an app `eu-api`, and `payments-eu` declaring an
app `api` — both derived the child name `payments-eu-api` under the original
single-dash naming rule. Both stacks are legal DNS-1123 names; both specs pass
every schema rule; the API server never said a word. The second stack's apply
took over the first stack's child, and the failure only became visible when one
stack's teardown deleted the other stack's workload. §2.1 is the whole story,
including why the first proposed fix would have closed a third of it.

The third is the ratio. The milestone ships four new production files
(`paymentstack_types.go`, `paymentstack_objects.go`,
`paymentstack_controller.go`, plus generated deepcopy) and **34 new top-level
test functions** across four test files — 13 pure-function tests, 17 envtest
cases against the stack controller, 3 schema cases in `api/v1alpha1`, and 1 that
tests nothing but the test environment itself (`vendored_crds_envtest_test.go`).
Nine ADRs (0021–0029) were written alongside. §4 is about why that is the right
ratio for a milestone whose central property is *a name is unique*, which is a
claim no amount of happy-path testing can establish.

---

## 2. The design decision

### 2.1 The collision, and choosing the layer where the property is provable

This section is the milestone. Everything else is engineering; this is the part
that generalises.

**The bug.** ADR-0024 makes every child findable by recomputing its name:
`childName(stack, suffix)`, so the reconciler never lists objects and guesses
which ones look like its own. The original separator was a single dash. That is
injective *within* one stack — two distinct suffixes give two distinct names —
and it is not injective *across* stacks in a namespace, because the joint is
indistinguishable from a dash inside either operand:

```
stack "payments"     + app "eu-api"  ->  "payments-eu-api"
stack "payments-eu"  + app "api"     ->  "payments-eu-api"
```

Both stacks are legal. Both apps are legal. Nothing rejects either one.

**The first proposed fix, and why it was rejected.** The reviewer's initial
suggestion was a **runtime adoption guard**: before adopting an object sitting at
a derived name, read it and check whether it already carries a different
controller owner reference. That is a reasonable-sounding control, and it is the
wrong layer. It can only ever cover `ManagedApp`s. ADR-0028 rules out doing an
unstructured `List` of `Topic`s on every converge pass — there is no informer for
that kind (§2.5), so it would be a live, unwatched API round trip per pass — and
a per-object `Get` before every apply reintroduces the read-before-write that
server-side apply exists to remove. So the guard would have closed the
`ManagedApp` third of the defect and left the `Topic` third and the `Cluster`
third open, while looking like a fix.

**The fix that was chosen** changes the naming contract itself. The separator
becomes a **doubled dash**:

```go
// paymentstack_objects.go:97
func childName(stack *platformv1alpha1.PaymentStack, suffix string) string {
	return stack.Name + "--" + suffix
}
```

One function, all three child kinds, no reads, no per-kind special cases. The
invariant lives where the names are made, so it holds for every caller by
construction rather than by every caller remembering to check.

The general rule, and it is the sentence to carry out of this milestone: **fix at
the layer where the property is provable, not at the layer where the bug was
observed.** A guard placed at the observation point protects the observation
point. An invariant placed at the construction point protects everything
downstream of it, including the callers that do not exist yet.

**The fix needed two halves, and the plan's own test table proved it.** A doubled
dash alone is not enough, because it can straddle the joint:

```
stack "payments--eu" + app "api"     ->  "payments--eu--api"
stack "payments"     + app "eu--api" ->  "payments--eu--api"
```

Both of those were schema-legal before the milestone. So the second half of the
fix is in the CRD, tightening both name patterns so that a suffix can never
contain `--`:

```go
// paymentstack_types.go:47   (PaymentStackApp.Name)
// +kubebuilder:validation:Pattern=`^[a-z0-9]+(-[a-z0-9]+)*$`

// paymentstack_types.go:132  (PaymentStackTopic.Name)
// +kubebuilder:validation:Pattern=`^[a-z0-9]+(-[a-z0-9]+)*(\.[a-z0-9]+(-[a-z0-9]+)*)*$`
```

Read those patterns as grammars rather than as character classes. `[a-z0-9]+`
then zero or more `(-[a-z0-9]+)` groups says: *a dash is always followed by at
least one alphanumeric*. That is exactly "no doubled dash, no leading dash, no
trailing dash", stated positively.

**Now the injectivity argument can actually be written down, with named
premises:**

1. Suffixes contain no `--`. *Enforced by the two CRD patterns above.*
2. Every object name begins and ends alphanumeric. *Enforced by the API server's
   own DNS-1123 validation on `metadata.name`, which bosun does not control.*

Given (1) and (2): the left operand ends alphanumeric so no `--` can straddle the
joint from the left; the right operand starts alphanumeric so none can straddle
from the right; and the suffix contains no `--` of its own. Therefore the **last**
`--` in a child name is always the separator, `(stack, suffix)` is recoverable
from the composed name, and `childName` is injective namespace-wide.

The point of writing it out in that form is the last line of §2 of the ADR: **a
derived-name scheme is only injective if you can name its premises, and each
premise needs a test.** Premise (1) is tested at the API boundary as *rejecting*
rows (`api/v1alpha1/paymentstack_envtest_test.go:217` and `:228`). Premise (2) is
not bosun's rule at all, so it is tested by *measuring the platform*: a stack
named `payments-` is created and the API server's rejection is asserted (`:244`),
with a comment saying why a premise nothing in this repo enforces still has to be
pinned. Delete that test and the argument above silently loses a leg.

Two consequences were accepted rather than solved, and both are written down:
there is **no rename migration** for children created under the old scheme
(nothing has shipped, so nothing needs migrating; the trigger is the first tagged
release), and a 253-character stack name still composes to a label *value* over
the 63-character limit, which the API server will reject — the fix on the day it
bites is a bound on the stack's own name, not truncation, because truncation is
exactly what destroys injectivity.

### 2.2 Unstructured apply, decided on the dependency graph rather than on compatibility

`PaymentStack` writes three kinds with no generated apply configuration:
CloudNativePG's `Cluster`, Redpanda's `Topic`, and — the surprise —
**bosun's own `ManagedApp`**, because this repo runs controller-gen's `object` and
`crd` generators and not `applyconfiguration-gen`.

The decision (ADR-0022): every kind lacking a generated apply configuration is
built as an `*unstructured.Unstructured` and passed through
`client.ApplyConfigurationFromUnstructured`, which returns exactly the
`runtime.ApplyConfiguration` that `r.Apply` already takes. **No fourth write
idiom.** The typed `desiredManagedApp` is converted by `managedAppAsUnstructured`
(`paymentstack_controller.go:575`) before its apply, so all three children go
through one code path.

*Rejected: typed imports of the CNPG and Redpanda API packages.* This is the
alternative worth studying, because the reason it lost is not the reason anyone
guesses. The compatibility fear was **measured false**: CNPG v1.30.0 pins bosun's
exact `k8s.io v0.36.2` / controller-runtime v0.24.1, and a typed `cnpgv1` import
compiles clean. What killed it is arithmetic on the dependency graph — 76
`require` lines and 286 packages, against bosun's five direct requires, to write
two fields; plus a forced `k8s.io 0.36.0 → 0.36.2` bump that `Makefile:9` ties to
`ENVTEST_K8S_VERSION`. Redpanda's `Topic` has no tagged release at all. And the
half-measure (typed CNPG, unstructured Redpanda) loses the same way while buying
two code paths instead of one. Note the discipline: the fear was tested before it
was used as an argument, and then discarded when it turned out to be wrong. The
real argument stood on its own.

*Rejected: a hand-written minimal Go struct per kind.* A private copy of someone
else's schema that drifts silently, with no compiler and no CI telling you when.

*Rejected: `Create` and ignore `AlreadyExists`.* It never converges. Editing
`topics[0].partitions` from 1 to 3 has to reach the cluster, and
`TestPaymentStackConvergesAnEditedTopicPartitionCount`
(`paymentstack_envtest_test.go:738`) proves it does.

The price is field names the compiler does not check, and it is paid down twice:
golden whole-document tests over every builder
(`TestDesiredCNPGClusterClaimsExactlyItsOwnFields`,
`TestDesiredTopicClaimsExactlyItsOwnFields`), and envtest applying those very
bodies against the real vendored schemas. §3.2 is about the *other* price, which
is that unstructured content is JSON-typed and Go's type system will happily let
you put something in it that panics later.

### 2.3 Vendoring foreign CRDs, and keeping them out of the overlay

Envtest starts an API server that knows only the CRDs it is handed. Nothing about
a `Topic` — not its CEL rules, not its served versions, not whether a field
exists — is assertable without the schema present.

So the two upstream CRD YAMLs are committed verbatim under `config/crd/vendor/`,
each behind a `#` provenance header naming the exact source URL and pinned ref
(CNPG `v1.30.0`; Redpanda a 40-char commit SHA and the `operator/` subdirectory,
both *read out of* the module cache's `.info` file rather than guessed), with
each body verified byte-identical to its source using `cmp`.

Three placement decisions, each with a rejected alternative:

- **Not in `config/crd/bases/`.** That is controller-gen's *output* directory. A
  hand-placed file there is one `make manifests` away from a confusing diff or a
  deletion.
- **Not listed in `config/crd/kustomization.yaml`**, and the exclusion is
  recorded as a comment in that file. Listing them would make `make dev-install`
  push bosun's frozen copy of CloudNativePG's own CRD over the real operator's on
  a live cluster — a silent downgrade of a resource this repo does not own.
- **No `make vendor-crds` target.** It would have to be excluded from the CI
  drift gate to keep CI offline-safe, so nothing would ever run it and nothing
  would ever detect it rotting. Live-looking wiring that is not live is worse
  than a manual step with a truthful header.

The wiring **fails closed, proven by negative control**: with the
`CRDDirectoryPaths` edit stashed, all three vendored-CRD subtests failed with
`no matches for kind …` rather than silently passing. And the rejection subtest
(`vendored_crds_envtest_test.go:97`) asserts `apierrors.IsInvalid` specifically,
not merely a non-nil error — because a `NotFound` for an unregistered kind is
*also* an error, and a test that only checked "create failed" would pass against
an API server that had never heard of a `Topic`. That distinction is the entire
value of the vendoring, and it is one line of assertion.

`api/v1alpha1`'s own `TestMain` deliberately does **not** load the vendored CRDs.
That package tests bosun's schema, and widening its control plane would blur
which API server rejected what.

### 2.4 Two-phase ordered teardown, superseding ADR-0016 for one kind only

Lesson 0004 §2.1 argued for single-pass teardown and named its own re-open
trigger: *the first owned kind whose deletion is not instantaneous*. That trigger
fired here, and it fired on **bosun's own kind** before CloudNativePG was even
considered — a stack's children are `ManagedApp`s, and M3a puts
`platform.bosun.dev/managedapp-teardown` on every one of them unconditionally.

`tearDownOrdered` (`paymentstack_controller.go:241`) therefore runs two phases:

- **Phase 1** deletes each child `ManagedApp`, skipping any whose
  `DeletionTimestamp` is already set (so the DELETE and its `Deleted` event happen
  exactly once), and if any child is still live it returns with the finalizer
  **held**.
- **Phase 2** runs only on the first pass that finds no child `ManagedApp` left:
  Topics in spec order, then the `Cluster`, then the finalizer comes off, all in
  that same pass.

*Rejected: single-pass, as ADR-0016.* Not untidy — **actively harmful**. The
stack's finalizer would come off while children were still `Terminating`, so
`kubectl delete paymentstack` returning would be a lie. Worse: re-creating the
stack under the same name then applies children whose predecessors are still
terminating, and the API server does not resurrect a terminating object, so the
new stack wedges with a `Ready` that never flips. Owner-reference GC is no
backstop, because the owner is already gone and there is nothing left to cascade
from. This harm is **reproduced, not argued**: with the `living > 0` early return
removed, the manager-backed envtest
(`TestPaymentStackTeardownKeepsTheDatabaseWhileAManagedAppIsTerminating`,
`paymentstack_envtest_test.go:1790`) fails with the CNPG `Cluster` gone while a
child `ManagedApp` is still terminating.

*Rejected: a phase enum or a `status.phase` field.* Stored state about a fact the
cluster can be asked for, which then has to be reconciled against reality — and
unwritable anyway, since ADR-0019 forbids a status write while terminating. Both
phases are decided **entirely from what the API server says right now**, so a
manager restart mid-teardown loses nothing.

Two invariants from earlier milestones survive intact, and both were re-evaluated
rather than assumed:

- **Still no `RequeueAfter` anywhere in the repo** (ADR-0008). Phase 1's wait is
  woken by the `Owns(&ManagedApp{})` Delete event. Phase 2 needs no wake-up
  because nothing gives a `Topic` or a `Cluster` a finalizer here, so an accepted
  DELETE is already out of etcd. There is no interval left to time. The
  manager-backed test at `:1790` is what proves this: after the held child is
  released, nothing but watch events drives the rest, and the test would sit at
  its timeout if the Delete event did not wake the stack's reconcile.
- **Still no status write and no `Terminating` condition while terminating**
  (ADR-0019). Its re-open trigger fired too — teardown now takes multiple passes,
  so there *is* an interval a reader could observe — and the answer stayed no: the
  `deletionTimestamp`, the shrinking child set and the `Deleted` events already
  say it, and a status write on a multi-pass teardown races the finalizer removal
  on every pass. The waiting pass narrates with a **log line only**
  (`paymentstack_controller.go:110`), because an event per waiting pass would be a
  stream bounded by the workqueue rather than by the teardown (ADR-0017).

The known cost, stated rather than hidden: teardown always takes ≥2 passes even
when no child has a finalizer, because a child observed live at the top of a pass
counts as living. One extra pass, and it buys not having to re-read.

### 2.5 Reaping: the complement of a name-derived set is not name-derivable

ADR-0024's "never list, always derive" rule left the converge loop **add-only**.
Shrink `spec.apps` and the `ManagedApp` that entry created keeps serving, while
the stack cheerfully reports `Ready=True` over the children it still names.
Owner-reference GC does not help: it cascades from a *deleted* owner, and this
owner is alive.

The observation that resolves it is worth internalising as a general shape:
**reaping asks a question no derived name can answer — what exists that nothing
asked for? The complement of a name-derived set is not itself name-derivable.**
So `reapOrphanedChildren` (`:506`) diffs an owner-scoped `List` against the
name-derived desired set and deletes the complement.

Three sub-decisions:

- **Identity is the controller owner reference's UID**, never a label and never a
  name shape: `metav1.GetControllerOf(child).UID == stack.UID` (`:477`). The
  *controller* reference specifically, because a child with several owners has
  exactly one controller, and reaping something bosun merely co-owns is deleting
  another operator's object. *Rejected: a `platform.bosun.dev/stack=<name>` label
  plus a server-side selector* — on arithmetic, because a label **value** stops at
  63 characters where an object name runs to 253, so it fails on exactly the
  long-named stacks it would be added for. *Rejected: selecting on the existing
  `app.kubernetes.io/managed-by`* — bosun re-adds that label only on children it
  still desires, so a foreign manager that stripped it would hide an orphan
  forever.
- **The reap runs last** in `ensureStackChildren` (`:442`). Every child the spec
  still declares exists before any child it dropped is removed, so a renamed app
  has no window with neither workload.
- **Only `ManagedApp`s are reaped, deliberately.** The bug is "an unrequested
  workload still serves", which is `ManagedApp`-only. A stale `Topic` under this
  milestone is inert etcd data: no operator reconciles it, no broker topic exists,
  it holds no finalizer. The cost is stated exactly — between a spec shrink and
  the stack's deletion, `kubectl get topics` shows an object no stack declares.
  That is operator **legibility**, not correctness. The narrow scope also pays:
  `SetupWithManager` already runs an `Owns(&ManagedApp{})` informer, so this
  `List` is served from that cache at **zero added round trips**, where an
  unstructured `List` of `Topic`s would be a live, unwatched read on every pass
  (`cmd/main.go`'s `ctrl.NewManager` passes no client cache options, leaving
  `Unstructured` false).

The reap's error is **joined into the one `ensureStackChildren` returns** rather
than logged, so a reap bosun cannot finish reaches the status as `Ready=False`
and the workqueue as a retry. `TestPaymentStackIsNotReadyWhenAnOrphanCannotBeDeleted`
(`:933`) is the test that catches the cheap wrong version — `_ = r.Delete(…)`, or
an error joined into a slice the reconcile never returns — both of which leave the
suite green and the lie in place.

ADR-0028 also does something worth copying: it **corrects the record on ADR-0026**
rather than quietly diverging from it. 0026 claimed both teardown phases were
"derived entirely from a live list"; that was inaccurate for phase 2 (which
recomputes names) *and* for phase 1 as written, since the list only arrived with
this reap. The ADR says so, in those words. An ADR that is wrong and amended is
worth more than an ADR that is wrong and revered.

### 2.6 Uniqueness by CEL, because declaration order is load-bearing

Neither spec list enforced name uniqueness, so two identical `apps` entries would
collapse onto one child object. Kubernetes has a purpose-built answer for a list
keyed by one field — `listType=map` with `listMapKey=name`, where the API server
rejects a duplicate key itself, no validation expression, no cost.

It was rejected, and the reason is not a formality. **A map list is semantically
unordered.** Server-side apply merges map lists by key and may interleave entries
in merge order, so the stored list's order becomes a function of which field
manager wrote what and when.

And spec declaration order **is** load-bearing in this API, in exactly one place:
it decides which not-ready child the aggregate `Ready` message names first
(`deriveStackConditions`, §3 below), and it fixes the order of the joined error
`ensureStackChildren` returns. `atomic` (the default) preserves what the client
wrote; `listType=map` cannot promise it.

So both lists keep `atomic` and carry a CEL rule instead:

```go
// paymentstack_types.go:19
// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(x, x.name == a.name))",message="app names must be unique within the stack"
```

`self.all(a, self.exists_one(x, x.name == a.name))` reads as: for every entry `a`,
exactly one entry `x` has `a`'s name. That is quadratic in list length, which is
affordable **only because it is bounded** — `MaxItems=10` on apps and
`MaxItems=20` on topics keep the scan inside the API server's CEL cost budget.
Those bounds existed for other reasons; this rule now depends on them, and the
ADR says so, which is what makes the dependency visible the day someone raises
`MaxItems`.

*Rejected: a third CEL rule forbidding an app and a topic from sharing a name.*
`payments` is a valid DNS label *and* a valid Kafka topic name, so such a rule
would reject a spec that is legal in both namespaces to spare an implementation
detail. The collision it was aimed at — two children folding onto one entry in the
observed-conditions map — is closed instead by widening that map's key to
`childConditionKey(kind, name)` (`paymentstack_objects.go:343`), which is
process-local and not API. **Fix the internal representation, do not narrow the
public contract to accommodate it.**

The residual cost is stated: the lists stay `atomic`, so any write to either
sends the whole list, and per-entry patching by a second field manager is not
possible. The re-open trigger is the first consumer that needs it — at which
point order-dependence has to be paid for explicitly (a priority field, or a
status message reporting every offender) *before* the lists can become maps.

### 2.7 Status is two-state and count-free

`Ready` is two-state (`True`/`False`), matching `ManagedApp`, and **a child with
no `Ready` condition counts as not ready**.

*Rejected: tri-state with `Unknown` for a statusless child.* On adjudication,
`Ready=False` is the *true* claim: we are not ignorant of that `Cluster`, we know
no operator has ever acted on it, so no Postgres exists and the stack is not
ready. `Unknown` would assert an uncertainty we do not have. And
`kubectl wait --for=condition=Ready` treats `Unknown` and `False` identically, so
the third value buys no consumer anything while committing the API to it forever.

*Rejected: an `Apps` printer column.* With evidence: the API server's table
converter takes only `results[0][0]` of a column's JSONPath, so a column over
`.spec.apps[*].name` would print one app's name for a multi-app stack — a column
that lies — and client-go's JSONPath has no `length()`, so a count is not
expressible over the spec at all. That reasoning is preserved as a comment on the
printer-column markers (`paymentstack_types.go:175-180`), next to a second
non-obvious fact: **declaring any printer column replaces the API server's
implicit NAME+AGE set**, so `Age` has to be restated or it silently disappears
from `kubectl get`.

*Declined: a status count field to restore that column.* `ManagedAppStatus` is
already exactly `observedGeneration` + `conditions` even though its controller
reads three replica counts and publishes none. And under ADR-0019 no status is
written while terminating, so a count would freeze at `3/3` for the whole
teardown — publishing a snapshot false by the time it is read.

### 2.8 What this milestone does not claim

- **No config or secret wiring.** The credentials to inject live in the
  `<cluster>-app` secret that the CNPG *operator* creates, and that operator never
  runs here — so every line of that wiring would be unreachable by the only
  verification this milestone has. Rejected on the acceptance bar, not on taste.
- **`spec.overwriteTopicName` is accepted by the vendored schema, not proven at
  runtime.** Envtest can show the field is stored. Nothing here shows a broker
  ever honours it.
- **No watch on the third-party kinds.** `Owns()` on an unstructured kind resolves
  its GVK through the RESTMapper at manager start, so it would require those CRDs
  installed *before* bosun runs — breaking `make dev-up && make dev-install &&
  make dev-run` on a bare kind cluster. And the kinds are statusless here, so the
  watch could not deliver a signal that changes an output. Both halves are
  re-opened together the day a real operator is installed.
- **No `Topic` reaping** (§2.5), and **no rename migration** for pre-fix children
  (§2.1).
- **An orphan whose DELETE was accepted this pass is still `Terminating`, and the
  stack stops counting it**, so `Ready=True` is reachable for a sub-second window
  while it drains. Precedent rather than a new concession: ADR-0026 already states
  phase 1's `Deleted` event fires when the DELETE is *accepted*, not when the child
  is gone.

---

## 3. Language deep-dive

### 3.1 An invariant spread across a function and two struct tags

```go
// paymentstack_objects.go:97
func childName(stack *platformv1alpha1.PaymentStack, suffix string) string {
	return stack.Name + "--" + suffix
}
```

One line of Go, and the most consequential line in the milestone. What is
instructive is not the concatenation; it is that **the property this function
provides cannot be proved from this function.**

`childName` is pure: no receiver, no I/O, no map lookups, deterministic. In Go
that purity is not enforced by anything — there is no `const fn`, no purity
effect in the type system, no `#[must_use]`. It is a convention held up by the
file's placement (`paymentstack_objects.go` is the "cluster-free half" by the
file comment) and by the fact that every test of it needs no control plane. A
senior engineer's instinct here is right: this is the same discipline as keeping
a domain layer free of repository calls, and Go gives you exactly as much help
with it as an untyped comment does.

The interesting part is the **contract split**. Injectivity depends on a property
of the *inputs* that this function neither checks nor can check:

```go
// +kubebuilder:validation:Pattern=`^[a-z0-9]+(-[a-z0-9]+)*$`   // paymentstack_types.go:47
Name string `json:"name"`
```

A kubebuilder marker is a comment. It is read by controller-gen at build time and
compiled into `config/crd/bases/platform.bosun.dev_paymentstacks.yaml`, which the
API server enforces at admission. At Go-compile time it is *nothing* — no type,
no check, no reference from `paymentstack_objects.go` to `paymentstack_types.go`
that a compiler or a linter could follow. So the two halves of one invariant live
in two files with **no mechanical link between them**, and the only thing binding
them is the doc comment on `childName` (`:71-79`) that names the dependency
explicitly and says "this function and those patterns are one contract, not two".

That is the durable lesson about Go and Kubernetes API machinery together: **a
substantial part of your validation logic is not in your program.** It is in a
generated YAML enforced by a process you do not run. Your Go code's correctness
argument therefore has premises that live outside the type system, and the only
tools for holding them are (a) writing the premise down where the code depends on
it, and (b) testing the premise where it is enforced — which is why
`api/v1alpha1/paymentstack_envtest_test.go` has rejecting rows for
`eu--api` (`:217`) and `eu--orders` (`:228`) even though nothing in `api/v1alpha1`
knows `childName` exists.

The test on the other side is deliberately scoped to what it *can* prove:

```go
// paymentstack_objects_test.go:116
func TestChildNameIsInjectiveOverDistinctStackSuffixPairs(t *testing.T) {
	type pair struct{ stack, suffix string }

	pairs := []pair{
		// ...
		{stack: "payments", suffix: "eu-api"},
		{stack: "payments-eu", suffix: "api"},
	}

	seen := make(map[string]pair, len(pairs))
	for _, tc := range pairs {
		stack := sampleStack()
		stack.Name = tc.stack

		name := childName(stack, tc.suffix)
		if other, collided := seen[name]; collided {
			t.Errorf("childName(%q, %q) and childName(%q, %q) both = %q, want distinct names", ...)
		}
		seen[name] = tc
	}
}
```

Three craft points in that shape:

- **The pairs vary the stack name *and* the suffix.** The version that shipped the
  bug varied only the suffix, which is why it proved nothing about the collision
  that actually occurred. §4.2 generalises this.
- **The collision detector is a `map[string]pair`, not a nested O(n²) loop.** The
  map's value carries the *first* pair that produced the name, so the failure
  message can print both operands. A `map[string]bool` would tell you a collision
  happened and not what collided with what — and the difference matters because
  this test's whole job is to be read by someone who is about to change the
  naming rule.
- **The dirty pairs (`payments--eu` / `eu--api`) are deliberately absent**, with a
  comment saying so. They *would* collide, forever, no matter what `childName`
  does — so including them as passing rows is impossible and including them as
  expected-failure rows here would put the schema's job in the wrong file. This is
  the "the plan was wrong twice" episode from §4.3.

### 3.2 Unstructured content is JSON-typed, and Go will let you break that

This is the deepest Go-semantics item in the milestone.

`unstructured.Unstructured` wraps `map[string]any`, and its contract is that
everything inside is one of: `map[string]any`, `[]any`, `string`, `bool`,
`float64`, `int64`, or `nil`. Nothing enforces that at compile time — `any` accepts
anything. The enforcement is a runtime **panic**, and it happens somewhere else:

```go
// k8s.io/apimachinery/pkg/runtime/converter.go:621
func DeepCopyJSONValue(x interface{}) interface{} {
	switch x := x.(type) {
	case map[string]interface{}: // ...
	case []interface{}:          // ...
	case string, int64, bool, float64, nil, encodingjson.Number:
		return x
	default:
		panic(fmt.Errorf("cannot deep copy %T", x))
	}
}
```

Three separate Go rules combine to make this a trap for a newcomer, and the code
has a named workaround for each:

**(a) A type switch matches the *dynamic* type exactly, not the underlying type.**
`case string:` does **not** match a `types.UID`, even though `type UID string`
makes `types.UID`'s underlying type `string` and makes the two assignable to each
other. Assignability and type identity are different relations in Go: `var s
string = someUID` is a compile error (needs a conversion), while `var a any =
someUID` boxes the value with dynamic type `types.UID`, which no `case string:`
arm will ever match. Hence:

```go
// paymentstack_objects.go:145
"uid": string(stack.UID),
```

That conversion is free at runtime (identical representation) and load-bearing at
runtime (it changes the boxed dynamic type). Drop it and the code compiles,
applies fine in a unit test that never deep-copies, and panics inside the client
on the first cache write.

**(b) `int32` is not `int64`.** JSON has one number type; the unstructured
contract picks `int64`. So every integer the builders write is converted
explicitly:

```go
// paymentstack_objects.go:242
"instances": int64(*stack.Spec.Database.Instances),
```

The CRD's field is `*int32`, so this is a widening conversion plus a dereference,
both explicit. Go has no implicit numeric conversion at all — which is normally
described as a nuisance and is here exactly the property that makes the
conversion visible at the call site.

**(c) `map[string]string` is not `map[string]any`.** These are different types
with no conversion between them; you must build a new map and copy. That is what
`stackChildLabelsMap` exists for:

```go
// paymentstack_objects.go:119
func stackChildLabelsMap(name string) map[string]any {
	labels := make(map[string]any, 2)
	for key, value := range stackChildLabels(name) {
		labels[key] = value
	}
	return labels
}
```

Note that this is a genuine per-element copy, not a cast — Go has no variance on
map value types (and could not: a `map[string]any` supports writing a `bool`,
which a `map[string]string` does not). Coming from Java or TypeScript, where
`Map<String, String>` is at least *readable* as a `Map<String, Object>` under
covariance rules or structural typing, this is the sharp edge. Go's answer is
always the explicit loop.

The same rule is why `ownerReferenceMap` (`:135`) exists at all instead of
dropping a `metav1.OwnerReference` into the map: a Go struct inside unstructured
content is exactly the `default:` arm of that type switch.

And the test that makes all of this fail *here* instead of inside the client:

```go
// paymentstack_objects_test.go:322
func TestUnstructuredChildrenSurviveADeepCopy(t *testing.T) {
	children := map[string]*unstructured.Unstructured{
		"Cluster": desiredCNPGCluster(stack),
		"Topic":   desiredTopic(stack, stack.Spec.Messaging.Topics[0]),
	}
	for kind, child := range children {
		t.Run(kind, func(t *testing.T) {
			copied := child.DeepCopy()
			// ...
		})
	}
}
```

`DeepCopy()` is the cheapest possible invocation of the validator, because the
validator *is* the deep-copy routine. The test asserts equality afterwards, but
the assertion is almost beside the point — the panic is the failure mode being
guarded, and a panicking test is a failing test. This is a pattern worth stealing
generally: **when a library validates on an operation rather than on
construction, call that operation in a unit test at the construction site.**

### 3.3 `client.Apply`, and the object that is also the response buffer

```go
// paymentstack_controller.go:412-421
applyChild := func(kind string, child *unstructured.Unstructured) error {
	name := child.GetName()
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(child),
		client.FieldOwner(paymentStackFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("ensure %s %s/%s: %w", kind, stack.Namespace, name, err)
	}

	childConditions[childConditionKey(kind, name)] = unstructuredConditions(child)
	return nil
}
```

The line to stare at is the last one: it reads conditions off `child` — the object
that was just *sent* — and gets the live status back. That is not sloppy reuse;
it is the documented contract, and here is the mechanism, from controller-runtime
v0.24.1:

```go
// pkg/client/applyconfigurations.go:38
func ApplyConfigurationFromUnstructured(u *unstructured.Unstructured) runtime.ApplyConfiguration {
	return &unstructuredApplyConfiguration{Unstructured: u}
}

// pkg/client/unstructured_client.go:170 (tail of Apply)
	return req.
		// ...
		Do(ctx).
		Into(unstructuredApplyConfig.Unstructured)
```

The wrapper **embeds the same pointer**, and `Into` unmarshals the API server's
whole response — status included — into it. So `child` is an in/out parameter: a
request body on the way in, the live object on the way out. Lesson 0003 §3.4 made
the same observation about typed apply configurations; this is the unstructured
form of it, and it is why building a fresh object to read conditions from would
report every child as having no conditions, forever.

Two Go points and one honest caveat:

**The closure again, and why.** Same shape as `tearDown`'s `deleteOwned` in lesson
0004 §3.2 — a local function used three times, capturing `r`, `ctx`, `stack` and
`childConditions` from the enclosing scope. The capture of `childConditions` is
worth naming: Go closures capture *variables*, and a map variable holds a pointer
to a header, so writes through the closure are visible to the enclosing function
without any explicit return. If `childConditions` were a slice being `append`ed
to, that would **not** hold — `append` may reallocate and rebind the variable, and
the enclosing function would see the rebinding only because the variable itself is
shared, not because the backing array is. Maps are the safe case; slices are the
one that surprises people.

**`ForceOwnership` is scoped to the fields the request names**, exactly as in
lesson 0003. And in this milestone it had a second, unwelcome effect worth
recording (§4.2): it is what *suppressed* the API server's `Invalid` error on the
colliding child, because two stacks applying the same object under the same field
manager with force never produce a conflict to report.

**The honest caveat.** `ApplyConfigurationFromUnstructured`'s own doc comment says:
"Do not use Unstructured objects here that were generated from API objects, as
it's impossible to tell if a zero value was explicitly set." `managedAppAsUnstructured`
(`:575`) does exactly that — it converts a typed `*ManagedApp` via
`runtime.DefaultUnstructuredConverter.ToUnstructured`. The reason it is safe here
is specific and worth checking if you ever copy the pattern: `ManagedAppSpec`'s
optional fields are **pointers** (`Replicas *int32 json:"replicas,omitempty"`), so
an explicitly-set zero is `&0` and marshals as `0`, while unset is `nil` and is
omitted. The distinction the doc comment warns about is destroyed only for
non-pointer fields with `omitempty`. That is the same "unset vs zero" argument
lesson 0003 §3.1 made about apply configurations, cashing out one milestone later
in a place it was not written for.

The related detail: `ManagedApp`'s `Status` field carries `json:"status,omitzero"`
— Go 1.24's `omitzero` tag, which apimachinery v0.36's converter honours
(`converter.go:397, 830`). That is what keeps a zero `Status` and the zero
`creationTimestamp` out of the apply body, so bosun claims no field it did not
spell out. Under server-side apply, **a field present in the body is a field you
own forever**, so the omissions are as much of the contract as the values.

### 3.4 Error classification, part two: `meta.IsNoMatchError` and a custom `Is`

Lesson 0004 §3.3 covered `errors.As` walking an `Unwrap` chain to find an
`APIStatus`. This milestone adds the other family, and the pairing is the lesson:

```go
// paymentstack_controller.go:325
if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
	return nil
}
```

Two classifiers, two entirely different mechanisms, one branch.

`apierrors.IsNotFound` asks: *did the API server return a 404 Status?* It reaches
the answer through `errors.As` and the `APIStatus` interface.

`meta.IsNoMatchError` asks something the API server never said at all. A
`*meta.NoKindMatchError` is produced **client-side**, by the RESTMapper, when it
cannot resolve a GVK to a resource — the CRD is not installed, so there is no
endpoint to call and no request was ever made. It is **not** an `APIStatus`, so
`apierrors.IsNotFound` returns `false` for it, silently and correctly.

And its implementation is the instructive bit:

```go
// k8s.io/apimachinery/pkg/api/meta/errors.go:127
func IsNoMatchError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, &NoResourceMatchError{}) || errors.Is(err, &NoKindMatchError{})
}

// :122
func (*NoKindMatchError) Is(target error) bool {
	_, ok := target.(*NoKindMatchError)
	return ok
}
```

`errors.Is(err, target)` normally means "is `err`, or anything it wraps, `==`
`target`?" — which is why sentinel errors (`io.EOF`, `sql.ErrNoRows`) are
comparable singletons. That model breaks for an error type that *carries data*: two
`NoKindMatchError`s for different kinds are different values, so `==` is useless.
Go 1.13's answer is that **`errors.Is` first asks the error itself**: if the error
implements `Is(error) bool`, that method decides. `NoKindMatchError`'s
implementation ignores the target's contents entirely and matches on type. So
`errors.Is(err, &NoKindMatchError{})` — passing a freshly allocated, empty,
throwaway target — is idiomatic here and would be nonsense against a sentinel.

If you take one thing from this: **`errors.Is` is not `==` with unwrapping. It is
`==` with unwrapping *and* a user-overridable predicate**, and library authors use
the override to make value-carrying error types behave like sentinels. `errors.As`
is the type-directed sibling. Neither is a substitute for the other, and this one
branch needs both.

The reason the tolerance exists is worth reading off the code comment (`:317-324`)
because it is a genuine correctness argument, not defensive coding: on a bare kind
cluster neither third-party CRD is installed, the applies fail exactly as the
README documents, and the stack's finalizer is on it all the same (because
`ensureFinalizer` runs before any apply). If phase 2 treated a no-match as a real
error it would return **before** `RemoveFinalizer` and wedge the stack in
`Terminating` forever. *A kind the API server does not serve cannot be holding an
object* — which is the same statement `NotFound` makes, arrived at from the other
side.

The test injects the error rather than reproducing it
(`TestPaymentStackTeardownTreatsAnUninstalledThirdPartyKindAsSuccess`, `:1559`),
using a one-method decorator client:

```go
// paymentstack_envtest_test.go:1543
type noMatchingKindDelete struct {
	client.Client
}

func (c noMatchingKindDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if child, ok := obj.(*unstructured.Unstructured); ok {
		gvk := child.GroupVersionKind()
		return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
	}
	return c.Client.Delete(ctx, obj, opts...)
}
```

Injection is required, not lazy: envtest installs both vendored CRDs, so a genuine
no-match is **unreachable against this control plane**. The comment says exactly
that, and says the case is one command away on a real one. Compare the sibling
seam `rejectingManagedAppDelete` (`:914`), whose comment records why it cannot be
`rejectingTopicDelete`: that one predicates on `*unstructured.Unstructured` and the
Topic GVK, so it would fall straight through to the real client and the reap would
succeed — *the test would pass while proving nothing.* A type-switch predicate in a
fake is part of the test's claim, not plumbing.

### 3.5 `&child` over a range variable, and the set-of-nothing map

```go
// paymentstack_controller.go:525-539
for _, child := range owned {
	if _, declared := desired[child.Name]; declared {
		continue
	}
	if !child.DeletionTimestamp.IsZero() {
		continue
	}
	if err := r.Delete(ctx, &child); err != nil {
```

`&child` — taking the address of a range variable — was, before Go 1.22, one of
the most reliable bugs in the language: the loop variable was declared once for
the whole loop, so every `&child` in the body aliased the *same* storage, and
anything that retained the pointer past the iteration saw the final element.
**Go 1.22 changed the spec** so that `for` loop variables are declared per
iteration. Under Go 1.26 with this module's `go` directive, each `child` is a
distinct variable and `&child` is a distinct pointer.

Two caveats that survive the change:

- `child` is still a **copy** of the slice element. `r.Delete` unmarshals its
  response into the object it is handed, so it writes into the copy, and `owned[i]`
  is unchanged. Here that is irrelevant (nothing reads it again); in a loop that
  needed the response it would be a silent no-op. The fix is `&owned[i]`, and that
  is a *different* expression with different semantics — worth knowing which one you
  wrote.
- Go's per-iteration semantics are keyed to the module's language version. A
  module still declaring `go 1.21` gets the old behaviour from a Go 1.26
  toolchain. Language version is a per-module property, not a toolchain property —
  which is unlike almost every other language a senior engineer will have used.

And the set idiom just above it:

```go
// paymentstack_controller.go:519-522
desired := make(map[string]struct{}, len(stack.Spec.Apps))
for _, app := range stack.Spec.Apps {
	desired[childName(stack, app.Name)] = struct{}{}
}
```

Go has no set type. `map[string]struct{}` is the idiomatic stand-in, and
`struct{}` is a genuinely zero-width type — the runtime allocates no space for the
values, so this costs the same as a `map[string]bool` minus one byte per entry
plus the inability to write `if desired[k]`. You must use the comma-ok form
(`if _, declared := desired[k]; declared`), which some people find worse and which
is the point: the compiler stops you from confusing "present" with "true".

The capacity hint `make(map[string]struct{}, len(...))` pre-sizes the bucket array
to avoid rehashing. With `MaxItems=10` on apps it saves essentially nothing — the
comment on `:517` says as much, explaining the map is built inline rather than
promoted to a package-level helper precisely because the list is bounded and this
is the only caller that has to ask the question in reverse. A performance idiom
used for its documentary value, not its performance.

---

## 4. What would break

### 4.1 The failure modes this design handles

| Failure | What happens | Pinned by |
|---|---|---|
| Two stacks in one namespace whose names overlap | Distinct children, distinct owners, and a pass over one stack writes none of the other's objects | `TestTwoStacksWithOverlappingNamesOwnDistinctChildren` (`:470`) |
| A spec that would make the separator ambiguous | Rejected at admission with a message naming the field | `api/v1alpha1/…:217`, `:228`, and the platform premise at `:244` |
| Two identical entries in `apps` or `topics` | Rejected at admission by the CEL rule, with its own message | `TestPaymentStackRejectsSpecViolatingSchema` (`:256`, `:270`) |
| A child that reports no status at all | Stack is `Ready=False`, message names the first offender in spec order | `TestPaymentStackIsNotReadyWhileAChildReportsNothing` (`:610`) |
| An app and a topic sharing a name | Two map entries, not one — key is `kind/name` | `TestDeriveStackConditionsSeparatesTwoKindsSharingAName` (`objects_test:597`) |
| A spec that shrinks | The dropped child is deleted after the survivors are applied; survivors' `resourceVersion`s do not move | `TestPaymentStackReapsAChildTheSpecNoLongerDeclares` (`:828`) |
| An orphan that cannot be deleted | Error joined into the reconcile's return, `Ready=False`, workqueue retries | `TestPaymentStackIsNotReadyWhenAnOrphanCannotBeDeleted` (`:933`) |
| An orphan still terminating on later passes | Skipped on `DeletionTimestamp`, so narrated exactly once | `TestPaymentStackNarratesAReapedOrphanOnlyOnce` (`:980`) |
| Stack deleted while a child `ManagedApp` is terminating | Finalizer held, database and topics untouched, no status write, no event on the waiting pass | `…HoldsTheFinalizerWhileAManagedAppTerminates` (`:1186`), and with real controllers `…KeepsTheDatabaseWhileAManagedAppIsTerminating` (`:1790`) |
| A child that vanished between the `List` and the `DELETE` | `NotFound` is success **and silent** — no `Deleted` event for an object bosun did not remove | `…DoesNotAnnounceAChildThatWasAlreadyGone` (`:1326`) |
| Teardown against a cluster missing a third-party CRD | `NoKindMatchError` treated as success, finalizer released | `…TreatsAnUninstalledThirdPartyKindAsSuccess` (`:1559`) |
| Teardown interrupted, every child already gone | One pass converges, nothing announced | `…ConvergesWhenEveryChildIsAlreadyGone` (`:1602`) |
| A `Topic` delete refused by policy | Finalizer held, `Cluster` delete still attempted, one flattened `Warning`, error is still `Forbidden` after joining and wrapping | `…KeepsTheFinalizerWhenATopicDeleteIsRejected` (`:1708`) |

Two assertions in that table are subtler than they look and are the ones to copy.
`TestPaymentStackTeardownKeepsTheFinalizerWhenATopicDeleteIsRejected` asserts
`apierrors.IsForbidden(err)` on the *returned* error, not merely that an error
came back — which pins that the API status survives both the `errors.Join` and the
`fmt.Errorf("%w")` wrapping. And the cross-stack test asserts **namespace-wide
counts**, not per-stack reads: the bug's signature is a *missing* object, and a
test that read back each stack's children by name would have found one object
under both names and passed. **When the defect is "two things became one", assert
on the population, not on the members.**

### 4.2 Why a green suite plus a reasoned ADR still missed it

This is the most transferable part of the milestone, because nothing here was
sloppy. There was a test. There was an ADR. Both were wrong in ways that
generalise.

**Shape one: a mitigation that shrinks a hazard's precondition is not
elimination.** ADR-0025 had *explicitly considered and rejected* dropping the
stack prefix from Topic names, on the grounds that two stacks both requesting
`payments` would then share one object. It named the exact failure mode. And the
prefix it chose only **narrowed the precondition** — from "two stacks request the
same topic name" to "one stack's name is a prefix of another's, with the suffixes
lining up". Narrower, still non-empty, and now invisible, because the ADR read
like the question had been settled. When you write down a mitigation, write down
the residual precondition too: *"this is now impossible unless X"* is a sentence
that keeps working; *"this is now impossible"* is one that stops being true
without telling anyone.

**Shape two: a force flag can silence your best oracle.** The API server has a
purpose-built error for exactly this — apply a field another manager owns and you
get a `Conflict`, with the message about needing to force. Two stacks applying the
same object would have hit it. But bosun applies with `client.ForceOwnership`
under a **single field manager name**, so there were two ways it could not fire:
force resolves conflicts silently by design, and both applies came from the *same*
manager name anyway, so there was no foreign claim to conflict with. The platform
had the answer and the configuration threw it away. **When you set a `force` flag,
enumerate what it stops telling you** — that list is the set of bugs your test
suite now has to catch by itself.

**Shape three: an injectivity test that varies one input proves nothing about the
other.** The pre-fix table varied the suffix and held the stack name fixed. That
tests injectivity of `suffix ↦ name` for one stack, which was never in doubt. The
property that mattered is injectivity of `(stack, suffix) ↦ name`, and a table over
a product space that only ever moves one coordinate cannot see the other. The
general rule: **for a function of N arguments, a table that holds N−1 of them
constant is testing a different function.** The fixed test carries this in its doc
comment (`objects_test.go:91-101`) so the next person to extend the table knows
what the rows are for.

There is a fourth, smaller one, and it is the ADR discipline that caught the rest:
**ADR-0028 corrects ADR-0026's own text** where 0026 claimed something about phase
1 that was already inaccurate on the day it was written. Records that can be
amended stay useful; records that are treated as immutable get quietly worked
around instead.

### 4.3 Tree over brief — the plan was wrong twice, and the implementer catching it is the control that worked

Three episodes, all from this milestone, all the same shape.

**A plan's prose and its own test spec can disagree.** The collision plan argued
the two-mechanism contract correctly in its Decisions section — separator *plus*
tightened patterns — and then instructed the implementer to add
`{payments--eu, api}` and `{payments, eu--api}` as rows in the injectivity table.
Those two rows compose to the identical name **under the fix**, by construction,
forever. Had they been added, the table would have failed on the day it was
written and every day after. The implementer substituted a schema-legal pair and
moved the `--` case to the API boundary as a *rejecting* row — which is the layer
the plan's own prose had assigned it to. The failure is a specific and common one:
**the Decisions section and the test spec were written at different moments and
were not checked against each other.** The test spec is executable; the prose is
not; when they disagree, the executable one loses noisily and the prose one loses
silently, so it is always worth re-deriving the test rows from the decision rather
than transcribing them.

**A brief can assert a fact about the tree that the tree contradicts.** The
orchestrator's brief stated that ADR-0026's supersedes note lived on the `Status:`
line; the tree has it on its own `- **Supersedes:**` line (`0026:292`). The
implementer followed the tree.

**The rule this produces: tree over brief, always.** Not because briefs are
careless, but because a brief is a *claim about* the tree, restated across a
context boundary, and the tree is the tree. The corollary is the one to hold onto:
an implementer who silently "fixes" the tree to match the brief destroys the only
independent check in the loop. The right move is what happened here — follow the
tree, do the thing the reasoning implies, and say in the report that the brief and
the tree disagreed.

### 4.4 Negative controls when `git diff` is empty by construction

Every fix in this milestone was validated by watching its test fail *before* the
fix went in. That is lesson 0004 §4.2's rule, with one new wrinkle worth
recording: **the new files are untracked, so `git diff` shows nothing for them.**
The usual "revert, run, restore, confirm the tree is clean" loop has no safety net
— `git status` says `??` before and after, and a botched restore looks identical
to a good one.

The mitigation used was to checksum each file before the revert and confirm the
checksum after the restore. It is worth naming as a general habit: **before you
mutate code to falsify a test, know exactly how you will prove you put it back.**
For tracked files `git diff` is that proof. For untracked ones it is not, and the
absence of a diff is not evidence of anything.

### 4.5 Bugs a Go newcomer would plausibly have written here

Ordered by how long each one takes to find.

1. **A `map[string]string` or an `int32` inside unstructured content.** Compiles,
   passes any test that does not deep-copy, and panics inside the client on the
   first cache write — a stack trace in someone else's package, far from the
   builder that caused it. §3.2, caught by
   `TestUnstructuredChildrenSurviveADeepCopy`.
2. **`"uid": stack.UID` without the `string(...)` conversion.** The most subtle
   member of the above family, because `types.UID`'s underlying type *is* `string`
   and the assignment to an `any` compiles without complaint. §3.2(a).
3. **Reading conditions off a freshly built object instead of off the applied
   one.** Every child reports "no Ready condition", forever, and the stack is
   permanently `Ready=False` — a bug that looks like a cluster problem. §3.3.
4. **Using `apierrors.IsNotFound` alone in phase 2.** A `NoKindMatchError` is not
   an `APIStatus`, so it falls through as a real error, the pass returns before
   `RemoveFinalizer`, and the stack wedges in `Terminating` forever on any cluster
   missing a third-party CRD. §3.4.
5. **Filtering owned children on *any* owner reference rather than the controller
   reference.** `metav1.GetControllerOf` returns the one ref with
   `Controller: true`; a naive scan of all refs would reap objects bosun merely
   co-owns — deleting another operator's resources. §2.5.
6. **Gating on `len(spec.Apps)` instead of the live list in teardown phase 1.** A
   spec that shrank plus a delete before the next converge pass leaves an app the
   spec no longer names invisible to phase 1 — so phase 2 takes the database out
   from under a workload that is still running.
7. **Deleting on every pass instead of skipping on `DeletionTimestamp`.** A second
   DELETE is accepted, so the code "works" while emitting a `Deleted` event on
   every pass for as long as the child's own teardown takes — a stream bounded by
   the workqueue, which is exactly what ADR-0017 forbids.
8. **`listType=map` on the spec lists** because it is the obvious idiomatic answer
   for a keyed list. It is, unless order is observable, and here it is. §2.6.
9. **A single-dash separator.** The bug this milestone actually shipped, and the
   reason §2.1 exists.

---

## 5. Compared to what you know

**A composite CR is an aggregate root, and the child names are its natural key.**
If you have done DDD, `PaymentStack` is the aggregate, the five children are
entities inside it, and `childName` is the deterministic key derivation that lets
the root find its members without a repository query. The analogy holds further
than usual: the reason bosun derives names rather than storing a child inventory
is exactly the reason you would prefer a natural key to a lookup table — one less
thing to keep consistent. Where it breaks is §2.5's asymmetry, which has no clean
DDD counterpart: a derived key finds every member you still declare, and is
structurally incapable of finding the members you *stopped* declaring. Aggregates
in a database get that for free from a foreign-key cascade; here you have to go
and look.

**Server-side apply is a CRDT-flavoured last-writer-wins with per-field
ownership,** not a PUT. Lesson 0003 covered it; the new thing here is that
**`ForceOwnership` under a shared manager name suppresses the conflict signal
entirely**, which is the distributed-systems equivalent of catching an exception
class in order to keep going and then discovering it was the only thing telling
you your keys collided.

**`unstructured.Unstructured` is `Map<String, Object>` with a runtime type
contract** — the same thing as a Jackson `JsonNode` tree, or a Python dict you
`json.dumps`. What is different from all of those is the failure timing: Jackson
fails at serialisation with a message naming the field; apimachinery panics in
`DeepCopyJSONValue` with `cannot deep copy types.UID` and no path. Hence §3.2's
"call the validating operation in a unit test".

**CEL validation rules are Bean Validation / Zod, executed by the server.** The
part with no mainstream analogue is that the rule ships as *data* (in the CRD) and
is enforced by a process you do not run and cannot step through — so a rule that
is subtly wrong is invisible to your compiler, your linter and your IDE, and the
only way to know it fires correctly is to send it a real object and read the
rejection. That is precisely what `TestPaymentStackRejectsSpecViolatingSchema`
does, and why it asserts on the rule's own message text for the CEL rows (a rule
that fires with the wrong explanation is a rule nobody can act on) but not for the
`Pattern` rows (where the API server's own message already names the field and the
regex).

**Two-phase teardown is a saga with a compensating order,** and the finalizer is
the saga log. The difference from an in-process saga is where the state lives:
there is no orchestrator holding a step counter, because both phases are re-derived
from a live read on every pass. That is what makes it restart-safe without a
durable log of its own — a property most saga implementations pay for with a table.

**`errors.Is` with a user-defined `Is` method is `equals()` for exceptions,** and
that is the closest mainstream analogue — with the twist that Java's
`catch (NoSuchElementException e)` is type-directed (which is `errors.As`), and
there is no idiomatic Java construct that is *value*-directed with an override.
Rust's closest relative is matching on an enum variant while ignoring its payload
(`Err(Error::NoMatch { .. })`) — which is exactly what `NoKindMatchError.Is` is
emulating, in a language with no sum types.

**Where the whole model has no counterpart:** the API server is simultaneously
your validator, your database, your event bus and your access-control layer, and
it enforces contracts (DNS-1123 names, CEL rules on someone else's CRD) that your
program's correctness argument depends on but that your program does not contain.
§3.1's "part of your validation logic is not in your program" is the sentence that
does not translate. The nearest ordinary experience is depending on a database
CHECK constraint for a domain invariant — and even that is in a schema you own.

---

## 6. Gotchas & idioms

- **A type switch matches the exact dynamic type.** `case string:` never matches a
  `types.UID`. Assignability (which lets you convert freely) and type identity
  (which the switch uses) are different relations, and boxing into `any` records
  the identity.
- **`map[string]string` cannot be converted to `map[string]any`.** No variance,
  no cast; write the loop. Same for `[]metav1.OwnerReference` and `[]any`.
- **Unstructured content is JSON-typed:** `string`, `bool`, `float64`, `int64`,
  `map[string]any`, `[]any`, `nil`. Anything else panics `DeepCopyJSONValue`,
  later, elsewhere.
- **`for` loop variables are per-iteration since Go 1.22**, so `&child` in a range
  body is now a distinct pointer. The language version is a **per-module**
  property (the `go` directive), not a per-toolchain one.
- **`&child` still addresses a copy of the element.** If you need the response
  written back into the slice, that is `&owned[i]`.
- **`map[string]struct{}` is the set idiom**, and the comma-ok read is mandatory —
  which is the point, since it stops "present" being confused with "true".
- **`errors.Is` consults a user-defined `Is(error) bool` method** before falling
  back to `==`. That is how value-carrying error types behave like sentinels, and
  why `errors.Is(err, &NoKindMatchError{})` against a throwaway target is correct.
- **`meta.IsNoMatchError` and `apierrors.IsNotFound` are disjoint.** One is a
  client-side mapper failure, the other a server response. A branch that means
  "there is nothing there" often needs both.
- **A kubebuilder marker is a comment.** It has no compile-time existence. An
  invariant split between a marker and a function has no mechanical link — write
  the dependency down in both places and test each half where it is enforced.
- **`,omitzero` (Go 1.24) is honoured by apimachinery's unstructured converter.**
  It is what keeps a zero `Status` out of an apply body — and under SSA, a field in
  the body is a field you own.
- **`ApplyConfigurationFromUnstructured` embeds your pointer** and the apply
  unmarshals the response back into it. Your request object *is* your response
  object.
- **Declaring any printer column replaces the implicit NAME+AGE set.** Restate
  `Age` or lose it.
- **The API server's table converter takes only `results[0][0]`** of a printer
  column's JSONPath. A column over a list prints one element and looks like a
  count.
- **`listType=map` makes a list semantically unordered**, and SSA may interleave
  it by merge order. If any observable behaviour depends on declaration order,
  `atomic` plus a CEL rule is the trade.
- **CEL `self.all(a, self.exists_one(x, x.name == a.name))` is quadratic.** Safe
  only under a `MaxItems` bound — and that makes the bound load-bearing for a
  reason it was not originally added for.
- **Closures capture variables, not values.** A captured map is shared safely; a
  captured slice being `append`ed is shared only because the *variable* is, which
  is a different and more fragile guarantee.

---

## 7. Check yourself

1. Loosen `PaymentStackApp.Name`'s pattern back to `^[a-z0-9-]+$` (permitting a
   doubled dash) but leave `childName`'s `--` separator alone. Which tests fail
   and which stay green? Then construct the two schema-legal stacks that now
   collide, and say precisely which of the two premises in §2.1's injectivity
   argument you just deleted.

2. Change `stackChildLabelsMap` to `return map[string]any{"x": stackChildLabels(name)}`
   — i.e. nest the `map[string]string` inside the unstructured content instead of
   converting it. The code compiles. Trace what happens next: which function
   panics, what it prints, on which call, and which existing test catches it
   before a cluster does.

3. Delete `|| meta.IsNoMatchError(err)` from `deleteChild` (`:325`). Which envtest
   test fails, and why does it have to *inject* the error rather than reproduce
   it? Then describe the production symptom for someone running
   `make dev-up && make dev-install && make dev-run` on a bare kind cluster who
   creates a `PaymentStack` and then deletes it.

4. Remove the `if living > 0 { return false, nil }` early return from
   `tearDownOrdered` (`:299-302`), making teardown single-pass. Exactly one test
   in the suite fails. Which one, why do the other sixteen envtest cases stay
   green, and what does that tell you about what the other sixteen are actually
   asserting?

5. Change `listOwnedManagedApps`'s filter from `metav1.GetControllerOf(&app)` to
   "any entry in `app.OwnerReferences` whose UID matches the stack's". Write the
   concrete two-operator scenario in which this deletes an object bosun does not
   own, and say why no test in the current suite would catch it.

<details>
<summary>Answers</summary>

**1.** `TestPaymentStackRejectsSpecViolatingSchema/app name containing a doubled
dash violates Pattern` (`api/v1alpha1/paymentstack_envtest_test.go:217`) fails —
the create now succeeds where the test asserts an `Invalid`. Everything else stays
green, including `TestChildNameIsInjectiveOverDistinctStackSuffixPairs`, because
that table contains no `--`-bearing suffix (deliberately: see its comment at
`:102-115`). The colliding pair is stack `payments--eu` with app `api`, and stack
`payments` with app `eu--api`; both compose `payments--eu--api`. The premise you
deleted is (1), "suffixes contain no `--`". Premise (2) — operands begin and end
alphanumeric — is still enforced by the API server, and it is not enough on its
own: with premise (1) gone, the *last* `--` in the composed name is no longer
guaranteed to be the joint, so `(stack, suffix)` is not recoverable and the
function is not injective. Note the asymmetry with the topic pattern: loosening
only the app pattern leaves the topic half closed, which is precisely why the fix
had to touch both markers.

**2.** `runtime.DeepCopyJSONValue` panics with
`cannot deep copy map[string]string`, from the `default:` arm of its type switch
(`converter.go:646`). The type switch's `case map[string]interface{}` does not
match `map[string]string` — different types, no variance — so it falls through to
the panic. The first call that reaches it is `(*unstructured.Unstructured).DeepCopy`,
which the client performs on its way into the cache or on the apply path, so the
stack trace lands in apimachinery with no field path and nothing pointing at the
builder. `TestUnstructuredChildrenSurviveADeepCopy`
(`paymentstack_objects_test.go:322`) catches it: it calls `DeepCopy()` directly on
each built child, so the panic happens in a unit test at the construction site
with the kind named by the subtest.

**3.** `TestPaymentStackTeardownTreatsAnUninstalledThirdPartyKindAsSuccess`
(`:1559`) fails — the reconcile returns an error and the stack is still there. It
has to inject because envtest installs both vendored CRDs
(`managedapp_envtest_test.go:137-145`), so the RESTMapper resolves both kinds and
a genuine `NoKindMatchError` is unreachable against that control plane; the
`noMatchingKindDelete` seam (`:1543`) produces the error the API server can never
produce here. Production symptom on a bare kind cluster: the stack's applies for
the `Cluster` and the `Topic`s fail (documented in the README), but
`ensureFinalizer` already ran, so `platform.bosun.dev/paymentstack-teardown` is on
the object. `kubectl delete paymentstack` then hangs forever: phase 1 completes
(the `ManagedApp`s are bosun's own kind and do exist), phase 2's first
`deleteChild` returns a `NoKindMatchError` that is no longer tolerated, the pass
returns before `RemoveFinalizer`, and every retry does the same thing
deterministically. The stack wedges in `Terminating` and needs a manual
`kubectl patch --type=merge -p '{"metadata":{"finalizers":null}}'`.

**4.** `TestPaymentStackTeardownKeepsTheDatabaseWhileAManagedAppIsTerminating`
(`:1790`) — the only test in the file that runs **real controllers** in a real
manager, so it is the only one where a child `ManagedApp` genuinely carries
bosun's own finalizer and genuinely sits in `Terminating` while its own teardown
runs. It fails with the CNPG `Cluster` gone while a child is still terminating.
The other sixteen stay green because they invoke `Reconcile` directly with no
`ManagedApp` controller running, so a deleted child is removed from etcd
immediately and phase 1 finds nothing living — the two-phase and one-phase
implementations are observationally identical under that fixture. What that tells
you: the other sixteen are asserting on *outcomes* (which objects exist, which
events fired, which conditions are set), and only the manager-backed one asserts
on an **ordering constraint over time**, which requires a fixture where the
intermediate state actually persists. `holdManagedApp` (`:1128`) is what makes it
persist rather than a window to be raced.

**5.** Scenario: another operator — a backup controller, a policy engine, anything
that adopts existing objects — adds itself as an *additional*, non-controller
owner reference to a `ManagedApp`, or a `ManagedApp` is created by a second
PaymentStack-like controller that lists bosun's stack as a plain owner for GC
purposes. Under the loosened filter, `listOwnedManagedApps` returns any child
carrying the stack's UID **anywhere** in its owner list, including objects whose
`Controller: true` reference points at a different operator. `reapOrphanedChildren`
then deletes every one of those the stack's spec does not name — i.e. bosun
deletes objects it merely co-owns and does not reconcile. Nothing in the current
suite catches it because every child in every test is created by bosun itself with
exactly one owner reference, which is a controller reference
(`assertControllerOwnedByStack` at `:243` asserts `len(refs) == 1`), so the two
filters are indistinguishable over the whole fixture space. Catching it needs a
new fixture: a `ManagedApp` with two owner references where the controller one is
foreign — which is the test to write the day a second writer of `ManagedApp`s
exists, and is the same re-open trigger ADR-0024 records for an adoption guard.

</details>

---

## 8. Further reading

- [Kubernetes docs: Server-Side Apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/)
  — field managers, conflicts and `force`, which §2.2 and §4.2 both turn on;
  read the "Conflicts" section against §4.2's "a force flag can silence your best
  oracle".
- [Kubernetes docs: Validation rules (CEL)](https://kubernetes.io/docs/reference/using-api/cel/)
  — `self.all`, `exists_one`, and the cost-budget model that makes §2.6's
  `MaxItems` bounds load-bearing.
- [Kubernetes docs: Owners and Dependents](https://kubernetes.io/docs/concepts/overview/working-with-objects/owners-dependents/)
  — the single-controller rule behind `metav1.GetControllerOf`, and why GC
  cascades only from a deleted owner (§2.5).
- [Go 1.22 release notes: the `for` loop variable change](https://go.dev/doc/go1.22)
  — the per-iteration semantics §3.5 relies on, and the note that it is keyed to
  the module's language version.
- [`errors` package documentation](https://pkg.go.dev/errors)
  — the `Is(error) bool` and `As(any) bool` method contracts that §3.4's
  `NoKindMatchError` implements.
- [`unstructured` package documentation](https://pkg.go.dev/k8s.io/apimachinery/pkg/apis/meta/v1/unstructured)
  — the JSON-type contract §3.2 is about, and the `Nested*` accessors
  `unstructuredConditions` uses.

---

## Related decisions

The eight design ADRs this milestone produced map onto §2:

[ADR-0022](../adr/0022-unstructured-apply-for-kinds-without-apply-configurations.md)
(unstructured apply for kinds with no apply configuration — §2.2) ·
[ADR-0023](../adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
(vendored third-party CRDs, outside the overlay — §2.3) ·
[ADR-0024](../adr/0024-flat-app-list-with-deterministic-child-names.md)
(flat app list, derived child names — §2.1) ·
[ADR-0025](../adr/0025-topic-object-names-keep-the-stack-prefix.md)
(Topic object names keep the stack prefix — §2.1, and the ADR §4.2 dissects) ·
[ADR-0026](../adr/0026-two-phase-ordered-teardown-for-paymentstack.md)
(two-phase ordered teardown, superseding 0016 for one kind — §2.4) ·
[ADR-0027](../adr/0027-stack-status-is-two-state-conditions-and-no-counts.md)
(two-state conditions, no counts — §2.7) ·
[ADR-0028](../adr/0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md)
(orphan reaping from an owner-UID-scoped list — §2.5) ·
[ADR-0029](../adr/0029-name-uniqueness-by-cel-not-listtype-map.md)
(uniqueness by CEL, because order is load-bearing — §2.6)

And the process one:
[ADR-0021](../adr/0021-baseline-claims-are-verified-against-history.md) (a carried
baseline or delta claim is verified against git history, not the current tree) —
which is why §1's test count is stated as a current-tree figure rather than as a
delta against M3a.

The prior art this builds on:

[ADR-0013](../adr/0013-server-side-apply-with-an-exclusive-service-port-claim.md)
(server-side apply and the field manager — **scoped, not superseded**, by 0022) ·
[ADR-0016](../adr/0016-single-pass-teardown-behind-a-finalizer.md) (single-pass
teardown — superseded for `PaymentStack` only, its own re-open trigger having
fired) · [ADR-0019](../adr/0019-no-condition-and-no-status-write-while-terminating.md)
(no status write while terminating — re-evaluated, answer unchanged) ·
[ADR-0017](../adr/0017-teardown-is-reported-with-events-not-only-logs.md)
(success-path events must be bounded by something other than the workqueue — the
rule behind both the waiting pass's log-only narration and the reap's
`DeletionTimestamp` skip) ·
[ADR-0008](../adr/0008-conditions-derived-from-rollout-state.md) (conditions
derived from real state, and still no `RequeueAfter` anywhere) ·
[Lesson 0004](0004-m3a-finalizers-and-the-delete-that-waits.md) §2.1 (the
single-pass argument and the re-open trigger that fired here) and §3.3 (`errors.As`
through wrapping, of which §3.4 is the `errors.Is` counterpart) ·
[Lesson 0003](0003-m2-server-side-apply-and-what-a-field-manager-owns.md) §2.2
(the request body *is* the ownership claim) and §3.1 (pointer fields, unset vs
zero — the property §3.3's caveat depends on) ·
[Lesson 0002](0002-m1-level-triggered-reconciliation-and-fabricated-state.md) §3.1
(the interface-embedding decorator client every fake seam here extends)
