# Lesson 0007: Proving an absence, and the schema that has to be enforced for it to mean anything

- **Milestone:** M4b — secrets as references: External Secrets' `SecretStore` and
  `ExternalSecret` CRDs vendored at tag `v2.8.0`, a hand-written pair under
  `config/gitops/secrets/` that renders and is synced by nothing, and an envtest
  file that pushes those exact bytes at a real API server
- **Language:** Go 1.26, test code only. **Zero lines of production Go.**
  `api/`, `cmd/`, `internal/controller/*_controller.go`, `go.mod` and `go.sum`
  were not touched. The whole Go diff is one new 219-line test file
  (`internal/controller/eso_manifests_envtest_test.go`) plus an 18-line guard and
  one import added to `gitops_manifests_envtest_test.go`.
- **Reading order:** `config/gitops/secrets/secretstore.yaml` in full — it is 21
  lines of comment over 18 lines of YAML and the comment is the ADR → then
  `externalsecret.yaml` → then `kustomization.yaml`, whose comment names the
  trigger that would wire it in → then `eso_manifests_envtest_test.go`, header
  first (`:1-29`, which states the four things it does **not** prove before it
  states one thing it does), then the two-provider subtest at `:200` **before**
  the two happy-path subtests, because that subtest is what makes the other two
  mean anything → `gitops_manifests_envtest_test.go:157-173` last.

**This lesson is about one idea**, and every part of the milestone is an instance
of it: *an absence is only evidence when something was capable of preserving a
presence.* "There is no credential in this file" is not a property you can assert
by looking at the file — it is a property of a schema, an API server, and a
control that proves both were awake. §2.5, §2.6 and §3 are three different
angles on that sentence. Like lesson 0006 this is shorter than 0001–0005; the
milestone's Go surface is a test file, and padding it out would misrepresent that.

---

## 1. What we built

`config/gitops/secrets/` holds two YAML files and a `kustomization.yaml`. The
`SecretStore` (`bosun-vault`) names a HashiCorp Vault — a server URL, a KV mount,
and a Vault role — and says how External Secrets should authenticate to it:
Kubernetes ServiceAccount auth. The `ExternalSecret`
(`checkout-payment-gateway`) names a store, a remote path (`payments/checkout`)
and a property inside it (`gateway_api_key`), and asks that the result be
materialised into a Kubernetes `Secret` of the same name. Between them, git holds
a URL, a mount name, a role name, a key path and a property name. It holds no
credential, no ciphertext, and no key that could decrypt one — because the
credential is a **projected ServiceAccount token the controller mints for itself
at runtime**, which is not a thing this repository can express even by accident.

The two CRDs that define those kinds are vendored verbatim into
`config/crd/vendor/` at pinned tag `v2.8.0` — 13,532 lines of third-party YAML,
under ADR-0023's existing rules (not in the kustomize overlay, not hand-editable,
with a deletion path in the header). That vendoring exists for exactly one
consumer: `internal/controller/eso_manifests_envtest_test.go`, which starts a real
`kube-apiserver` and `etcd` with no controllers, installs those CRDs, `Create`s
the two manifests **byte for byte as they sit on disk**, reads them back, and
asserts on what survived.

And the whole thing is **wired to nothing**. It is the fifth kustomize root, so
`hack/gitops-render.sh` discovers and renders it on every build, but no Argo CD
`Application` points at it and the `bosun-secrets` namespace is named by no
`Application` either. The `kustomization.yaml` says so in its header and names the
trigger that would change it: an External Secrets installation plus a reachable
Vault. That is a deliberate state, argued in ADR-0034, not an unfinished one —
and the README's rotation runbook carries a `DOCUMENTED, NOT RUN` warning box for
the same reason M4a's acceptance procedure does.

---

## 2. The design decision

### 2.1 The axis is what git ends up holding, not what is convenient

The PRD named two candidates and required the trade-off be an ADR. The tempting
way to compare them is on ergonomics, and that comparison actually favours the
loser: **SOPS+age needs a keypair and a binary and works on this host today**,
where ESO needs a controller and a secret backend, neither of which exists here.
If "can I demonstrate it" were the axis, SOPS wins outright.

The axis that decides it is **what ends up in git, permanently**:

- **SOPS+age** commits *ciphertext*. Rotation is re-encrypt, commit, resync — and
  the old blob **stays in history forever**. A key compromise is therefore
  *retroactive*: it does not expose the current secret, it exposes every version
  of every secret ever committed. `git filter-repo` on a published repo is not a
  remediation, it is an incident of its own.
- **ESO** commits *references*. The material never enters the repository, so
  there is no history to be retroactive about. Rotation is a write to Vault and
  touches no git object at all — which is why the README's runbook step 1 is a
  `vault kv put` and there is no step that says "commit".

The cost of ESO is that half of it is unverifiable on this host, and the ADR pays
that cost **once, at the point of use**, rather than paying the history cost
forever. That framing — *which cost compounds?* — is the reusable part. An
ergonomic cost is paid per use and is bounded; a history cost is paid once and is
unbounded in time.

### 2.2 The `fake` provider was ruled out by reading the schema, not by taste

The obvious way to make the pair self-contained — so it could sync in a cluster
with no Vault — is ESO's built-in `fake` provider. It exists precisely for demos.

It was rejected because **its schema requires literal `data`**: an array of
key/value pairs written into the manifest. Using it would have put secret-shaped
material under `config/gitops/` **in the very commit whose entire purpose is the
claim that nothing sensitive lands in git**. Not a leak — the values would be
fake — but the README carries a standing, unqualified claim about that directory,
and a "this one is fine, it's fake" exception is how that claim stops being
checkable by anyone who is not the author.

The part worth internalising is *how that was established*. It was not a hunch
about what a fake provider probably looks like; it came from reading the vendored
CRD, which is sitting right there in the tree, and finding `required: [data]` on
the provider's subschema. **When you vendor a third-party schema, you have
acquired the ability to answer questions about that project from primary sources
without installing it.** The same read produced two other facts this milestone
depends on (`spec.provider`'s `minProperties: 1, maxProperties: 1` at
`config/crd/vendor/external-secrets.io_secretstores.yaml:173-174`, and the fact
that ESO's `ExternalSecret` v1 `spec` has **no required fields at all**), and
neither is documented anywhere as prominently as it is in the schema.

### 2.3 Pull-only, and why the demo credential is deliberately not CNPG's

The demo secret is an external payment-gateway API key. The nearer-to-hand choice
would have been CloudNativePG's generated `<cluster>-app` secret — M3b already
creates a `Cluster`, so there is a real secret in the story already.

That is the wrong direction, and conflating the two directions is the classic
first mistake with ESO:

- **`ExternalSecret`**: external backend → Kubernetes `Secret`. Pull.
- **`PushSecret`**: Kubernetes `Secret` → external backend. Push.

Reading CNPG's generated credential *out of the cluster and into Vault* is a
`PushSecret`. It is a legitimate thing to want (so the DBA can find the password
where all the other passwords live), but it is a different object, a different
RBAC posture, and — importantly for this milestone's claim — a mechanism that
moves credential material **out of** the cluster's control rather than into it. A
milestone whose thesis is "git holds references" should not demonstrate itself
with the one flow that exports secrets.

### 2.4 Rendered by the gate, synced by nothing, with the trigger written down

The fifth kustomize root is discovered by `hack/gitops-render.sh` (which finds
roots by `find`, not by a list — see lesson 0006 §2.5), so the two manifests are
render-checked on every build and in CI. No `Application` references it.

That combination is deliberate and each half has a reason:

- **Why it renders:** a directory that nothing checks is a directory that rots.
  The gate costs nothing (the script already discovers roots) and it means a
  malformed YAML here fails CI rather than failing whenever someone eventually
  wires it in.
- **Why nothing syncs it:** External Secrets is not installed in the dev cluster
  and the Vault this store names does not exist. An `Application` syncing an
  `ExternalSecret` against a missing controller sits permanently `Degraded` —
  and a permanently-red Argo tile trains everyone to ignore red Argo tiles. That
  is a real operational cost paid to look more finished.
- **Why not in `bosun-dev` / `bosun-stage`:** those namespaces are actively
  reconciled by Argo. Un-synced objects living inside a reconciled namespace read
  as **drift** to anyone auditing the cluster. A separate `bosun-secrets`
  namespace that no `Application` names keeps "not synced" legible.
- **Why the trigger is in the file:** `kustomization.yaml`'s header names both
  the precondition (an ESO install plus a reachable Vault) and the mechanical
  next step (one `Application` under `config/gitops/argocd/apps/` sourcing this
  path). ADR-0034 names a second, orthogonal trigger — the first `ManagedApp`
  spec field that projects a `Secret` into a container. A deferral with a named
  trigger is a decision; a deferral without one is a TODO that becomes folklore.

### 2.5 The review round: the auth mode was selected by an absence, and the comment said one thing while the field said another

This is the most instructive thing in the milestone.

ESO's Vault provider authenticates with Kubernetes auth in one of **three** ways,
and which one you get is chosen by *which optional fields you supply*:

| Fields present under `auth.kubernetes` | What ESO does |
|---|---|
| `secretRef` | Reads a **static Vault token** out of a Kubernetes `Secret` |
| `serviceAccountRef` | Mints a token **for that named ServiceAccount** (the referent-SA path) |
| *neither* | Presents the **controller's own** bound ServiceAccount token |

The contract that came out of Phase 3 set
`auth.kubernetes.serviceAccountRef: {name: external-secrets}` — while the
manifest's own comment described the controller's-own-token path. Both halves
were individually defensible and together they were incoherent: the field selects
the referent-SA path, which requires a `ServiceAccount` named `external-secrets`
to **exist in `bosun-secrets`**, to be mintable by ESO's own RBAC, and to be the
account bound in Vault's role. Nothing in this repository creates that
ServiceAccount, and nothing in this repository could, since Vault's role binding
does not live here either.

The fix was to **delete the field**, which is a strange-looking diff: the correct
configuration for "use your own token" is *saying nothing*. And the test change
that came with it is the point of this section — the original absence assertion
only covered `secretRef` (the scary one, the static-token anti-pattern). It was
**widened to cover both keys**, because with `serviceAccountRef` unasserted, a
future edit could reintroduce exactly the incoherence review had just removed and
the suite would stay green.

Three transferable lessons:

1. **A comment describing behaviour is a claim, and in YAML nothing checks
   claims.** In Go, a comment that contradicts the code is caught by whoever next
   reads them together. In a manifest for a third-party controller, the "code" is
   a field whose meaning lives in another project's documentation — so a
   contradiction can survive indefinitely, and the test is the only place the
   claim becomes checkable.
2. **When a mode is selected by omission, every omission that selects it must be
   asserted** — not just the one you find alarming. Assert the set, not the
   member.
3. **This is a design finding, not an implementation bug**, and it went back
   through a contract round rather than being patched in place. The failure was
   in *what the manifest should say*, and the person who wrote the incoherent
   version is the worst-placed person to spot the same assumption twice.

### 2.6 What envtest admission proves, and the three things it does not

`envtest` starts a real `kube-apiserver` and a real `etcd` and **no controllers**.
Installing ESO's CRDs into it (`managedapp_envtest_test.go:138-144` points
`CRDDirectoryPaths` at `config/crd/vendor/`) buys a claim that is stronger than
most people's intuition and narrower than most people's summary of it.

**What it proves:** the exact bytes in `config/gitops/secrets/*.yaml` — read with
`os.ReadFile` and decoded with nothing interposed — are accepted by a real
Kubernetes API server validating them against External Secrets' own published
OpenAPI schema, and every field the test names **survived the storage round-trip**.
That is meaningfully more than "the YAML parses" and meaningfully more than "a
linter liked it": type errors, unknown enum values, violated `minLength`,
violated `maxProperties`, and missing required fields are all real rejections
from real validation code.

**What it does not prove, all three worth saying out loud because the file's
header says them and none is obvious:**

- **Nothing about behaviour.** No ESO controller runs, no Vault is contacted, no
  `Secret` is ever synced. No claim in this repository says a secret was
  delivered. This is a schema check wearing a cluster costume.
- **CRDs prune unknown fields rather than rejecting them.** A structural schema
  with `x-kubernetes-preserve-unknown-fields` unset silently *drops* anything it
  does not define. So `refreshIntervl: 1h` is not an error — it is discarded on
  the way in, and the stored object simply lacks it. This caps every assertion at
  "fields ESO's schema defines", and it is exactly why the assertions read the
  **stored** object rather than the parsed file: a pruned field and a field that
  was never written are indistinguishable afterwards, so asserting against the
  file bytes would agree with the manifest and be wrong about the cluster.
- **ESO's `ExternalSecret` v1 schema declares no required fields under `spec` at
  all.** An `ExternalSecret` naming no store, no data and no target is *admitted*.
  Nothing but the field assertions catches that; ESO's own validating webhook,
  which would reject it, is not installed in envtest. So the API server here is a
  *type checker*, not a *semantic checker*, and the difference is not academic.

### 2.7 Four razor rulings, and why each one is a rule and not a preference

Review cut four things. Each cut is a general principle in a specific costume:

- **A subtest that walked `config/gitops/argocd/**` was replaced by a 3-line
  `os.ReadDir` + `slices.Equal` guard.** The proposed subtest would have iterated
  the directory and validated each `Application` it found. The guard instead
  asserts the directory contains *exactly* three known filenames. The guard is
  **strictly stronger**: the walk would have happily validated a fourth
  `Application` that no table row pins, whereas the guard fails on any unlisted
  file. A test that adapts to new inputs cannot notice new inputs. Prefer the
  assertion that *breaks* when the world changes shape.
- **Assertions that ESO's schema defaults `mountPath: kubernetes` were cut.**
  The schema does default it (the vault `kubernetes` auth block requires
  `mountPath` and `role`, and `mountPath` carries `default: kubernetes`, so
  omitting it is legal and the server fills it in). Asserting that would be
  **bosun testing External Secrets**. bosun owns no claim about ESO's schema; if
  upstream changes that default, bosun's suite should report a bosun problem or
  nothing at all — not a red build about someone else's decision. Test your own
  claims; the third-party schema is the *oracle*, not the *subject*.
- **A helper with two call sites was left inlined.** The `for _, ref := range
  []string{"secretRef", "serviceAccountRef"}` loop and the `target.template`
  check are the same three lines twice. Extracting `assertAbsent(t, obj,
  fields...)` is the reflex. It was declined: at two call sites a helper adds a
  name to learn and a jump to make, and the inline version keeps the *reason*
  (four lines of comment about why absence is the claim) next to the assertion it
  explains. Three call sites is a different conversation.
- **Manifest content must never be chosen to make an assertion possible.** The
  standing rule this milestone enforced on itself. It is the temptation behind
  the `fake` provider (§2.2) and behind every "let me add a field so the test has
  something to check". The manifest is the artefact; the test observes it. The
  moment that inverts, the test is asserting that its own fixture equals itself —
  the same tautology M4a's `wantSourcePath` literals were written to avoid.

---

## 3. Go deep-dive: reading absence out of an untyped object

The whole Go surface is assertions over `unstructured.Unstructured`, which is
`map[string]any` with a GVK. That is deliberately the *least* typed thing in Go's
Kubernetes ecosystem, and the interesting mechanics all come from that.

### 3.1 `NestedFieldNoCopy` and the deliberate discard of an error

```go
// eso_manifests_envtest_test.go:109-113
for _, ref := range []string{"secretRef", "serviceAccountRef"} {
	if _, found, _ := unstructured.NestedFieldNoCopy(stored.Object, "spec", "provider", "vault", "auth", "kubernetes", ref); found {
		t.Errorf("spec.provider.vault.auth.kubernetes.%s is present on the stored SecretStore, want it absent — auth is the controller's own bound ServiceAccount token", ref)
	}
}
```

Four things are happening, and three of them a newcomer would get wrong.

**The three-valued return.** `unstructured.NestedFieldNoCopy` returns
`(value any, found bool, err error)`. Those are three genuinely distinct
outcomes, and collapsing them is the recurring bug in this codebase's problem
domain (lesson 0006 §3.4 hit the same shape from the other side):

- `found == false`: no key at that path. **This is the outcome we want.**
- `err != nil`: an intermediate value on the path is not a `map[string]any` — for
  instance `auth` is present but is a string. The path is not traversable.
- `found == true, err == nil`: the field is there. **Failure.**

**Why the error is discarded, and why that is a decision rather than sloppiness.**
Go's culture is that `_` on an `error` is a smell, and usually it is. Here the
assertion is *"this field is not present"*, and an error means the path could not
be traversed at all — which entails the field is not present as a field. Both
`false` outcomes are the pass. Discarding it is correct **for an absence check**
and would be wrong for `assertNestedString`'s presence check — which is exactly
why `assertNestedString` (`gitops_manifests_envtest_test.go:254-270`) does *not*
discard it and `t.Fatalf`s on a non-nil error instead. The two helpers differ in
error handling because they are asserting logically different things. If you take
one habit from this snippet: *decide what a non-nil error means for the specific
claim, then discard or handle it accordingly* — the blanket rule "always check
err" is a proxy for that decision, not a substitute for it.

**`NoCopy` vs the copying variants.** `unstructured.NestedMap` returns a **deep
copy** of the subtree; `NestedFieldNoCopy` returns the live value out of the
object's map. The copy exists because the returned map would otherwise alias the
object's own storage and a caller mutating it would silently mutate the object —
a real hazard in controller code, which is where these helpers come from. Here
the value is discarded into `_` and never touched, so paying for a deep copy of
an arbitrary subtree would be pure waste. This is the same "don't clone to read"
instinct Rust's borrow checker enforces mechanically and Go leaves to you.

**`for _, ref := range []string{...}`.** A composite literal ranged over
directly: no named variable, no `append`, allocated once. Since Go 1.22 `ref` is
a **fresh variable per iteration**, so capturing it in a closure would be safe —
it is not captured here, but the old pre-1.22 footgun (one shared loop variable,
every closure seeing the last value) is worth remembering when reading older
Kubernetes code, which is full of `ref := ref` shadowing lines that now do
nothing. And the reason this is a loop over a slice rather than two `if`
statements is §2.5's lesson made structural: the claim is about a **set** of
fields, and adding a third auth key to the set is one string, not a copy-paste.

### 3.2 The directory guard: `os.ReadDir`'s sort order is load-bearing

```go
// gitops_manifests_envtest_test.go:157-173
// A table is a list, and a list cannot notice a file nobody wrote a row for:
// a fourth Application under apps/ would be synced by the root and pinned by
// nothing here. ...
entries, err := os.ReadDir(appsDir)
if err != nil {
	t.Fatalf("read %s: %v", appsDir, err)
}
names := make([]string, 0, len(entries))
for _, entry := range entries {
	names = append(names, entry.Name())
}
if want := []string{"app-env-dev.yaml", "app-env-stage.yaml", "kustomization.yaml"}; !slices.Equal(names, want) {
	t.Errorf("%s holds %v, want exactly %v — ...", appsDir, names, want)
}
```

**`slices.Equal` is order-sensitive.** It compares element by element, index by
index. That would make this test flaky against a directory read that returned
entries in filesystem order — and `readdir(2)` promises no order at all. It is
correct here because **`os.ReadDir` sorts by filename**, which is documented
behaviour and the specific reason `os.ReadDir` exists as the modern replacement
for `os.File.Readdir` (unsorted) and the deprecated `ioutil.ReadDir` (sorted, but
returning `FileInfo`, which costs a `stat` per entry). `os.ReadDir` returns
`[]os.DirEntry`, which is lazy: `Name()` comes free from the directory read, and
you only pay for a `stat` if you call `Info()`. The test never does.

Depending on a documented sort is fine. Depending on an *undocumented* one is how
you get a suite that passes on ext4 and fails on tmpfs in CI. Know which you are
doing.

**`make([]string, 0, len(entries))`** — length zero, capacity `len(entries)`. The
distinction bites newcomers constantly: `make([]string, len(entries))` gives you
a slice of that many empty strings, and the subsequent `append` calls tack real
names onto the end, producing `["", "", "", "app-env-dev.yaml", ...]`. Zero
length, pre-sized capacity is the idiom for "I know how many I will append", and
it means `append` never reallocates.

**`slices.Equal` and generics.** Its signature is
`func Equal[S ~[]E, E comparable](s1, s2 S) bool`. Two things a Go newcomer
should read carefully. `E comparable` is a **constraint**, not an interface to
implement — it admits any type usable with `==`, so this works for `[]string`
with no method on `string`. And `S ~[]E` is an **approximation constraint**: the
`~` means "any type whose *underlying* type is `[]E`", so a `type Names []string`
satisfies it too. Under the hood the compiler uses GC-shape stenciling — one
generated instantiation shared by all pointer-shaped type arguments, with a
dictionary passed at runtime — which is neither C++/Rust-style full
monomorphisation nor Java-style erasure, and is worth knowing when you reason
about generic code's cost.

**Why this replaced a subtest.** §2.7. The comment above it states the failure
mode in one sentence: *a table is a list, and a list cannot notice a file nobody
wrote a row for.* Every table-driven test in every codebase has this hole. Very
few close it.

### 3.3 Walking a list out of an untyped object, and the comma-ok assertion

`NestedString` and friends walk **maps**. `spec.data` is a **list**, so the path
helpers cannot reach into it and the code has to descend by hand:

```go
// eso_manifests_envtest_test.go:157-164
data, found, err := unstructured.NestedSlice(stored.Object, "spec", "data")
if err != nil || !found || len(data) != 1 {
	t.Fatalf("spec.data on the stored ExternalSecret = %v (found %t, err %v), want exactly one entry", data, found, err)
}
entry, ok := data[0].(map[string]any)
if !ok {
	t.Fatalf("spec.data[0] on the stored ExternalSecret = %T, want an object", data[0])
}
```

**`data[0].(map[string]any)` is a type assertion, and `ok` is not a formality.**
`data` is `[]any`; the element could be a string, a number, or anything else JSON
admits. Written as `entry := data[0].(map[string]any)` — the single-value form —
a wrong type **panics**, and a panicking test reports a stack trace instead of the
one sentence a reader needs. The comma-ok form plus `%T` in the message turns a
crash into a diagnosis. This is the same comma-ok idiom lesson 0003 §3.5 covered
for map lookups; the type-assertion flavour is where it actually prevents a panic
rather than merely conveying information.

**Why `map[string]any` and not some other map type.** Everything inside an
`Unstructured` is *JSON-typed*: objects are `map[string]any`, arrays are `[]any`,
numbers that came off the wire are `int64` or `float64`, strings are `string`.
Nothing else is legal — `DeepCopyJSONValue` **panics** on an `int` (lesson 0005
§3.3 hit exactly that). So the assertion target is not a guess; it is the only
object shape the type can hold.

**`len(data) != 1` is a security assertion, not a shape assertion.** The comment
says it: *"a second key appearing here would be a secret nobody reviewed."* An
`ExternalSecret` with two entries pulls two remote values into the cluster, and
one of them got there without a reviewer looking at its `remoteRef`. Counting is
the cheapest possible control for "nothing was added quietly".

**Note the `t.Fatalf` / `t.Errorf` split throughout the file.** `Fatalf` for
anything that makes the rest of the subtest meaningless (the manifest did not
decode; `spec.data` is the wrong shape; a field was pruned so there is nothing to
compare); `Errorf` for a wrong value, so one run reports *all* the wrong values
rather than making you fix them one per run. `Fatalf` calls `runtime.Goexit`, so
it terminates only the calling goroutine — which is precisely why calling it from
a helper goroutine is a documented bug and why every helper here is marked
`t.Helper()` and called on the test's own goroutine.

### 3.4 The negative control, and the skip that could hide everything

```go
// eso_manifests_envtest_test.go:200-217
t.Run("a SecretStore naming two providers is rejected", func(t *testing.T) {
	store := newThirdPartyObject(esoSecretStoreGVK, esoNamespace, "bosun-vault-two-providers", map[string]any{
		"provider": map[string]any{
			"vault": map[string]any{"server": "http://vault.vault.svc.cluster.local:8200"},
			"fake":  map[string]any{"data": []any{map[string]any{"key": "k", "value": "v"}}},
		},
	})

	err := c.Create(ctx, store)
	if err == nil {
		t.Fatal("create SecretStore error = nil, want the provider maxProperties: 1 constraint to reject two providers")
	}
	// Invalid specifically, not merely non-nil: a NotFound here would mean the
	// vendored CRD never installed and this whole file proves nothing.
	if !apierrors.IsInvalid(err) {
		t.Errorf("create SecretStore error = %v, want an Invalid from the CRD's maxProperties validation", err)
	}
})
```

**This subtest is load-bearing for the other two.** Its comment in the file says
so: *"Every absence asserted above rests on this one, since an absence proves
nothing against a schema that was registered but not enforced."* Concretely: if
the vendored CRD failed to install, `Create` would fail with a **`NoMatchError`**
for an unknown kind, both happy-path subtests would fail loudly — but if the CRD
installed as a *schema-less* resource (or with validation somehow off), the
happy-path subtests would still pass and every absence assertion would pass
**vacuously, forever**. `IsInvalid` is the discriminator: it says the API server
ran the schema and the schema said no.

**`apierrors.IsInvalid(err)` rather than `err != nil`.** The Kubernetes API
returns typed `*errors.StatusError`s carrying a `Reason`, and `apierrors.IsX`
unwraps through `errors.As`-style aggregates to inspect it. Asserting the *kind*
of failure is what distinguishes "rejected for the reason I claimed" from
"rejected because I typoed the namespace". A test that asserts only `err != nil`
passes for every wrong reason there is — the single most common way a negative
test decays into decoration.

**Note what the fixture does here that the manifests may not do (§2.7).** This
subtest *does* write literal `data` — `{"key": "k", "value": "v"}` — into a
`fake` provider. That is legitimate precisely because it is a **test fixture that
is asserted to be rejected**, constructed in Go, never written to
`config/gitops/`, and never admitted by the server. The rule is about what lands
in the delivery tree, not about what a test may construct in memory.

**And the hazard that makes all of this fragile.** The suite's established
convention (ADR-0002) is *skip, don't fail*, when there is no control plane:

```go
// managedapp_envtest_test.go:188-194
func envtestClient(t *testing.T) client.Client {
	t.Helper()
	if apiClient == nil {
		t.Skip("no envtest control plane: KUBEBUILDER_ASSETS is unset; run `make test` to exercise the API server cases")
	}
	return apiClient
}
```

`TestESOSecretManifestsAreValid` calls that on its first line. **An unset
`KUBEBUILDER_ASSETS` turns this entire file into a silent SKIP** — and a skip is
green in `go test`'s exit status and reads as a pass in most CI summaries. The
convention is defensible (a plain `go test ./...` on a laptop with no envtest
binaries should not fail), but the cost is real and it is the reason M4a put the
render gate in its own `make` target rather than folding it into `make test`
(lesson 0006 §2.5). If you inherit this pattern: make CI assert that the skip
count is zero, or make the assets a hard requirement in CI specifically. A suite
that can report success for having not run is the same defect class as
`kubectl kustomize` exiting 0 on an empty render.

### 3.5 Two small things worth stealing

```go
// eso_manifests_envtest_test.go:66-69
ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: esoNamespace}}
if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
	t.Fatalf("create namespace %s: %v", esoNamespace, err)
}
```

**The namespace tolerates `AlreadyExists`; the objects do not.** The namespace
name is fixed (rewriting it would mean testing an object the repository does not
contain), and envtest runs no namespace controller, so a namespace is never
cleaned up — a second pass under `go test -count=2` must find the first pass's.
The `SecretStore` and `ExternalSecret`, by contrast, are **deleted** in
`t.Cleanup` and their `Create` does *not* tolerate `AlreadyExists`, because at
that level a collision means either a re-run that failed to clean up or two
manifests claiming the same object — and the second is a real bug worth failing
on.

```go
// eso_manifests_envtest_test.go:88-92
t.Cleanup(func() {
	if err := c.Delete(ctx, store); err != nil && !apierrors.IsNotFound(err) {
```

The **outer** `ctx` is captured, not the subtest's `t.Context()`. A subtest's
context is cancelled *before* its cleanups run, so a cleanup using it fails with
a context error on every single pass — a green-looking test that logs an error on
every run, which people learn to ignore. Same point as lesson 0006 §3.4; it comes
up every time `t.Cleanup` touches a client.

---

## 4. What would break

### 4.1 Failure modes this design handles

| Failure | What happens | Pinned by |
|---|---|---|
| A `secretRef` (static Vault token in a `Secret`) added under `auth.kubernetes` | Absence loop fails, naming the field | `eso_manifests_envtest_test.go:109-113` |
| A `serviceAccountRef` reintroduced — the incoherence review removed | Same loop, same failure | `:109-113` (widened in review, §2.5) |
| A `target.template` added, i.e. a place literals could be shaped into the Secret | Absence assertion fails | `:191-193` |
| A second `spec.data` entry — an unreviewed secret | `len(data) != 1` fails | `:157-160` |
| `secretStoreRef.name` renamed on one side only | Cross-file link assertion fails at build time, not sync time | `:140` |
| `kind: ClusterSecretStore` slipped in | Explicit value assertion; the enum admits both | `:143` |
| `deletionPolicy` dropped back to the schema default `Retain` | Assertion fails — a synced credential outliving its `ExternalSecret` is the orphan this milestone avoids | `:152` |
| `refreshInterval` deleted (schema defaults `1h0m0s`) | Stored value would be `1h0m0s`, not `1h` — fails | `:146` |
| A typo in a field ESO *does* define | Pruned on the round-trip; the presence assertion fails with "the API server pruned it" | `assertNestedString`, `gitops_manifests_envtest_test.go:264-266` |
| The vendored CRD failing to install | Two-provider subtest returns `NoMatch`, not `Invalid` — fails | `eso_manifests_envtest_test.go:214-216` |
| The schema registered but not enforced | Two-provider `Create` would succeed — fails | `:209-211` |
| A fourth `Application` added under `argocd/apps/` that no table row pins | `slices.Equal` guard fails | `gitops_manifests_envtest_test.go:170-172` |
| Broken YAML anywhere under `config/gitops/secrets/` | `make gitops-render` fails; the root is discovered, not listed | `hack/gitops-render.sh` |

### 4.2 What this does not prove, stated plainly

- **Nothing has ever synced a secret.** No ESO controller, no Vault, no cluster
  on this host. The rotation runbook carries a `DOCUMENTED, NOT RUN` box saying
  exactly that, and it is the honest state of the milestone.
- **Pruning caps the manifest test at fields ESO defines.** §2.6. A misspelt
  field ESO also does not define round-trips as absent-and-expected-absent, and
  nothing notices.
- **The API server is a type checker, not a semantic one.** ESO's `ExternalSecret`
  v1 schema requires nothing under `spec`; ESO's validating webhook, which would
  catch a store-less `ExternalSecret`, does not run here.
- **`hack/gitops-render.sh` never opens a kubeconfig.** It proves "renders as
  kustomize" and nothing about admission. This test is the other half; neither
  alone is sufficient and the header of each says so.
- **A skipped suite reads as a pass.** §3.4. This is the largest live hazard in
  the milestone and it is a property of the repo's convention, not of this file.
- **Vault's side is entirely unmodelled.** That `bosun-external-secrets` role
  exists, is bound to ESO's ServiceAccount, and grants read on
  `secret/payments/checkout` are three facts this repository asserts by writing
  them in a comment.

### 4.3 The bugs a newcomer would plausibly have written here

1. **Using the `fake` provider so the demo self-contains** — and writing literal
   key/value pairs into `config/gitops/` in the commit that claims it never
   would. §2.2.
2. **Keeping `serviceAccountRef` because it looks more explicit than omitting
   it.** It selects a different auth path and points at a ServiceAccount nothing
   creates. §2.5.
3. **Asserting only the absence of `secretRef`** — the scary one — and leaving
   the other omission that selects the same mode unpinned. §2.5.
4. **Asserting against the parsed file instead of the read-back object.** Pruning
   means the file and the cluster can disagree, and the file always agrees with
   itself. §2.6.
5. **`if err != nil` as the whole negative control.** Passes when the CRD never
   installed, when the namespace is wrong, when anything at all goes wrong.
   `apierrors.IsInvalid` is the assertion. §3.4.
6. **Omitting the negative control entirely**, on the reasoning that the
   happy-path subtests already exercise the schema. They do not distinguish
   "enforced" from "registered", and every absence assertion depends on that
   distinction.
7. **`entry := data[0].(map[string]any)` without comma-ok.** Panics instead of
   diagnosing. §3.3.
8. **`make([]string, len(entries))` then `append`.** Three empty strings followed
   by the real names; `slices.Equal` fails with a baffling message. §3.2.
9. **Sorting the `ReadDir` result "just in case", or using a `map[string]bool`
   membership check.** The first is redundant, the second silently accepts extra
   files — which is the entire thing the guard exists to catch.
10. **Using the subtest's `t.Context()` inside `t.Cleanup`.** Cancelled before
    cleanups run; fails on every pass. §3.5.
11. **Wiring an `Application` at it to look complete.** A permanently `Degraded`
    tile against a controller that is not installed. §2.4.
12. **`deletionPolicy` left at the schema default.** `Retain` leaves a live
    credential in the cluster after the object explaining it is gone.

---

## 5. Compared to what you know

**ESO is a pull-based config provider, like Spring Cloud Config or AWS
Parameter Store SDK lookups — except the consumer never knows.** In a Spring app,
the code asks a config server for a value at startup. Here the *platform* fetches
it and materialises a plain Kubernetes `Secret`; the workload mounts an ordinary
Secret and has no idea Vault exists. That is the property that makes it adoptable
— no application change — and it is also the analogy's limit: the value is now
**at rest in etcd**, base64-not-encrypted, visible to anyone with `get secrets` in
that namespace. ESO removes the secret from *git*, not from the cluster. A Vault
Agent sidecar injecting into a tmpfs mount is the design that avoids etcd, at the
cost of touching every workload.

**SOPS vs ESO is `.env.enc` committed vs a secrets-manager ARN committed.** If
you have used git-crypt, or an encrypted `.env`, you have used the SOPS model,
and the property that decides it here is one you have probably already lived: the
old encrypted blob stays in history. Rotating the secret does not rotate the
history.

**Vendored CRDs + envtest is contract testing against the real implementation's
published schema.** The closest analogue is Pact with a provider-published
contract, or validating a request body against a vendored OpenAPI spec in a unit
test. The important twist versus mocks: **you did not write the schema**, so it
cannot drift toward your assumptions. Its limitation is the same as every contract
test — it verifies *shape*, and the provider's *behaviour* is out of scope. The
analogy breaks in one place worth flagging: unlike most schema validators, a
Kubernetes CRD **silently deletes** what it does not recognise instead of
rejecting it. JSON Schema's `additionalProperties: false` would 400. That
difference is the whole of §2.6's second bullet.

**envtest is testcontainers for a control plane, with a catch.** Real binaries,
real behaviour, no Docker — but it starts `etcd` and `kube-apiserver` and
*nothing else*. No scheduler, no kubelet, no namespace controller (hence "deleted
namespaces hang in Terminating forever"), and no webhooks unless you install
them. Assume "it is a cluster" and you will write tests that wait forever for a
Pod that nothing will ever schedule.

**Asserting an absence is the moral equivalent of `verify(mock, never())`.** And
it has the identical failure mode every mockist eventually learns: `never()`
passes when the method does not exist, when the mock was never injected, when the
whole path was dead. §3.4's two-provider subtest is the "prove the mock is wired"
test that most people skip.

---

## 6. Gotchas & idioms

- **A CRD prunes unknown fields; it does not reject them.** Assert on the
  read-back object, never on the parsed file — and know that your assertions can
  only reach fields the schema defines.
- **A field's *absence* can be the configuration.** ESO's Vault Kubernetes auth
  picks the controller's own token when both `secretRef` and `serviceAccountRef`
  are missing. Deleting a line was the fix.
- **When a mode is selected by omission, assert every omission that selects it.**
- **`unstructured.Nested*` returns `(value, found, err)`.** Three outcomes.
  Whether to discard `err` depends on whether you are proving presence or
  absence — decide, don't default.
- **`NestedFieldNoCopy` returns the live subtree; `NestedMap` deep-copies.** Use
  `NoCopy` when you are only testing existence; never mutate what it returns.
- **A type assertion without comma-ok panics.** `x.(map[string]any)` in a test
  turns a diagnosis into a stack trace. Print `%T` in the failure message.
- **Everything inside an `Unstructured` is JSON-typed**: `map[string]any`,
  `[]any`, `int64`/`float64`, `string`. An `int` will panic in `DeepCopyJSONValue`.
- **`os.ReadDir` sorts by filename** (and is lazy about `stat`, unlike
  `ioutil.ReadDir`). That documented sort is what makes order-sensitive
  `slices.Equal` correct rather than flaky.
- **`make([]T, 0, n)`, not `make([]T, n)`, when you are about to `append`.**
- **`slices.Equal[S ~[]E, E comparable]`** — `comparable` is a constraint, not an
  interface; `~[]E` admits named slice types. Go generics are GC-shape stenciled,
  not erased and not fully monomorphised.
- **Loop variables are per-iteration since Go 1.22.** The `x := x` shadowing line
  in older Kubernetes code is now a no-op.
- **`t.Fatalf` is `runtime.Goexit`**: it kills only the calling goroutine, so it
  is only valid on the test's own. `Errorf` for wrong values, `Fatalf` for "the
  rest of this test is now meaningless".
- **`apierrors.IsInvalid` vs `err != nil`.** A negative test that does not assert
  *which* error decays into decoration.
- **A subtest's `t.Context()` is cancelled before its cleanups run.** Capture the
  outer one.
- **envtest runs no namespace controller** — namespaces never terminate, so
  tolerate `AlreadyExists` on a fixed-name namespace and delete the objects
  instead.
- **`t.Skip` is green.** A suite gated on `KUBEBUILDER_ASSETS` reports success for
  having not run. Make CI check the skip count.

---

## 7. Check yourself

1. Delete the two-provider subtest (`:200-217`) and instead break the vendored
   CRD so it never installs — rename
   `config/crd/vendor/external-secrets.io_secretstores.yaml` to `.yaml.bak`. Which
   assertions in the remaining two subtests fail, and with what error? Now restore
   the file but imagine a version of it whose `spec` is
   `x-kubernetes-preserve-unknown-fields: true` with no properties at all: which
   assertions still fail, and which now pass vacuously? What does that tell you
   about which of the file's assertions the two-provider subtest is actually
   protecting?

2. Add `serviceAccountRef: {name: external-secrets}` back under
   `auth.kubernetes` in `secretstore.yaml`. Which assertion fails? Now instead
   add `serviceAccountRefX: {name: external-secrets}` — a field ESO's schema does
   not define. Does anything fail? Explain both answers in terms of one
   Kubernetes behaviour, and say what class of manifest error this milestone's
   test can never catch.

3. Change `refreshInterval: 1h` to `refreshIntervl: 1h` in `externalsecret.yaml`.
   Predict, before running: does `make gitops-render` pass? Does the envtest file
   pass? Which specific assertion produces the failure, and why is its message
   ("the API server pruned it") more useful than "field not found"?

4. Rewrite the absence loop at `:109-113` as
   `if _, found, err := ...; err != nil || found { t.Errorf(...) }`. Construct a
   `SecretStore` for which the two versions disagree. Which one is right, and what
   does your answer say about the rule "always check the error"?

5. Replace `slices.Equal(names, want)` with a `map[string]bool` membership test
   over `want`. Add a file `app-env-prod.yaml` to `config/gitops/argocd/apps/`.
   Does the test still pass? Now delete `app-env-stage.yaml` instead — does it
   pass? Name the two distinct properties `slices.Equal` is checking that the map
   version drops, and connect that back to §2.7's first razor ruling.

<details>
<summary>Answers</summary>

**1.** With the CRD file renamed, both `c.Create` calls fail: the client cannot
map `external-secrets.io/v1, Kind=SecretStore` to a resource, so it returns a
`*meta.NoKindMatchError` — "no matches for kind" — and the `t.Fatalf("create
SecretStore: %v", err)` at `:82` fires. Loud, correct, unmistakable. With a
schema-less CRD that preserves unknown fields, everything is different: `Create`
succeeds, the `assertNestedString` presence checks **still pass** (the fields
round-trip because nothing prunes them), and every absence assertion **passes
vacuously** — `secretRef`, `serviceAccountRef` and `target.template` are absent
because nothing was written there, not because the schema would have preserved
them if they had been. So the two-provider subtest protects precisely the
*absence* assertions, which is exactly what the comment at `:196-199` claims. The
presence assertions defend themselves; the absence assertions cannot.

**2.** `serviceAccountRef` fails the loop at `:109-113` with the field named in
the message. `serviceAccountRefX` fails **nothing**: the CRD prunes fields its
schema does not define, so the API server discards it on the way in, the stored
object does not have it, and `found` is false — the same result as never having
written it. One behaviour explains both: **structural-schema pruning**. The class
this test can never catch is a typo in a field name ESO does not define — which
is also, unhappily, the class that includes "I misremembered the field name",
since a misremembered name is by construction one ESO does not define.

**3.** `make gitops-render` **passes**: `refreshIntervl: 1h` is valid YAML and
kustomize does not validate against CRD schemas. The envtest file **fails** —
but note *why*: not because the misspelt field is rejected (it is pruned
silently), but because the correctly-spelt field is now missing, so
`assertNestedString(t, stored, "1h", "spec", "refreshInterval")` finds
nothing. It hits the `!found` branch (`gitops_manifests_envtest_test.go:264-266`)
and `t.Fatalf`s with "not present on the stored ExternalSecret … the API server
pruned it". That message is better than "field not found" because it names the
mechanism: the reader's next thought should be "so I wrote something the schema
does not define", not "so the file is missing a line" — and only one of those is
what happened.

**4.** They disagree whenever an intermediate path element exists but is not an
object — for example `auth: kubernetes` (a string) or `kubernetes: []`. Then
`NestedFieldNoCopy` returns `found == false, err != nil`. The original passes (the
field is not present, which is the claim); the rewrite fails. The **original is
right for this claim**: the assertion is "there is no `secretRef` here", and a
path that is not traversable satisfies it. The rewrite conflates "the field is
absent" with "the surrounding manifest is malformed" — the latter is a real
problem, but it is caught by the presence assertions and by admission, and
reporting it as "secretRef is present" would be actively misleading. The rule
"always check the error" is a heuristic standing in for "decide what a non-nil
error means for this specific claim". Note also that `assertNestedString` makes
the opposite call for the opposite reason, in the same file.

**5.** With a membership test, adding `app-env-prod.yaml` **still passes** — every
name in `want` is present, and nothing checks for extras. That is the exact hole:
a fourth `Application` synced by the root and pinned by no table row. Deleting
`app-env-stage.yaml` **fails** under both versions, since the table's stage
subtest can no longer read its file. So `slices.Equal` is checking two properties
the map version drops: **exact set membership in both directions** (no extras,
not just no omissions) and, incidentally, **order**, which is free because
`os.ReadDir` sorts. §2.7's ruling is that first property: the guard is strictly
stronger than the directory walk it replaced because it fails on inputs nobody
anticipated, where a walk would have validated them and moved on. A test that
adapts to new inputs cannot notice new inputs.

</details>

---

## 8. Further reading

- [External Secrets: HashiCorp Vault provider — Kubernetes authentication](https://external-secrets.io/latest/provider/hashicorp-vault/)
  — the three auth modes of §2.5 and, in the project's own words, what omitting
  both `secretRef` and `serviceAccountRef` selects.
- [Kubernetes docs: Field pruning and structural schemas in CustomResourceDefinitions](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#field-pruning)
  — the behaviour that caps everything §2.6 and §3 can prove.
- [controller-runtime: `envtest` package documentation](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/envtest)
  — `CRDDirectoryPaths`, and the explicit statement of what the test control
  plane does and does not run.
- [Go docs: `os.ReadDir`](https://pkg.go.dev/os#ReadDir) and [`slices.Equal`](https://pkg.go.dev/slices#Equal)
  — the documented sort order §3.2 depends on, and the generic signature whose
  `~[]E` constraint is worth reading closely.

---

## Related decisions

[ADR-0034](../adr/0034-eso-vs-sops-age.md) (secrets arrive through External
Secrets, not SOPS+age, and the pair ships un-synced — §2.1 through §2.4, and its
Consequences section is §2.6 in ADR form)

The prior art this builds on:

[ADR-0002](../adr/0002-stdlib-testing-no-ginkgo.md) (stdlib `testing` over
Ginkgo — and the source of the skip-not-fail convention for an unset
`KUBEBUILDER_ASSETS`, whose cost §3.4 is about) ·
[ADR-0023](../adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
(vendored third-party CRDs outside the overlay — extended here with ESO's two, on
the same terms, with the module-cache `cmp` clause honestly *adapted* rather than
met since bosun takes no ESO Go dependency) ·
[ADR-0024](../adr/0024-flat-app-list-with-deterministic-child-names.md) (its
secret-wiring deferral is **confirmed**, not superseded — 0034 chooses the
mechanism for the day 0024's trigger fires without firing it; also the source of
the `<stack>--<suffix>` double-dash convention the single-dash `bosun-vault` name
deliberately stays clear of) ·
[Lesson 0005](0005-m3b-composing-kinds-you-have-no-types-for.md) §3.3 (JSON-typed
unstructured content and the `DeepCopyJSONValue` panic — the constraint behind
§3.3's `map[string]any` assertion) ·
[Lesson 0006](0006-m4a-delivery-as-data-and-the-name-that-became-a-pattern.md)
§2.6 (what a pruning CRD in envtest proves and does not — this milestone's §2.6
is the same argument against a schema with far fewer required fields), §2.5 (why
the render gate is its own target, which is §3.4's skip hazard seen a milestone
earlier) and §3.4 (the three-valued `Nested*` return, and `t.Cleanup` with the
outer context)
