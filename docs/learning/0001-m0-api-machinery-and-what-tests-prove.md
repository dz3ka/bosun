# Lesson 0001: The API machinery, and what a test actually proves

- **Milestone:** M0 — `ManagedApp` API, kind dev env, CI with envtest, first ADRs
- **Language:** Go 1.26 (controller-runtime v0.24.1, apimachinery v0.36.0)
- **Reading order:** `api/v1alpha1/managedapp_types.go` → `groupversion_info.go` →
  `zz_generated.deepcopy.go` → `managedapp_envtest_test.go` → `Makefile`

---

## 1. What we built

M0 ships one custom resource — `ManagedApp`, two fields — and everything the
Kubernetes API machinery needs in order to treat it as a first-class object: Go
structs with kubebuilder validation markers, a generated `zz_generated.deepcopy.go`
that satisfies the `runtime.Object` interface, a `SchemeBuilder`/`AddToScheme`
pair that maps Go types to a group-version-kind, and a CRD manifest generated
from the same struct tags. A `cmd/main.go` starts a controller-runtime manager
that registers the scheme, serves `/healthz`, `/readyz` and `/metrics`, and
registers **zero** reconcilers.

That last clause is the whole design of the milestone. There is no controller,
so there is no `Dockerfile`, no RBAC, no manager `Deployment` — an operator that
reconciles nothing needs no in-cluster identity. ADR-0001 argues the case; the
short version is that an empty `Reconcile` returning `ctrl.Result{}` is
indistinguishable from a broken one, and unexercised RBAC is a claim about
behaviour the code does not have.

What makes M0 worth a lesson is not the 54 lines of type definitions. It is the
*verification* story around them: a two-field API turns out to have three
genuinely subtle behaviours (a three-valued integer, a required field a typed Go
client cannot omit, and a defaulting rule that only exists inside the API
server), and the process of proving those behaviours surfaced a false-green
`make test`, a test that could not fail, and a CI drift check that was blind to
new files. Those are the transferable lessons.

---

## 2. The design decision

### The problem

The M0 objective is "understand code generation, deepcopy, and the
scheme/`runtime.Object` machinery." `kubebuilder init` hands you a working
operator scaffold that contains all of that plus a controller, a Dockerfile,
five kustomize overlays, a Ginkgo test suite, and its own tool downloader. The
decision is what to keep.

### The chosen approach

Delete anything that only makes sense once a controller exists, and keep the
things that are *load-bearing for the API*. Concretely:

| Kept | Why |
|------|-----|
| `api/v1alpha1/` | the milestone |
| `cmd/main.go` | proves scheme registration works against a real API server |
| `config/crd/` | the generated manifest is an artefact of the types |
| `PROJECT` | kubebuilder metadata; `kubebuilder create api` reads it in M1 |

| Deleted | Why |
|---------|-----|
| `config/{manager,default,rbac,prometheus,network-policy}`, `Dockerfile`, `test/` | describe an operator that reconciles something |
| Ginkgo/Gomega suite | ADR-0002 — envtest does not require a BDD runner |
| kubebuilder's `bin/` tool downloader, kustomize | ADR-0003 — go.mod `tool` directives; `kubectl` embeds kustomize |
| zap logger + `--zap-*` flags | ADR-0004 — `log/slog` bridged into logr |

### Alternatives that lost

**Keep the scaffold and add an empty `Reconcile`.** This is the default path and
it is what most tutorials leave you with. It was rejected because the resulting
tree lies: RBAC rules granting `deployments/create` to a controller that creates
nothing is config that will be copied forward unread into M1 and never
re-examined. The general pattern here — *delete rather than stub* — applies well
beyond Go. A stub is a claim with no test behind it.

**Delay M0 until the controller exists.** Rejected because it collapses two
milestones and loses the generated-machinery learning objective entirely. If you
ship the API and the controller together, you never have to understand why
`DeepCopyObject` exists; it just works.

**Keep Ginkgo for envtest only, stdlib elsewhere.** Rejected in ADR-0002 after
verifying the premise was false. The scaffold *couples* Ginkgo and envtest
(`BeforeSuite` starts the control plane), which makes it look like a dependency.
It is not: `envtest.Environment` is a plain struct with `Start()`/`Stop()`
methods, and `TestMain` can own it. Worth internalising as a habit — when a
scaffold couples two things, check whether the coupling is in the library or
just in the template.

---

## 3. Language deep-dive

### 3.1 `*int32` is a three-valued integer

`api/v1alpha1/managedapp_types.go:11-21`:

```go
	// Image is the container image the application runs, including its tag.
	// +kubebuilder:validation:MinLength=1
	// +required
	Image string `json:"image"`

	// Replicas is the desired number of pods. Zero is legal: it scales the
	// application to nothing without deleting its configuration.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
```

Go has no `null`. Every type has a **zero value**, and for `int32` that zero
value is `0` — the same bit pattern you get from an explicitly-set `replicas: 0`
and from a field nobody touched. `encoding/json`'s `omitempty` tag makes this
concrete and destructive: `omitempty` omits a numeric field when it equals zero,
so a `Replicas int32` set to `0` marshals to `{"image":"nginx:1.27"}` — the
field vanishes from the wire. The API server then sees an absent field, applies
`+kubebuilder:default=1`, and stores `replicas: 1`. **"Scale to zero" would be
literally inexpressible through this API**, and it would fail silently, which is
worse.

`*int32` restores the missing third state. A `*int32` has its own zero value —
`nil` — that is distinct from a pointer to a zero `int32`. `omitempty` omits a
pointer only when it is `nil`, so:

| Go value | JSON | API server does |
|----------|------|-----------------|
| `nil` | field absent | applies `default: 1` |
| `int32Ptr(0)` | `"replicas":0` | stores `0` |
| `int32Ptr(3)` | `"replicas":3` | stores `3` |

This is why `int32Ptr` exists at `deepcopy_test.go:12` and again at
`managedapp_envtest_test.go:103` — Go has no way to take the address of an
integer literal, so `&0` is a compile error and you need a helper function whose
parameter is an addressable variable. (Go 1.26 still has no `ptr.To` in the
stdlib; `k8s.io/utils/ptr.To` is the ecosystem's version.)

Both branches of the behaviour are pinned by tests against a live API server,
`managedapp_envtest_test.go:123-148` — one asserting `nil` becomes `1`, one
asserting explicit `0` stays `0`. Note that the second test is the one that
would catch a future refactor to a plain `int32`; the first would still pass.

> **Rule of thumb for CRD fields:** if a field is optional *and* its zero value
> is a meaningful setting, it must be a pointer. `*int32`, `*bool`, `*string`.
> If the zero value is meaningless (an empty list, an empty map), use the value
> type — a `nil` slice and an empty slice behave identically for ranging.

### 3.2 What `zz_generated.deepcopy.go` is actually for

The API machinery's core abstraction is `runtime.Object`:

```go
type Object interface {
	GetObjectKind() schema.ObjectKind
	DeepCopyObject() Object
}
```

`GetObjectKind()` comes free from the embedded `metav1.TypeMeta`. `DeepCopyObject()`
is what controller-gen generates, and the reason it is in the interface at all is
the **informer cache**. controller-runtime keeps a shared, read-only in-memory
cache of every object it watches. When your reconciler calls `client.Get`, it
does not hit the API server — it reads the cache. If it received a pointer into
the cache, any mutation you made would corrupt every other consumer's view of
cluster state, from a different goroutine, with no lock. So the client hands you
a deep copy. `DeepCopyObject` is that guarantee expressed as a type-system
requirement: **you cannot register a type with the scheme unless it can copy
itself.**

Look at what "deep" means, `zz_generated.deepcopy.go:70-77`:

```go
func (in *ManagedAppSpec) DeepCopyInto(out *ManagedAppSpec) {
	*out = *in
	if in.Replicas != nil {
		in, out := &in.Replicas, &out.Replicas
		*out = new(int32)
		**out = **in
	}
}
```

Line by line:

- `*out = *in` is a **shallow struct copy**. Go structs are value types, so this
  copies every field bit-for-bit: `Image` (a string header — pointer + length,
  but strings are immutable so sharing the backing bytes is safe) and `Replicas`
  (a *pointer*, now aliased between source and copy).
- The `if in.Replicas != nil` block fixes the alias. `in, out := &in.Replicas,
  &out.Replicas` is a deliberate **shadowing** idiom the generator uses
  everywhere: inside the block, `in` and `out` are now `**int32`, pointers to
  the two struct fields. It is ugly but mechanical, which is the point of
  generated code.
- `*out = new(int32)` allocates a fresh `int32` and points the copy's field at
  it. `**out = **in` copies the *value* across. Now mutating `*copy.Replicas`
  cannot touch `*source.Replicas`.

The nil check is not decoration. Without it, `new(int32)` would run for a `nil`
source and turn "unset" into "explicitly 0" — the exact three-valued distinction
section 3.1 fought for, destroyed by the copy. `TestManagedAppDeepCopyPreservesNilReplicas`
(`deepcopy_test.go:68`) exists to pin that.

The list version (`zz_generated.deepcopy.go:42-48`) shows the other deep case:

```go
	if in.Items != nil {
		in, out := &in.Items, &out.Items
		*out = make([]ManagedApp, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
```

A **slice is a header** — pointer, length, capacity — so `*out = *in` copies the
header and both slices point at the *same backing array*. `make` + per-element
`DeepCopyInto` is what actually separates them. Same for maps, which is why
`in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)` at line 15 is a call rather than an
assignment: `ObjectMeta` contains `Labels` and `Annotations`, both `map[string]string`,
and **maps are reference types in Go** — copying the struct copies the map
header, and both structs then write to one hash table.

Finally, `DeepCopyObject` at lines 30-35:

```go
func (in *ManagedApp) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
```

The `if c := ...; c != nil` dance looks redundant — `DeepCopy` returns `nil` only
when the receiver is `nil`. It is not redundant, and this is one of Go's sharpest
edges: `return c` where `c` is a `nil *ManagedApp` produces a **non-nil interface
value** holding a nil pointer, because an interface is a (type, value) pair and
the type word is populated. `copied == nil` would then be false at the call site.
The explicit `return nil` returns a genuinely nil interface. This is the
single most common Go interface bug and here you can see the generator defending
against it.

### 3.3 `SchemeBuilder` and a pointer receiver that carries the whole design

`groupversion_info.go:20-27`:

```go
	// SchemeBuilder is used to add go types to the GroupVersionKind scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(func(scheme *runtime.Scheme) error {
		metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
		return nil
	})

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
```

…and `managedapp_types.go:49-54`:

```go
func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ManagedApp{}, &ManagedAppList{})
		return nil
	})
}
```

A `runtime.Scheme` is a bidirectional registry: GVK → Go type (so the client can
decode `{"apiVersion":"platform.bosun.dev/v1alpha1","kind":"ManagedApp"}` into a
`*ManagedApp`) and Go type → GVK (so `client.Create(ctx, &ManagedApp{})` knows
which REST path to POST to). `runtime.SchemeBuilder` is just
`[]func(*Scheme) error` — a deferred list of registration functions, so that a
package can declare "here is how to register me" without any single place having
to import every API package.

Now the subtle part, and it is genuinely instructive. Go's package initialisation
runs in two phases: **package-level variable initialisers first** (in dependency
order — `SchemeBuilder` before `AddToScheme`, because the latter references the
former), **then all `init()` functions**. So the sequence is:

1. `SchemeBuilder` is built with one function in it.
2. `AddToScheme = SchemeBuilder.AddToScheme` — a **method value** is created.
3. `init()` in `managedapp_types.go` calls `Register`, appending a second function.

Step 3 happens *after* step 2. So does `AddToScheme` see the newly registered
function? It depends entirely on the receiver kind. apimachinery declares:

```go
func (sb *SchemeBuilder) AddToScheme(s *Scheme) error
func (sb *SchemeBuilder) Register(funcs ...func(*Scheme) error)
```

Both are **pointer receivers**. A method value on an addressable variable with a
pointer receiver captures `&SchemeBuilder` — the address of the package variable
— not a snapshot of the slice. `Register` does `*sb = append(*sb, f)`, writing
through that same pointer. So `AddToScheme` sees both functions.

Had `AddToScheme` used a value receiver, the method value would have captured the
slice header as it existed at step 2 — length 1 — and `AddToScheme` would have
registered `metav1` types and silently **not** registered `ManagedApp`. Every
`client.Get` would fail with "no kind is registered for the type." This is not a
hypothetical; it is why `Register` must have a pointer receiver too (a value
receiver could not append at all). Value vs pointer receivers are usually taught
as a mutation question; here it is a *lifetime and aliasing* question, and the
package's entire wiring depends on getting it right.

`scheme_test.go:17-58` pins the observable consequence: after `AddToScheme`,
`scheme.New(GroupVersion.WithKind("ManagedApp"))` returns a `*ManagedApp`. Note
the deliberate choice at `scheme_test.go:12-15` — the expected group and version
are written as string literals, *not* derived from `GroupVersion`:

```go
const (
	wantGroup   = "platform.bosun.dev"
	wantVersion = "v1alpha1"
)
```

A test that asserts `gvk.Group == GroupVersion.Group` is tautological: it follows
the constant wherever it goes. The group/version *is* the public API contract, so
a change to it must break a test. Same class of thinking as section 4.

`cmd/main.go:35-38` is the consumer side:

```go
func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(platformv1alpha1.AddToScheme(scheme))
}
```

`utilruntime.Must` panics on a non-nil error. That is correct here and would be
wrong almost anywhere else: this runs during package init, before `main`, and a
scheme that failed to register is a programming error with no recovery — the
binary cannot do its job. Panicking at startup beats a `nil` check every caller
would have to repeat. Note also that both schemes go into *one* `runtime.Scheme`:
the manager needs core types (Pods, Deployments) *and* `ManagedApp` in the same
registry.

### 3.4 `TestMain`, `os.Exit`, and why `run(m) int` exists

`managedapp_envtest_test.go:36-48` and `:63-67`:

```go
func TestMain(m *testing.M) {
	os.Exit(run(m))
}

// run owns the control plane's lifetime; TestMain cannot, because os.Exit skips
// deferred calls and would leak the etcd and kube-apiserver processes.
func run(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return m.Run()
	}
	...
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest control plane: %v\n", err)
		}
	}()
```

`defer` in Go runs on **function return**, including panic unwinding. It does
*not* run on `os.Exit`, which is a direct syscall that terminates the process
immediately. This is one of Go's classic footguns and it is worth stating
precisely: `defer` is a function-scoped mechanism, not a process-scoped one.

The naive form —

```go
func TestMain(m *testing.M) {
	env := &envtest.Environment{...}
	cfg, _ := env.Start()
	defer env.Stop()      // never runs
	os.Exit(m.Run())
}
```

— compiles, passes, and leaks a real `etcd` and a real `kube-apiserver` process
on every test run. `go vet` will not catch it. The fix is the `run() int` (or
`run() error`) split you see here: all the deferred cleanup lives in a function
that *returns normally*, and `os.Exit` is the last thing that happens, in a
caller with no defers of its own. You will see the same shape as `func run() error`
in `main` — and note that ADR-0001 explicitly justifies *not* doing that in
`cmd/main.go`, because that `main` has zero defers. The idiom is a response to a
specific hazard, not a ritual.

Two more things in that snippet:

- The early `return m.Run()` at line 47 is the **graceful skip** path. Without
  `KUBEBUILDER_ASSETS` there is nothing to start, so the suite runs anyway and
  the API-server-backed cases skip via `envtestClient` (`:83-89`). This keeps
  `go test ./...` green on a stock machine. It is also exactly the risk that
  bit `make test` — see section 4.
- The deferred closure checks `env.Stop()`'s error rather than discarding it.
  `defer env.Stop()` would drop the error, and `errcheck` (enabled by default in
  golangci-lint v2) would flag it — though `.golangci.yml:21-25` exempts
  `_test.go` from `errcheck` precisely because cleanup-error nagging is noise.
  The code checks it anyway, because a control plane that failed to stop is a
  leaked process you want to hear about.

### 3.5 The typed client cannot express "field absent"

This is the most transferable lesson in the milestone.

`ManagedAppSpec.Image` is `string` with tag `json:"image"` — **no `omitempty`**
(`managedapp_types.go:14`). So `json.Marshal` of a zero-valued spec always emits
`"image":""`. There is no value of the Go struct that produces a JSON body with
no `image` key. Which means a typed-client test can only ever hit `minLength: 1`,
never `required: [image]` — two *different* rules in the CRD schema
(`platform.bosun.dev_managedapps.yaml:47` and `:57-58`).

The test reaches the second rule by dropping to an untyped object,
`managedapp_envtest_test.go:216-223`:

```go
func managedAppWithoutImage() client.Object {
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(platformv1alpha1.GroupVersion.WithKind("ManagedApp"))
	app.SetNamespace(testNamespace)
	app.SetGenerateName("bosun-test-")
	app.Object["spec"] = map[string]any{"replicas": int64(1)}
	return app
}
```

`unstructured.Unstructured` wraps a `map[string]any` and implements `client.Object`
— so the same `client.Create` call accepts it, and the same test table
(`:166-214`) can mix typed and untyped cases behind a `func() client.Object`
field. That is Go's implicit interface satisfaction doing real work: nothing in
`unstructured` mentions Bosun, and nothing in the test needs a second code path.

The API server confirms the two rules are distinct, with two different messages:

- `spec.image: Required value`
- `spec.image in body should be at least 1 chars long`

Both surface as `apierrors.IsInvalid(err)`, which is what the test asserts at
`:209`. Asserting on the message strings would couple the test to API server
wording; asserting on the typed error category is the right granularity.

**The general lesson:** a typed client is a *lens*, and lenses have blind spots.
The set of requests your generated/typed client can construct is a strict subset
of the requests the server accepts. Anywhere you have schema validation behind a
typed client — protobuf, OpenAPI codegen, an ORM in front of DB constraints —
there are server-side rules your typed tests structurally cannot reach. If those
rules matter, you need an untyped escape hatch in the test suite. `int64(1)` in
that map is not incidental either: `unstructured` round-trips through JSON, where
all numbers are `float64`/`int64`, and the deep-copy machinery panics on types it
does not recognise.

---

## 4. What would break — and what a test actually proves

This is the part worth re-reading.

### 4.1 A test you have never seen fail is not yet evidence

The deepcopy and validation suites were validated by **deliberately breaking
their subjects** and confirming the tests went red:

- `DeepCopyInto` for `ManagedAppSpec` was reduced to a bare `*out = *in`
  (dropping the `Replicas` block). The pointer-independence subtests failed, as
  did `TestManagedAppListDeepCopyIsIndependentOfSource`. Restored byte-identically.
- `minLength`, `default`, `minimum` and `required` were stripped from the CRD
  manifest one at a time. The corresponding envtest cases failed. Restored
  byte-identically.

This is the negative control, and it is not optional rigour. A green test proves
"the assertion holds under the current implementation." It says nothing about
whether the assertion *could* fail — and an assertion that cannot fail is
indistinguishable from a green one until you try. Mutation testing formalises
this; doing it by hand on the three or four assertions that carry the design is
usually enough.

### 4.2 The test that was deleted because it could not fail

The deepcopy table (`deepcopy_test.go:31-43`) originally had a third entry
alongside `replicas pointer` and `labels map`: a subtest mutating
`copied.Spec.Image` and asserting `source.Spec.Image` was unchanged.

**That subtest cannot fail under any implementation of `DeepCopyInto`.**
`Image` is a `string`, a value type. Even the most degenerate implementation,
`*out = *in`, copies the string header by value; strings are immutable, so
`copied.Spec.Image = "redis:8"` rebinds the copy's header and cannot reach the
source's. There is no bug in the space of possible deepcopy implementations that
this assertion detects. It looked like coverage — a third row in a table, a
plausible name — and its information content was zero. It was deleted.

Contrast `TestManagedAppListDeepCopyIsIndependentOfSource` at `:81-99`, which
mutates `copied.Items[0].Spec.Image` — *the same field, the same value type* —
and is a real test. Why? Because `Items` is a **slice**. A shallow
`*out = *in` on `ManagedAppList` copies the slice header, both slices point at
one backing array, and `copied.Items[0]` and `source.Items[0]` are the same
memory. The string assignment then *does* propagate. Same field, same type;
tautological at one level of nesting and load-bearing at the next.

The lesson generalises: **before writing an assertion, name the bug it catches.**
If you cannot name one, you are writing coverage, not a test.

### 4.3 `make test` was green having run zero API server tests

The original recipe was, in effect:

```make
test:
	KUBEBUILDER_ASSETS=$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path) go test -race ./...
```

This is the form every kubebuilder Makefile uses and it has a hole. In POSIX
shell, when a simple command has both an **assignment prefix** and a **command
word**, the exit status of the whole command is the *command's* status. A
command substitution that fails in the prefix sets `KUBEBUILDER_ASSETS` to the
empty string and is otherwise discarded. `set -e` does not help — Make runs each
recipe line in its own `sh -c` without it, and even with `-e` the assignment
prefix is not a separate command.

So when asset provisioning broke (reproduced by setting a bogus
`ENVTEST_K8S_VERSION`), the chain was: `setup-envtest` fails → `KUBEBUILDER_ASSETS`
empty → `run(m)` takes the early-return skip path at `managedapp_envtest_test.go:46`
→ every API-server test skips → `go test` exits 0 → `make test` exits 0. **CI
green, zero apiserver tests run.** The graceful skip that makes `go test ./...`
work on a bare machine is precisely what made the failure silent.

The fix, `Makefile:41-43`:

```make
test:
	ASSETS=$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path) && \
		KUBEBUILDER_ASSETS=$$ASSETS go test -race -count=1 ./...
```

Now the substitution is a simple command *with no command word* — its exit status
**is** the assignment's status — and `&&` refuses to run `go test` if it is
non-zero. The `$$` is Make escaping a literal `$` for the shell; the `\` keeps
both halves in one `sh` invocation so the variable survives.

`-count=1` closes the second hole in the same target. Go caches test results
keyed on the binary and its inputs; a cached `PASS` from a previous run would
also let `make test` report success without ever starting a control plane. Two
different mechanisms, same failure mode: *the target reports success without
having done the work.*

Note the tension the design has to hold on both sides. The suite must skip
without assets (so `go test ./...` is usable, and so a contributor without
network access is not blocked); `make test` must fail loudly when provisioning
breaks (so CI means something). The resolution puts the leniency in the test
binary and the strictness in the provisioning path, and gives each skip a message
carrying the remedy (`managedapp_envtest_test.go:86`) so a human reading the
output knows what they are not running.

### 4.4 Two more traps of the same shape

**`LOCALBIN` must be absolute** (`Makefile:5-6`). `setup-envtest -p path` prints
a path *relative to `--bin-dir`*, and `go test` runs each package's binary with
cwd set to that package's source directory. With a relative `bin/`, envtest dies
with `fork/exec bin/k8s/1.36.2-linux-amd64/etcd: no such file or directory` —
because `api/v1alpha1/bin/...` does not exist. `$(CURDIR)` fixes it. General
form: any path handed across a process boundary that changes cwd must be
absolute.

**The CI drift check was blind to new files** (`.github/workflows/ci.yml:20-29`).
The check regenerates deepcopy and manifests and asserts nothing changed:

```yaml
          git add -A
          git diff --cached --exit-code
```

`git diff --exit-code` alone only compares the working tree against the index for
**tracked** files. A *newly generated, never-committed* file — exactly what
`kubebuilder create api` produces in M1 — is untracked, invisible to that diff,
and the check passes. `git add -A` stages everything including additions;
`git diff --cached` then compares index against `HEAD`, catching adds, and still
prints the drift.

All three bugs are the same species: **a verification step that returns success
without having verified anything.** They are more dangerous than ordinary bugs
because they consume the signal you would otherwise use to find bugs. When you
add a check, the first question is "what does this print when the thing it
guards is broken?" — and the only reliable way to answer it is to break the
thing.

### 4.5 Bugs a Go newcomer would plausibly have introduced here

- **`Replicas int32`** instead of `*int32`, making scale-to-zero inexpressible.
  Caught by `TestManagedAppPreservesExplicitZeroReplicas`.
- **Hand-writing `DeepCopyInto` as `*out = *in`.** Aliases the `Replicas`
  pointer and the `Labels` map; corrupts the shared informer cache from a
  reconciler goroutine. This is a genuine data race in production — and `-race`
  in `make test` is what would surface it once a controller exists.
- **`defer env.Stop()` under `os.Exit`.** Leaks `etcd` and `kube-apiserver` per
  run, invisibly, until the machine runs out of ports.
- **`return c` from `DeepCopyObject` without the nil check.** A non-nil
  interface holding a nil pointer; the caller's `if obj == nil` is false and the
  next method call panics.
- **Value receiver on a `SchemeBuilder`-like accumulator.** Silent
  under-registration; the type simply is not in the scheme and every request
  fails at runtime with a confusing error.
- **Asserting on API server error strings** rather than `apierrors.IsInvalid`.
  Passes today, breaks on a Kubernetes patch bump.

---

## 5. Compared to what you know

**`runtime.Scheme` is a serialiser registry**, closest to Jackson's
`ObjectMapper` with registered subtypes, or a protobuf descriptor pool. You
register (GVK ↔ Go type) pairs and the client uses it in both directions. The
analogy breaks down in that the scheme is also the *conversion* registry between
API versions (`v1alpha1` → `v1beta1`), which Jackson has no equivalent for.

**`DeepCopyObject` is Java's `Cloneable`/`clone()` done right.** Same intent —
"this type can copy itself" — but Go's version is generated rather than
hand-written, is checked at compile time via interface satisfaction, and has no
shallow/deep ambiguity because the generator produces one correct answer. Where
the analogy breaks: Java's `clone()` is famously broken because it is opt-in and
easy to get half-right; here the compiler will not let you register a type
without it, and the implementation is not yours to get wrong.

**`SchemeBuilder` is a deferred registration list**, like Spring's
`@Configuration` classes collected before the context refreshes, or a Django
`AppConfig.ready()`. The Go mechanism is cruder and more explicit — a slice of
functions, appended in `init()`, applied on demand — with no reflection and no
container. That crudeness is why the pointer-receiver subtlety in 3.3 is
*visible*: in Spring the equivalent bug would be buried in the framework.

**`*int32` vs `int32` is `Integer` vs `int` in Java**, or `number | undefined`
vs `number` in TypeScript. Exactly the same three-valued problem, exactly the
same solution. Where Go differs: Go has no `Optional<T>` and no null-safety
operators, so you carry the nil check yourself at every dereference, and there
is no compiler assistance if you forget. `*stored.Spec.Replicas` on a nil
pointer is a runtime panic, which is why every test that dereferences it checks
for nil first (`managedapp_envtest_test.go:126-131`).

**`TestMain` is JUnit's `@BeforeAll`/`@AfterAll` at the package level**, or
pytest's session-scoped fixture. The difference that matters: JUnit and pytest
*guarantee* teardown runs; Go gives you `defer`, and `os.Exit` silently defeats
it. The framework will not save you.

**`unstructured.Unstructured` is `Map<String,Object>` / `any`** where you would
otherwise have a DTO — an escape hatch from your own type system, used
deliberately to reach behaviour the types hide.

---

## 6. Gotchas & idioms

- **`omitempty` vs `omitzero`.** Look at `managedapp_types.go:33`:
  `metav1.ObjectMeta \`json:"metadata,omitzero"\``. `omitempty` on a *struct*
  field does nothing at all — structs are never "empty" to `encoding/json` —
  which is a long-standing wart. Go 1.24 added `omitzero`, which omits a field
  when it is the zero value, consulting `IsZero() bool` if the type implements
  it. kubebuilder 4.15 scaffolds `omitzero` for exactly this reason. Rule:
  `omitempty` for scalars/slices/maps/pointers, `omitzero` for structs.

- **`json:"metadata"` on an embedded field.** `metav1.ObjectMeta` is *embedded*
  (no field name) but carries a JSON tag, so it serialises as a nested
  `metadata` object rather than being inlined. `metav1.TypeMeta` uses
  `json:",inline"` and *is* flattened — which is how `apiVersion` and `kind`
  appear at the top level. Embedding also promotes methods, which is why
  `source.Labels` works at `deepcopy_test.go:41` without writing
  `source.ObjectMeta.Labels`.

- **Kubebuilder markers are comments with load-bearing semantics.**
  `// +kubebuilder:validation:MinLength=1` is not documentation — controller-gen
  parses it into `minLength: 1` in the CRD. The blank line between
  `// +kubebuilder:object:root=true` and the doc comment
  (`managedapp_types.go:24-27`) is deliberate: it separates the marker from the
  type's doc comment so the marker does not end up in the generated CRD
  `description`.

- **Generated files carry `//go:build !ignore_autogenerated`**
  (`zz_generated.deepcopy.go:1`) and `// Code generated ... DO NOT EDIT.`. The
  second line is a formal convention — `go vet`, golangci-lint's `generated: lax`
  setting (`.golangci.yml:15`) and most tooling recognise that exact regex and
  relax their rules. It is not a comment for humans.

- **External test package.** `managedapp_envtest_test.go:6` declares
  `package v1alpha1_test`, not `package v1alpha1`. Go permits this one exception
  to one-package-per-directory, and it means the file can only touch exported
  identifiers — the tests are forced to use the API the way a client does. The
  unit tests (`deepcopy_test.go:1`) are *internal* (`package v1alpha1`), which is
  why both files can define `int32Ptr` without colliding.

- **`t.Context()`** (Go 1.24+) returns a context cancelled when the test and its
  cleanups finish. Preferred over `context.Background()` in tests: an API call
  that hangs is cancelled at test end instead of blocking the run.

- **`t.Helper()`** in `envtestClient`, `createAndRead` and the table `check`
  closures marks those frames as helpers, so a failure reports the *caller's*
  line number. Without it every failure points at the same line inside the
  helper.

- **`t.Fatal` vs `t.Error`.** The suite uses `Fatal` where continuing would
  panic (a nil pointer about to be dereferenced) and `Error` where the test can
  usefully report more (`managedapp_envtest_test.go:126-131` is the pattern:
  `Fatal` on nil, `Error` on the wrong value). `t.Fatal` calls
  `runtime.Goexit()`, so it only works on the test's own goroutine — calling it
  from a spawned goroutine is a bug that will bite in M1.

- **`GenerateName` instead of `Name`** (`:96`) makes the API server assign
  `bosun-test-<random>`. Every test owns its objects, so nothing depends on
  another test's cleanup or on ordering — which matters because `go test` may
  run subtests in any order and, with `t.Parallel()`, concurrently.

- **`export KIND_EXPERIMENTAL_PROVIDER ?= podman`** (`Makefile:15-16`). `?=`
  defers to an existing environment value, and `export` pushes it into every
  recipe's shell. Environment defaults belong in the build file, not in a
  README step someone has to remember.

---

## 7. Check yourself

1. `TestManagedAppListDeepCopyIsIndependentOfSource` (`deepcopy_test.go:81-99`)
   contains an assertion that, like the deleted `Spec.Image` subtest, **cannot
   fail under any implementation of `DeepCopyInto`**. Which one, and why?

2. Suppose M1 adds `Port *int32` to `ManagedAppSpec` and someone hand-edits
   `zz_generated.deepcopy.go` to add `out.Port = in.Port` (no `new`, no nil
   check). Which existing test catches it, which does not, and what would the
   production symptom be in a reconciler?

3. `AddToScheme = SchemeBuilder.AddToScheme` is evaluated during package variable
   initialisation, *before* `managedapp_types.go`'s `init()` registers the
   `ManagedApp` types. Explain precisely why `AddToScheme` still sees them, and
   describe the one-word change to apimachinery that would break it.

4. You want an envtest case asserting that `spec.replicas: "three"` (a string) is
   rejected. Can you write it with the typed `ManagedAppSpec`? If not, what do
   you use, and which schema rule are you actually exercising?

5. `make test` currently fails loudly if `setup-envtest` cannot fetch assets.
   Write the one-line change to `run()` in `managedapp_envtest_test.go` that
   would make the *skip* impossible to reach accidentally in CI while keeping
   `go test ./...` green locally. What is the trade-off?

<details>
<summary>Answers</summary>

**1.** `if len(source.Items) != 1` at line 90. `copied.Items = append(...)` at
line 87 modifies the *copy's slice header*, which is a value field in the copied
struct — it cannot change `source.Items`' length even under a fully shallow
`*out = *in`, because the header itself was copied by value. (Whether `append`
reallocates is irrelevant; `len` lives in the header.) The two assertions that
*do* carry weight are the `Image` and `Replicas` checks on `source.Items[0]`,
which detect a shared backing array.

**2.** `TestManagedAppDeepCopyIsIndependentOfSource` catches it only if you add a
`Port` row to its table — the existing `replicas pointer` and `labels map` rows
do not touch `Port`, so **no current test catches it**. That is the point:
generated-code tests only cover the fields you enumerate. The drift check in CI
would catch the hand-edit (`make generate` would rewrite the file), but only
because the file is regenerated, not because a test failed. Production symptom:
two `ManagedApp` objects — one from the informer cache, one a "copy" — share a
`*int32`; a reconciler writing `*app.Spec.Port` mutates the cached object other
goroutines are reading. A data race, and a corrupted cache that survives until
the next resync.

**3.** `AddToScheme` has a **pointer receiver** (`func (sb *SchemeBuilder) AddToScheme`).
A method value bound to an addressable package variable with a pointer receiver
captures `&SchemeBuilder`, so it dereferences the live slice at call time and
sees whatever `Register` appended. Deleting the `*` — making it
`func (sb SchemeBuilder) AddToScheme` — would capture a snapshot of the slice
header (length 1) at variable-initialisation time, and `ManagedApp` would never
be registered.

**4.** No. `Replicas` is `*int32`; the Go type system prevents you from putting a
string there, and `json.Marshal` will always emit a number or omit the key. Use
`unstructured.Unstructured` with `spec.replicas` set to `"three"`. You are
exercising OpenAPI **`type: integer`** (`platform.bosun.dev_managedapps.yaml:56`),
a third rule distinct from both `minimum` and `required` — and one the typed
client structurally cannot reach, same as the `required` case in §3.5.

**5.** Gate the skip on an explicit opt-in rather than on absence, e.g. make the
skip conditional on `os.Getenv("CI") == ""` in addition to the empty
`KUBEBUILDER_ASSETS` check, so CI fails instead of skipping. Trade-off: the test
binary now knows about its execution environment, which couples it to CI
configuration and means the same command behaves differently in two places —
generally a smell. The current design keeps the test binary environment-agnostic
and puts the strictness in the Makefile (`&&`-chaining, `-count=1`), which is
arguably the better placement; the exercise is worth doing to see why.

</details>

---

## 8. Further reading

- [Go blog: JSON and Go](https://go.dev/blog/json) — marshalling rules,
  including struct tags and the `omitempty` semantics behind §3.1.
- [Effective Go: Pointers vs. Values](https://go.dev/doc/effective_go#pointers_vs_values)
  and the [Go spec on method values](https://go.dev/ref/spec#Method_values) —
  the receiver-kind subtlety in §3.3.
- [Go blog: Defer, Panic, and Recover](https://go.dev/blog/defer-panic-and-recover)
  — the semantics `os.Exit` bypasses in §3.4.
- [Kubebuilder Book: Groups, Versions and Kinds](https://book.kubebuilder.io/cronjob-tutorial/gvks)
  and [CRD Validation](https://book.kubebuilder.io/reference/markers/crd-validation)
  — the scheme model and the full marker reference.
- [Kubernetes API Conventions: Optional vs. Required](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#optional-vs-required)
  — the upstream rule that optional fields with meaningful zero values must be
  pointers.

---

## Related decisions

[ADR-0001](../adr/0001-m0-api-only-no-controller.md) ·
[ADR-0002](../adr/0002-stdlib-testing-no-ginkgo.md) ·
[ADR-0003](../adr/0003-go-tool-directives-for-tooling.md) ·
[ADR-0004](../adr/0004-slog-bridged-into-logr.md)
