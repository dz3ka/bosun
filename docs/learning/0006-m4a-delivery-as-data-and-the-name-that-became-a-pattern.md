# Lesson 0006: Delivery as data, and the name that became a pattern

- **Milestone:** M4a — GitOps delivery: an Argo CD app-of-apps over `dev` and
  `stage` kustomize overlays, image promotion as a script plus a written
  procedure, and a render gate wired into `make` and CI
- **Language:** none, essentially. **Zero lines of production Go were written.**
  The only Go in the diff is one envtest file
  (`internal/controller/gitops_manifests_envtest_test.go`, 250 lines) that
  exercises no bosun code. `api/`, `internal/controller/` production code,
  `cmd/`, `go.mod` and `go.sum` were not touched.
- **Reading order:** `config/gitops/base/images-fieldspec.yaml` in full (it is 19
  lines of comment over 9 lines of YAML, and the comment is the ADR) →
  `config/gitops/envs/{dev,stage}/kustomization.yaml` side by side →
  `config/gitops/argocd/apps/app-env-{dev,stage}.yaml` side by side → then
  `hack/promote-image.sh:61-91`, which is where the milestone's one real defect
  lived → `hack/gitops-render.sh:35-54` → the Go file last.

**This lesson has a deliberately unusual shape.** The PRD calls M4a "minimal Go,
maximal ADR writing", and that is what shipped. §3 is not a Go deep-dive because
there is almost no Go to dive into; it is a deep-dive on an **awk** defect, on
kustomize's transformer model, and on exactly one Go idiom (a nil pointer used as
a third state) that happens to be the same idiom lesson 0003 §3.1 argued for in a
different costume. Padding this out to the length of 0001–0005 would misrepresent
what the milestone was. It is shorter on purpose.

---

## 1. What we built

`config/gitops/` is a three-layer declarative description of what each
environment runs, held in git rather than in a cluster. A **base** holds the
environment-neutral custom resources — one `ManagedApp` and one `PaymentStack`,
with no namespace, no name prefix and no real image tag. Two **overlays**
(`envs/dev`, `envs/stage`) add exactly three things each: where the base is, which
namespace it lands in, and which image tag it runs. An **argocd/** directory holds
one root `Application` a human applies by hand, which points at a directory of two
per-environment `Application`s — the app-of-apps pattern.

Promotion is `hack/promote-image.sh <env> <image> <tag>`: it rewrites one
`newTag:` line in one overlay, re-renders that overlay, and stops. It never
contacts a cluster. The cluster catches up when Argo syncs — automatically in dev,
only on request in stage — and **that asymmetry is the entire mechanical content
of the word "promotion" in this design.**

Two verification surfaces were added, both cluster-free. `make gitops-render`
(wrapping `hack/gitops-render.sh`) renders all four kustomize roots with
`kubectl kustomize` and fails on a render error *or* on a root that produces zero
documents; it runs as its own CI step. And Argo CD's `Application` CRD is vendored
into `config/crd/vendor/` alongside the CNPG and Redpanda CRDs from M3b, so the
new envtest file can push all three `Application` manifests at a real API server
and read back what survived.

Two things are honestly unproven and the README says so in a call-out box: **the
live acceptance procedure has never been executed** (no kind, no Argo CD on the
dev host), and the operator itself is still not delivered by any of this — it runs
out-of-cluster under `make dev-run`.

---

## 2. The design decision

### 2.1 The blast radius of the root Application, chosen by what it would drag in

The app-of-apps root manages **per-environment custom resources only**
(ADR-0030). Four things were considered for inclusion and cut, each for a
different reason, and the reasons are the interesting part:

- **The bosun operator itself.** Cut because it fires ADR-0006's *named deferral
  trigger*. Delivering the operator needs a `Dockerfile`, RBAC markers, a
  `config/manager` overlay, and `cmd/main.go`'s loopback constants converted into
  flags. That is a milestone, not a step, and ADR-0006 is explicitly **not**
  superseded by 0030 — the deferral still stands, this milestone just declined to
  trip it. Naming a trigger and then not pretending it fired is the discipline
  here.
- **The CRDs, as an `app-crds` Application.** Cut on ownership rather than on
  effort: CRDs are cluster-scoped and installed once per cluster by
  `make dev-install`, so syncing them from a per-environment tree would split
  ownership of one cluster-scoped object between Argo and `make`, and would add a
  CRD-before-CR ordering hazard that only sync waves could paper over.
- **The `argocd.argoproj.io/resources-finalizer` annotation on the root.** Cut
  because it turns deleting the root object into a **cascade delete of every child
  workload in every environment**. That is the correct behaviour for a tenant
  offboarding and a catastrophe for someone tidying up an Application.
- **A dedicated `AppProject`.** Not cut so much as deferred, and recorded as a
  **stated residual risk**: `project: default` ships an unrestricted allowlist, so
  nothing constrains which repos, destinations or cluster-scoped kinds these
  Applications may reach. The ADR says this in those words rather than leaving it
  as an unremarked default.

### 2.2 What "promote an image" is the verb of, when there is no image

The obvious reading of "image promotion" is wrong in this repo, and noticing that
is most of the design. **There is no bosun image.** No `Dockerfile`, no image
built in CI; `ghcr.io/dz3ka/bosun:v0.1.0` appears exactly once in the whole tree,
as a CRD round-trip literal in a test. What GitOps delivers here is custom
resources, so what a promotion moves is the **workload image inside them**:
`spec.image` on a `ManagedApp`, `spec.apps[].image` on a `PaymentStack`.

kustomize will not find those unaided. Its `images:` transformer has built-in
field paths for PodSpec-shaped kinds only — Deployment, Job, Pod, CronJob and
friends. Against a `ManagedApp` it sees an ordinary string at `spec.image`, leaves
it alone, and **reports nothing**: no error, no warning, a rendered manifest with
the placeholder tag still in it. So the mechanism has to teach kustomize where the
images live:

```yaml
# config/gitops/base/images-fieldspec.yaml:19-28
images:
  - path: spec/image
    kind: ManagedApp
    group: platform.bosun.dev
  - path: spec/apps[]/image
    kind: PaymentStack
    group: platform.bosun.dev
```

Declared **once, in the base**, and loaded by a single `configurations:` entry in
`base/kustomization.yaml`. That a base's `configurations` are inherited by every
overlay built on it was *measured*, not assumed, which is why the two overlays
carry only `resources`, `namespace` and their own one-entry `images:` block. The
`[]` in `spec/apps[]/image` visits every entry, so adding an app to a stack needs
no change here.

Two alternatives were measured and rejected, and both rejections are stronger than
"it felt wrong":

- **A strategic-merge patch naming one app inside `spec.apps`.** Rejected because
  it was measured to be **destructive**. `spec.apps` is an atomic list with no
  merge key (ADR-0029 chose CEL uniqueness over `listType=map` precisely so
  declaration order stays load-bearing), so a patch listing only `checkout`
  **replaced the entire list** and silently deleted `ledger`. No error, no
  warning, a rendered manifest one app short. This is the same "atomic list is
  sent whole" semantics lesson 0003 §2.3 covered for server-side apply, showing up
  client-side in a completely different tool — which is the tell that it is a
  property of the *schema*, not of either tool.
- **A JSON6902 patch addressing `/spec/apps/0/image`.** Rejected not because it
  fails but because it works by *index*. ADR-0029 makes declaration order
  load-bearing (it decides which not-ready child the aggregate `Ready` message
  names first), so reordering the spec for a legitimate reason would silently
  start promoting the wrong app.

ADR-0032 turns both of those measurements into a **standing prohibition**: no
strategic-merge patch and no positional JSON6902 patch may target `spec.apps` or
`spec.messaging.topics`, in this tree or any future one. A measurement that stays
in a PR description is folklore; a measurement promoted to a prohibition is a
control.

### 2.3 Kustomize overlaying is not the thing ADR-0029 was watching for

ADR-0029 named a re-open trigger: *the first consumer that needs per-entry
patching of `spec.apps`.* An environment overlay that changes one app's image
looks exactly like that consumer, and ADR-0032 exists to argue that it is not.

The argument turns on **where the merge happens**. Kustomize renders
**client-side**, in the repo-server, into a complete document; Argo then applies
that whole object under one field manager. So the atomic list is always
transmitted whole and its order is exactly what the base declared. Nothing ever
sends a fragment of `spec.apps` at the API server and asks it to merge. The
`images:` transformer rewrites a value *in place* inside the rendered list — it
does not address, reorder, or reconstruct the list at all.

The trigger has not fired, and ADR-0029 stands as written. Writing that down
matters more than it looks: a re-open trigger that nobody ever formally evaluates
either gets tripped by accident or gets quietly forgotten, and both failures look
identical from outside.

### 2.4 The dev/stage asymmetry *is* the promotion boundary

`app-env-dev.yaml` has `syncPolicy.automated: {prune: true, selfHeal: true}`.
`app-env-stage.yaml` has no `automated` block at all. That single difference is
what makes promotion mean anything:

- **dev's contract is "main is what is running".** A merge to main lands in dev
  with no human in the loop, so the distance between repo and cluster is always
  zero. `prune: true` means an app deleted from `envs/dev` is deleted from the
  cluster — without it, dev accumulates resources no longer in git and stops being
  a truthful preview. `selfHeal: true` means a `kubectl edit` against `bosun-dev`
  is reverted, which is *deliberately hostile* to hand-editing: an operator bug
  reproduced by hand-patching a live object is a bug nobody can reproduce from the
  repo.
- **stage moves only when a human syncs it.** Between "commit the new tag into
  `envs/stage`" and "sync the Application", Argo reports stage `OutOfSync` — and
  that `OutOfSync` state **is the ready-to-promote signal, not a fault**. Nothing
  is pruned or self-healed in stage without someone asking, which is what an
  incident wants and the opposite of what dev wants.

Consistent with this, **dev is deliberately ahead of stage** in the committed
tree: `envs/dev` at `1.29-alpine`, base and `envs/stage` at `1.27-alpine`. A
higher tag in dev is the steady state, not drift. If both environments always held
the same tag there would be nothing left for a promotion to do.

The base's placeholder tag matching *stage* rather than dev is a small, good
choice: a base rendered on its own is then a plausible object rather than an
accidental preview of the newest build.

### 2.5 The render gate is its own target, on evidence

`make gitops-render` is a separate `make` target and a separate CI step,
deliberately **not** folded into `make test`. The deciding evidence is in this
repo, not in a principle:

```go
// internal/controller/managedapp_envtest_test.go:124-130
func run(m *testing.M) int {
	// setup-envtest exports KUBEBUILDER_ASSETS (see the Makefile's test target).
	// Without it there are no binaries to start, and the API-server-backed cases
	// skip instead of failing a plain `go test ./...`.
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return m.Run()
	}
```

That package's established idiom is **skip-not-fail**: with no control plane
available, `make test` still exits 0. Folding a kubectl-dependent render
assertion into that suite would hide the gate behind exactly that skip on any
machine without envtest assets — a gate that passes when it did not run. Second
reason, smaller but real: the repo has **zero `os/exec` usages**, so shelling out
from a Go test would introduce a new pattern for one assertion.

The script itself refuses to skip for the same reason, and says so:

```bash
# hack/gitops-render.sh:27
command -v kubectl >/dev/null || { echo 'gitops-render: kubectl not found on PATH' >&2; exit 1; }
```

*A missing tool is a failure, not a silently green "unable to check."* And roots
are **discovered** (`find config/gitops -name kustomization.yaml`) rather than
listed, so a new overlay is covered the moment it exists — with a guard that
finding zero roots is itself an error, since a moved or renamed tree would
otherwise report success for having checked nothing.

### 2.6 What the vendored Argo CRD actually proves

This is the one worth being precise about, because it is easy to overclaim.

`config/crd/vendor/argoproj.io_applications.yaml` (398 KB, verbatim) lets envtest
admit the three `Application` manifests with no Argo CD installed anywhere. The
test creates each one, then **reads it back** and asserts on the stored object.

The limit: **a CustomResourceDefinition prunes fields its schema does not define
rather than rejecting them.** So the test catches a *missing or misspelled field
Argo knows about* — the round-trip loses it and the assertion fails — and does
**not** catch a typo in a field Argo's schema has never heard of either. That is
the difference between "Argo will parse this" and "Argo will do what the comment
says", and the file's header comment states it in those words.

Pruning is also why the assertion has to be on the **read-back** object and not on
the parsed file. An `automated:` block that Argo's schema did not define would be
silently dropped: the manifest would *read* as automated and *behave* as manual,
and a test that asserted against the file bytes would agree with the manifest and
be wrong about the cluster.

The check that proves the test is not vacuous: flipping the dev/stage `automated`
expectations **in both directions** made both cases fail, and dev's failure
printed the real value read back off the API server. That readback in the failure
message is the evidence that the field survived pruning — an assertion that passes
because a field is absent and an assertion that passes because a field is present
and correct look identical from a green run.

---

## 3. Deep-dive: the defect, the machinery, and one Go idiom

### 3.1 The image name was data, and it got spliced into a pattern

This is the richest thing in the milestone and it is nine lines of awk.

`promote-image.sh` has to find the list entry whose name matches the image the
caller asked for. The pre-review version did what everyone does the first time:
built the match by **interpolating the caller's string into a regular
expression**, roughly `$0 ~ "…name:[[:space:]]+" img`. The shell variable is
substituted into awk's program text, awk compiles the result as an extended
regular expression, and every metacharacter in the image name becomes *syntax*.

Three measured consequences, in ascending order of how bad they are:

| Input | What the ERE means | Result |
|---|---|---|
| `ngin.x` | `.` matches any character | rewrote **both** `ngin.x` and `nginXx` |
| `nginXx` | — | the *other* entry above also matched it |
| `ngin[x` | unterminated bracket expression — behaviour is not defined by POSIX | matched the **`nginx`** entry, and **exited 0** |

The third row is the one that matters. Rows one and two are wrong *loudly*: two
entries change, the diff is two lines, a reviewer sees it. Row three is wrong
**silently** — the script rewrote a different image than the one named, printed
its success line, and returned 0. Nothing downstream distinguishes that from a
correct promotion.

It was invisible in this tree because both overlays list exactly one image, and
that image is `nginx`, which contains no metacharacter. The defect would have
become live the first time a **registry-qualified name** entered an overlay —
`ghcr.io/dz3ka/bosun` contains two dots — at which point `promote-image.sh` would
have started silently promoting the wrong workload.

The fix does not escape the input. It stops treating it as a pattern at all:

```awk
# hack/promote-image.sh:65-78
/^[[:space:]]*-[[:space:]]+name:[[:space:]]/ {
  name = $0
  sub(/^[[:space:]]*-[[:space:]]+name:[[:space:]]+/, "", name)
  sub(/[[:space:]]+$/, "", name)

  pending = (name == img)
  if (pending) found = 1
  print
  next
}
```

Read the shape rather than the syntax. The **pattern is a constant** — it
recognises "this line opens a list entry with a `name:` key", and it contains no
caller data. The two `sub()` calls strip the structural prefix and any trailing
whitespace, leaving the bare value. Then `name == img` is **string equality**.
There is no compilation step for an attacker (or a colleague with a registry
prefix) to reach.

The general rule, and it is the sentence to carry out of this milestone: **when
user data has to be matched against text, move the data out of the pattern and
into a comparison.** Escaping is the second-best answer — it works, but it puts
you in the business of knowing which dialect of regular expression your tool
compiled today, and POSIX ERE, gawk, mawk and BSD awk do not fully agree. This is
the same defect class as SQL injection and `printf(user_string)`: a value crosses
into a language it was never meant to be a program in. The generic fix is always
the same shape — parameterise, don't quote.

Worth noting *how* it was found: not by a test, but by a reviewer reading the
script and asking what happens if the argument contains a dot. Text manipulation
in shell has no type system to consult and — in this repo — no test harness at
all, so a read is the only control there is.

### 3.2 The rest of the awk program: a three-flag state machine and offset exit codes

```awk
# hack/promote-image.sh:79-90
pending && /^[[:space:]]*newTag:[[:space:]]*/ {
  match($0, /^[[:space:]]*/)
  printf "%snewTag: \"%s\"\n", substr($0, 1, RLENGTH), tag
  pending = 0
  rewritten = 1
  next
}
{ print }
END {
  if (!found)     exit 10
  if (!rewritten) exit 11
}
```

Five things in nine lines, each of which a first draft would get wrong:

**The `pending` flag is cleared by the *next entry*, not by end of file.** The
entry-opening rule at `:65` runs on every `- name:` line and reassigns `pending`
unconditionally. Without that, an entry that carries no `newTag:` would leave
`pending` set and leak the rewrite onto the *following* image's tag. The rewrite
window opens at a matching name and closes at the next entry boundary or at the
first `newTag:`, whichever comes first.

**Uninitialised awk variables are the empty string, which is falsy and numerically
zero.** `found`, `rewritten` and `pending` are never declared or initialised, and
`if (!found)` in `END` is correct on a file where the entry-opening rule never
matched. This is awk's version of Go's zero values, and it is the one language
feature here that a Go programmer will read correctly by instinct.

**`match()` plus `RLENGTH` preserves the existing indentation.** `match` sets the
globals `RSTART`/`RLENGTH` as a side effect, and `substr($0, 1, RLENGTH)` is
therefore exactly the leading whitespace of the line being replaced. The rewrite
is a **one-line diff**, not a re-indentation — which is what makes step 2 of the
README procedure ("read the diff; it must be exactly one line") a usable review
gate.

**The tag is re-quoted on the way out.** `printf ... \"%s\"` is deliberate: an
unquoted `1.29` is a YAML **float**, and `1.29-alpine` is one careless edit away
from being one. Both overlay files carry a comment saying to keep the shape for
this reason.

**The exit codes start at 10 so they cannot collide with awk's own.** awk exits 1
or 2 when *it* fails; if the script used `exit 1` for "image not listed", an awk
crash would be reported to the user as a confident diagnosis of the wrong problem.
`10` means "this overlay does not run that image" and `11` means "the promotion
surface is not the shape this script edits" — different mistakes, different fixes,
and a `*)` arm that says only "failed to rewrite" for everything else.

And the shell around it:

```bash
# hack/promote-image.sh:56-58, 91, 111-112
tmp="$(mktemp "${overlay}.XXXXXX")"
trap 'rm -f "${tmp}"' EXIT
chmod --reference="${overlay}" "${tmp}"
...
' "${overlay}" > "${tmp}" || awk_status=$?
...
mv "${tmp}" "${overlay}"
trap - EXIT
```

The temp file is created **in the same directory** as the target, so the `mv` is a
same-filesystem rename and therefore atomic — a failure at any point leaves the
overlay byte-identical rather than half-written. `chmod --reference` carries the
mode across, since `mktemp` creates `0600`. The `trap` cleans up on any exit path
and is then **disarmed** (`trap - EXIT`) after the rename, because at that point
`$tmp` names a path that no longer exists and, worse, a path that was just given
away. And `|| awk_status=$?` is mandatory under `set -e`: a non-zero awk would
otherwise kill the script before the `case` could translate 10 and 11 into
messages a human can act on.

### 3.3 The render gate's real assertion is a document count, not an exit status

```bash
# hack/gitops-render.sh:39-51
if ! rendered="$(kubectl kustomize "$root" 2>&1)"; then
  echo "gitops-render: render failed for ${root}" >&2
  echo "${rendered}" >&2
  exit 1
fi

docs="$(printf '%s\n' "${rendered}" | grep -c '^kind:' || true)"
if [[ "${docs}" -eq 0 ]]; then
  echo "gitops-render: ${root} rendered no documents (kustomization lists no resources?)" >&2
  exit 1
fi
```

The non-obvious fact this is built around: **`kubectl kustomize` exits 0 for a
kustomization that lists no resources at all.** An overlay whose `resources:` was
emptied or whose path was misspelled renders zero bytes and reports success. A
gate that only checked the exit status would pass a deployment that delivers
nothing — the worst possible false green, because "Argo synced successfully and
the namespace is empty" is a state nobody goes looking for.

Two shell details are load-bearing. `grep -c` **exits 1 when it matches nothing**,
which `set -e` would take as script failure — hence `|| true`, with a comment
explaining that the count, not the status, is what is being asked for. And the
render is captured with `2>&1` into a variable so that a kustomize error can be
echoed *after* the script's own diagnosis line, rather than interleaved with it.

Be honest about what `grep -c '^kind:'` is: a **heuristic**. It counts lines
beginning `kind:` at column zero, which is one per rendered document in practice
but is not a YAML parse. It is enough for "did this render anything at all" and it
is not a schema check — the schema check for the three `Application` files lives in
the Go test, and the CRs themselves are schema-checked by envtest in earlier
milestones.

### 3.4 The one Go idiom: a nil pointer as the third state

```go
// gitops_manifests_envtest_test.go:75-79
// nil means spec.syncPolicy.automated must be absent after the
// round-trip, which is a different object to Argo than an automated
// block whose flags are false: absent means nothing syncs without a
// human, false means Argo syncs and then neither prunes nor heals.
wantAutomated *automatedSync
```

```go
// :179-182
type automatedSync struct {
	prune    bool
	selfHeal bool
}
```

This is lesson 0003 §3.1's "unset is not zero" argument, arriving from a different
direction. The table needs to express three states — *absent*, *present with
`prune: true, selfHeal: true`*, and *present with both false* — and **no pair of
`bool` fields can do it**, because a Go struct's zero value is
`{false, false}` and is indistinguishable from "the caller said nothing". A
`*automatedSync` has a genuinely extra inhabitant, `nil`, and the comment spends
four lines saying which real-world fact that inhabitant denotes.

The assertion side has to be equally careful:

```go
// :193-205
automated, found, err := unstructured.NestedMap(obj.Object, "spec", "syncPolicy", "automated")
if err != nil { ... }

if want == nil {
	if found {
		t.Errorf("spec.syncPolicy.automated on the stored %s %q = %v, want it absent", ...)
	}
	return
}
```

`unstructured.NestedMap` returns **three** values — `value, found, err` — and all
three are distinct outcomes: the field is missing, the field is present but the
wrong type (an error), or the field is present and readable. A newcomer writing
`automated, _, _ := ...` and then checking `len(automated) == 0` would conflate
"absent" with "present and empty" and the stage assertion would pass against a
manifest that had silently sprouted `automated: {}` — which, to Argo, syncs on its
own. The comma-ok form carrying a real semantic distinction is a recurring theme
in this repo (lesson 0003 §3.5); this is its three-valued cousin.

Two smaller points from the same file that are worth stealing:

```go
// :140-144
t.Cleanup(func() {
	if err := c.Delete(ctx, app); err != nil && !apierrors.IsNotFound(err) {
```

The **outer** `ctx` is captured deliberately — a subtest's own `t.Context()` is
cancelled *before* its cleanups run, so a cleanup using it would fail with a
context error on every pass. And the cleanup **deletes** rather than tolerating an
already-existing object, with the reason written down: the name comes from the
manifest, so a `Create` that finds one there is either a re-run
(`go test -count=2`) or two manifests claiming the same object — and only deleting
between subtests keeps the second of those an error.

```go
// :66-68
// The expectations are restated here rather than read back out of the file:
// a test that derived them from the same bytes it is checking would pass
// against any path at all, including a promotion pointed at the wrong overlay.
```

The tautology guard. A test that computes its expectation from its input asserts
that the input equals itself. Every `wantSourcePath` in the table is a hand-typed
literal for that reason.

---

## 4. What would break

### 4.1 Failure modes this design handles

| Failure | What happens | Pinned by |
|---|---|---|
| An image name containing a regex metacharacter | Compared as a string; only the entry actually named is rewritten | `promote-image.sh:70-74` (the fix in §3.1) |
| A promotion naming an image the overlay does not run | awk exits 10, script exits 1 with "not listed in …", file unchanged | `:88`, `:95-98` |
| An entry with a `name:` but no `newTag:` | awk exits 11, a *different* message; no rewrite leaks onto the next entry | `:89`, `:99-102`, and the `pending` reset at `:74` |
| awk itself crashing | `*)` arm, generic message — never misreported as "image not listed" | `:103-106` |
| A promotion that renders broken YAML | `gitops-render.sh` is called *before* the success line, so stdout never reads green over a broken overlay | `:114-120` |
| Any failure mid-rewrite | `mktemp` + `trap` + same-directory `mv`; the overlay is byte-identical or fully rewritten | `:56-58`, `:111-112` |
| An overlay whose `resources:` was emptied | Zero documents, gate fails — not the exit-0 pass kustomize would give | `gitops-render.sh:47-51` |
| `kubectl` missing on the machine | Hard failure, never a silent skip | `gitops-render.sh:27` |
| A new overlay nobody remembered to register | Rendered anyway; roots are discovered by `find` | `gitops-render.sh:64-67` |
| The whole tree renamed or moved | Zero roots found is an error, not a pass | `gitops-render.sh:72-75` |
| A typo in a field Argo *does* define | Pruned on the round-trip; the read-back assertion fails | `gitops_manifests_envtest_test.go:151-153` |
| `automated:` accidentally added to stage | Stage's `wantAutomated: nil` case fails | `:112`, `assertAutomatedSync` at `:190` |
| An `automated` block whose flags are false | Distinguished from absence; both are asserted separately | `:198-211` |

### 4.2 What this does **not** prove, stated plainly

- **The live app-of-apps has never been run.** Neither kind nor Argo CD is
  installed on the dev host. The README procedure carries a warning box saying so.
  What *is* verified is the render (in CI) and the manifests' admission by a real
  API server (in envtest); the unproven mile is that a live Argo does with them
  what the comments claim.
- **CRD pruning caps the manifest test.** §2.6. A misspelt field Argo also does
  not define round-trips as absent-and-expected-absent, and nothing notices.
- **The render gate is not a schema check.** `grep -c '^kind:'` counts documents.
  A rendered `ManagedApp` with a nonsensical `spec` renders fine.
- **`hack/*.sh` has no test of its own.** The promotion script's behaviour is
  established by reading it. That is exactly why the §3.1 defect survived to
  review, and it is the honest gap in the milestone. The production-grade version
  is a `bats` suite (or a Go test using `os/exec`, which §2.5 explains this repo
  is not ready to introduce) with cases for a dotted name, a bracketed name, a
  missing image and a missing `newTag`.
- **Portability was not a goal and was not achieved.** `find -printf` and
  `chmod --reference` are GNU extensions; neither exists on stock macOS. CI is
  Linux, so this is a stated limitation rather than a bug, but it is the kind of
  thing that is invisible until a contributor on a Mac runs `make gitops-render`.

### 4.3 The bugs a newcomer would plausibly have written here

1. **Splicing the image name into the awk pattern.** The one that actually
   shipped to review. §3.1.
2. **Escaping the name instead of comparing it.** The plausible *fix* that is
   still wrong in kind — it makes correctness depend on knowing which awk dialect
   compiled the pattern.
3. **Checking only `kubectl kustomize`'s exit status.** Passes an overlay that
   delivers nothing. §3.3.
4. **Skipping the gate when `kubectl` is missing.** A gate that reports green for
   not having run is worse than no gate, because it produces a reviewer's
   confidence out of nothing.
5. **Folding the render into `make test`.** Hidden behind the suite's
   established skip-not-fail idiom on any machine without envtest assets. §2.5.
6. **A strategic-merge patch to change one app's image.** Silently deletes every
   other entry in `spec.apps`. §2.2 — and it produces a *green render*, so the
   gate does not catch it either; only reading the rendered output does.
7. **Asserting the `automated` block against the parsed file rather than the
   round-trip.** A field Argo's schema does not define is pruned, so the manifest
   reads automated and behaves manual. §2.6.
8. **Two `bool`s instead of a `*automatedSync`.** Cannot express "absent", so the
   stage case silently degrades into "present with both false" — which is a
   different and much less safe Argo behaviour. §3.4.
9. **`resources-finalizer` on the root Application**, copied from a tutorial.
   Deleting one Argo object then cascade-deletes every workload in every
   environment. §2.1.
10. **Writing the rewrite in place with `sed -i`.** No temp file, no atomic
    rename: an interrupted or failed edit leaves a half-written overlay in git.

---

## 5. Compared to what you know

**An app-of-apps is a root module of modules.** If you have used Terraform, the
root `Application` is a root module whose only contents are `module` blocks, and
the per-environment `Application`s are those modules. The analogy holds for the
"adding an environment is a file plus a line, not a remembered command" property.
It breaks on **direction**: Terraform pushes, and its state file is the record of
what it believes it did. Argo pulls and holds no such record — the desired state
is the repo, and the observed state is read live off the cluster on a loop. That
is the same level-triggered model lesson 0002 §2.2 argued for inside the operator,
applied one layer up: **Argo is a reconciler whose spec happens to be a git ref.**

**Kustomize is not a templating engine, and that is the point.** Helm renders text
and then parses it; kustomize parses YAML into a typed tree and applies
transformers to it. Nothing in `config/gitops` is a string substitution — which is
why §2.2's fieldSpec is necessary at all (kustomize needs to be *told* the path,
because it is manipulating a structure rather than a document) and why the
transformer's failure mode is a silent no-op rather than a syntax error. If you
have used JSON Patch or an AST codemod, that is the right mental model. If you
reach for Helm's `{{ .Values.image.tag }}` instinct here, you will look for a
templating hook that does not exist.

**The awk splice is SQL injection, exactly.** A caller-supplied value crosses into
a language it was never meant to be a program in, and the interpreter cannot tell
the difference between the data and the syntax because by the time it sees them
they are the same string. `PreparedStatement` is `name == img`. The reason this
one is easier to miss than SQL injection is that nobody thinks of an image name as
untrusted input — but "untrusted" is a red herring; the property that matters is
"contains characters the target language reserves", and `ghcr.io/...` does.

**Promotion by directory, not by branch.** If your last CD system used a
`stage`/`prod` branch per environment, note that this repo has one branch and two
directories. The trade: a directory layout makes "what differs between dev and
stage" a single `diff` of two files that always applies cleanly, where a
branch-per-environment makes it a merge that can conflict and can silently carry
along changes nobody meant to promote. The cost is that a promotion touches
`main`, so `main` must be protected.

**Where the model has no counterpart:** an `OutOfSync` status is a *first-class,
expected, desirable* state here. In most CD systems "deployed state differs from
declared state" is an alarm; in this design it is the promotion queue.

---

## 6. Gotchas & idioms

- **`kubectl kustomize` exits 0 on a kustomization that renders nothing.** Check
  the output, not the status.
- **`grep -c` exits 1 on zero matches**, which `set -e` treats as a failure. `||
  true` when the count is the answer.
- **A base's `configurations:` are inherited by every overlay built on it.**
  Declaring a fieldSpec once in the base is enough; repeating it per environment
  only creates copies to forget.
- **kustomize's `images:` transformer knows PodSpec-shaped kinds only.** Against a
  CRD it silently does nothing — no error to notice. A fieldSpec is the only way
  in, and `path: spec/apps[]/image` visits every list entry.
- **A strategic-merge patch against a list with no merge key replaces the whole
  list.** Silently. `spec.apps` is atomic by ADR-0029's design, so this is
  permanent, not a bug to fix.
- **An unquoted `1.29` in YAML is a float.** Quote every image tag; the promotion
  script re-quotes on rewrite for exactly this reason.
- **In Argo, an absent `syncPolicy.automated` and one with both flags `false` are
  different objects.** Absent means nothing syncs without a human; false means
  Argo syncs and then neither prunes nor heals.
- **`syncOptions` apply to manual syncs too.** `CreateNamespace=true` under a
  policy with no `automated` block says what a sync does *when one is requested*,
  not that one happens.
- **A CRD prunes unknown fields rather than rejecting them.** Any test of a
  third-party manifest must assert on the **read-back**, and its ceiling is "fields
  the schema defines".
- **Uninitialised awk variables are `""`, which is falsy and numerically 0.** The
  `END`-block flag check relies on it.
- **`match()` sets `RSTART`/`RLENGTH` as a side effect.** `substr($0, 1, RLENGTH)`
  after matching `^[[:space:]]*` is the idiom for preserving indentation.
- **Custom exit codes should start above the tool's own.** awk uses 1 and 2; a
  script that overloads 1 turns a crash into a confident wrong diagnosis.
- **`mktemp` in the target's own directory + `mv` = atomic replace.** Across
  filesystems it is a copy and is not atomic. `chmod --reference` restores the mode
  `mktemp`'s `0600` would otherwise leave.
- **Disarm the `EXIT` trap after a successful rename** (`trap - EXIT`), or the
  cleanup fires on a path that has been given away.
- **`find -printf` and `chmod --reference` are GNU-only.** Fine on CI Linux,
  broken on stock macOS.
- **A subtest's `t.Context()` is cancelled before its cleanups run.** Capture the
  outer context in `t.Cleanup`.
- **`unstructured.Nested*` returns `value, found, err`** — three outcomes, and
  collapsing `found` into a zero-value check loses the distinction the test exists
  to make.
- **A `*struct` in a table-driven test's expectation adds exactly one inhabitant:
  "the caller said nothing".** Two `bool`s cannot express it.

---

## 7. Check yourself

1. Restore the pre-fix awk (splice `img` into the pattern) and run
   `hack/promote-image.sh stage 'ngin[x' 1.30-alpine`. Predict, before running it:
   which line changes, what the script prints, and what it exits with. Then say why
   the exit status is the part that makes this a *silent* defect rather than a
   loud one, and name one other place in this repo where "wrong and exit 0" would
   be similarly invisible.

2. Empty the `resources:` list in `config/gitops/envs/dev/kustomization.yaml` and
   run `make gitops-render`. Which of the four roots fail, which pass, and why does
   the `argocd/apps` root's result not change? Now do it with `kubectl kustomize
   config/gitops/envs/dev` directly and explain what `echo $?` shows.

3. Replace the `images:` transformer with a strategic-merge patch in
   `envs/stage` that sets `spec.apps[0].image`. Render the overlay. What is in the
   output, what is missing from it, and — the important half — does
   `make gitops-render` still pass? What does your answer say about the class of
   bug a render gate can and cannot catch?

4. Add `syncPolicy: {automated: {prune: false, selfHeal: false}}` to
   `app-env-stage.yaml`. Which assertion in `gitops_manifests_envtest_test.go`
   fails, and what would the operational consequence have been if `wantAutomated`
   were two `bool` fields instead of a `*automatedSync`?

5. Delete the `configurations:` block from `config/gitops/base/kustomization.yaml`
   and render `envs/dev`. What is the image tag in the output? Does anything fail?
   Then say which of the milestone's verification surfaces — the render gate, the
   envtest manifest test, CI — would have caught it, and what the gap tells you
   about testing a *transformer* as opposed to testing a *value*.

<details>
<summary>Answers</summary>

**1.** `ngin[x` is an unterminated bracket expression; POSIX does not define the
behaviour, and as measured it matched the `nginx` entry. So the `newTag` under
`- name: nginx` is rewritten to `1.30-alpine`, the script prints
`promote-image: …/stage/kustomization.yaml now runs ngin[x:1.30-alpine`, the
render succeeds (the file is valid YAML with a valid tag), and it **exits 0**. The
exit status is what makes it silent: every automated consumer — CI, a wrapper
script, a human reading the last line — treats 0 as "the thing I asked for
happened", and here the thing that happened was a *different* promotion. The
matching case elsewhere in the repo is `gitops-render.sh`'s document count:
`kubectl kustomize` exits 0 for a kustomization that lists no resources, which is
the same "wrong and exit 0" shape, which is why `:47-51` exists.

**2.** Only `config/gitops/envs/dev` fails, with "rendered no documents". `base`
still lists its two resources, `envs/stage` still points at `base`, and
`argocd/apps` is an entirely separate root listing two `Application` files — none
of them reads dev's `resources:`. Run directly, `kubectl kustomize
config/gitops/envs/dev` prints nothing and `echo $?` shows **0**: the empty render
is not an error to kustomize, which is precisely the hole the document count
fills.

**3.** The output contains `spec.apps` with **one** entry — `checkout`, at the
patched image — and `ledger` is gone entirely. `spec.apps` is an atomic list with
no merge key, so the patch replaced it rather than merging into it. And
`make gitops-render` **still passes**: the root renders, and it renders a non-zero
number of documents. The lesson is the gate's scope — it proves *something*
rendered, not that the right thing rendered. Catching this needs either a
prohibition (which is what ADR-0032 is) or an assertion on rendered content, and
the milestone chose the prohibition because the assertion would have to enumerate
every field worth protecting.

**4.** `assertAutomatedSync`'s `want == nil` branch (`:198-204`) fails: `found` is
true, so it errors with the stored map printed. With two `bool` fields the
expectation for stage would be `{prune: false, selfHeal: false}`, the added block
would match it exactly, and the test would pass. The operational consequence:
`automated` with both flags false still means **Argo syncs stage on its own** — it
just does not prune or self-heal afterwards. Stage would silently start following
`main`, promotion would stop being a gate, and dev and stage would converge to the
same tag with nothing in the test suite objecting.

**5.** The rendered `ManagedApp` and `PaymentStack` come out at the **base's
placeholder `nginx:1.27-alpine`**, not dev's `1.29-alpine`. Nothing fails:
kustomize has no fieldSpec telling it where images live in these kinds, so the
transformer matches nothing and reports nothing — a silent no-op. The render gate
passes (four roots, documents produced). The envtest manifest test never sees it
(it reads the three `Application` files, not the rendered CRs). CI passes. So
**none** of the three catches it, and the gap generalises: every surface here
asserts on a *value that is present*, and a transformer's failure mode is a value
that was *never rewritten* — which looks exactly like a value that was never meant
to change. Testing a transformer requires rendering and asserting the difference
between two roots, which is the test this milestone does not have and the honest
next thing to add.

</details>

---

## 8. Further reading

- [Kustomize: the `images` transformer and `configurations` field](https://kubectl.docs.kubernetes.io/references/kustomize/kustomization/images/)
  — the built-in image paths §2.2 works around, and the fieldSpec mechanism that
  extends them to custom resources.
- [Argo CD: Cluster Bootstrapping (the app-of-apps pattern)](https://argo-cd.readthedocs.io/en/stable/operator-manual/cluster-bootstrapping/)
  — the root-Application pattern §2.1 implements, including the
  `resources-finalizer` annotation and its cascade semantics.
- [Argo CD: Automated Sync Policy](https://argo-cd.readthedocs.io/en/stable/user-guide/auto_sync/)
  — `prune` and `selfHeal`, and why absent is not the same as false (§2.4, §3.4).
- [Kubernetes docs: Field pruning in CustomResourceDefinitions](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#field-pruning)
  — the behaviour that caps what §2.6's envtest can prove.
- [GNU Awk manual: Computed (dynamic) regexps](https://www.gnu.org/software/gawk/manual/html_node/Computed-Regexps.html)
  — the exact hazard §3.1 is about, described by the tool's own authors.

---

## Related decisions

The three ADRs this milestone produced map onto §2:

[ADR-0030](../adr/0030-app-of-apps-manages-custom-resources-not-the-operator.md)
(the app-of-apps delivers per-environment custom resources, and deliberately not
the operator — §2.1) ·
[ADR-0031](../adr/0031-promotion-rewrites-workload-images-via-an-images-transformer.md)
(promotion rewrites workload images through an `images:` transformer over a CRD
fieldSpec — §2.2, §2.5) ·
[ADR-0032](../adr/0032-adr-0029-holds-and-atomic-lists-are-not-patched.md)
(ADR-0029's re-open trigger has not fired, and atomic lists may not be patched per
entry — §2.3)

The prior art this builds on:

[ADR-0006](../adr/0006-out-of-cluster-run-target-no-rbac-markers.md) (the
out-of-cluster run target — **not superseded**; §2.1 is the milestone declining to
trip its named trigger) ·
[ADR-0023](../adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
(vendored third-party CRDs outside the overlay — extended here with Argo's
`Application`, on the same terms) ·
[ADR-0029](../adr/0029-name-uniqueness-by-cel-not-listtype-map.md) (uniqueness by
CEL because declaration order is load-bearing — the constraint that rules out both
of §2.2's rejected patch strategies) ·
[Lesson 0003](0003-m2-server-side-apply-and-what-a-field-manager-owns.md) §2.3
(atomic lists are sent whole — the same schema property, showing up client-side in
kustomize) and §3.1 (unset vs zero, of which §3.4's `*automatedSync` is the
test-fixture form) ·
[Lesson 0005](0005-m3b-composing-kinds-you-have-no-types-for.md) §2.3 (the
vendoring rules this milestone's third CRD follows) and §4.2 (why a green suite
plus a reasoned ADR can still miss a defect — §3.1 is another instance, found by a
read rather than by a test)
