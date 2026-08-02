# Lesson 0009: A pure render, and the directory above you that is not yours

- **Milestone:** M5b — the CI half of PRD F7. A reusable `workflow_call` workflow
  templates a `PreviewEnvironment` per pull request and applies it to a cluster,
  backed by `internal/preview` (a cluster-free rendering package), a second
  `package main` under `cmd/preview-manifest`, two shell entrypoints, and a live
  kind end-to-end proof of the TTL and the adoption refusal M5a could only assert
  in envtest.
- **Language:** Go 1.26, apimachinery serializers, `flag`. ~1,000 new lines of Go
  (452 of package, 137 of command, 588 of test), ~570 lines of bash, 184 lines of
  reusable workflow, plus 112 lines of new envtest.
- **Reading order:** `internal/preview/name.go` in full first — it is 117 lines
  and it is the only pure function in this repository whose *length* is a
  contract → then `manifest.go`, top to bottom, because its constant block is
  four design decisions written as five numbers → then
  `cmd/preview-manifest/main.go`, which is what a thin `main` looks like when the
  package under it is doing the work → then
  `.github/workflows/preview-environment.yml:71-102`, thirty lines of comment
  over two `actions/checkout` steps, which is the security-relevant half of the
  milestone → then `hack/preview-e2e.sh`, skimming the assertions and reading the
  `cleanup` trap closely.

**Three ideas, and only the first is about Go the language.**

The first: *a render is a pure function and a cluster write is not, so they live
in different packages and the dependency runs one way.* `internal/preview` takes
a file path and a struct of flags and returns bytes. It cannot apply anything. It
does not know a cluster exists. That is what makes every rule in it — the name
budget, the TTL range, the image-override matching — testable in microseconds
with no control plane, and it is why the milestone's hardest correctness argument
(§2.2) could be settled by reading arithmetic rather than by running a cluster.

The second, and the one worth the most: *trust is a property of the filesystem
layout, not of an environment variable.* The first cut of the workflow checked
untrusted pull-request code into the workspace root and bosun into a nested
directory. The `go` tool searches **parent** directories for a `go.work`, so a
pull request committing one at the root gets arbitrary code execution in a step
holding a live `KUBECONFIG`. This was reproduced end to end, not theorised. §2.6
and §3.7 are that finding, its fix, and why the fix is two layers and not one.

The third: *each test tier proves what the tier below structurally cannot.* Unit
tests prove what `Build` put in a struct. Envtest proves an API server admits it —
schema, pruning, defaulting — which no unit test can observe. A live kind cluster
proves a deadline elapses on a wall clock, which no envtest can observe because
its clock is a field a test writes. §2.7.

---

## 1. What we built

`internal/preview` is a rendering package with two halves. `name.go` derives the
object name from a pull request's identity —
`trunc(slug(repo), 30) + "-" + sha256hex(repo)[:8] + "-pr-" + N` — and nothing
else. `manifest.go` loads a checked-in `PaymentStack` manifest as the template,
deep-copies it, rewrites its image tags from `name=tag` flags, wraps it in a
`PreviewEnvironment` with two annotations, and serialises it to YAML. The package
imports this module's API types, apimachinery and the standard library. There is
no client, no config, no reconciler, and no way for it to touch a cluster by
accident.

`cmd/preview-manifest` is the command around it: flags in, one YAML document on
stdout, diagnostics on stderr, and no logic of its own beyond one range check the
package cannot make on its behalf. `hack/preview-up.sh` pipes that stdout into
`kubectl apply -f - -o name`, reads the object back, and prints the name.
`.github/workflows/preview-environment.yml` is a **reusable** workflow — another
repository's pull-request job calls it with a PR number, a head SHA, a template
path, a namespace, a TTL and a comma-separated image list, plus a `kubeconfig`
secret — and its only real step runs `hack/preview-up.sh` unchanged. A human
reproducing a preview runs the same bytes CI runs, which is the only arrangement
in which the reproduction stays honest.

Two new tiers of evidence come with it. `internal/controller/previewenvironment_envtest_test.go:1136-1246`
renders from the *same* sample file CI points `--template` at, creates it against
a real API server, and asserts on the **read-back**: annotations survive, the
`ttlMinutes` the render deliberately left unset comes back as the CRD's 60, an
`nginx=` override reached both apps that share that image, and the template's
omitted `replicas`/`port` were defaulted by the schema rather than invented by
the renderer. `hack/preview-e2e.sh` creates its own kind cluster, runs the manager
out-of-cluster against it, waits out a real three-minute TTL, and then proves the
M5a adoption refusal by planting a foreign `PaymentStack` at the derived child
name and checking its `.spec` and `.ownerReferences` are byte-identical
afterwards. Both scenarios were run; the second was run again with the guard
branch deleted, and failed, which is what makes it a test rather than a
description.

---

## 2. The design decision

### 2.1 A pure package behind a thin `main`, and which way the arrow points

The problem: CI has to produce a `PreviewEnvironment` document. It needs the
CRD's Go types (so a field typo is a compile error rather than a server
rejection), the same defaults the operator understands, and a name the operator's
child-naming rule can live inside. All of that is knowledge the operator already
has. The tempting move is to put the render where the knowledge is.

It went the other way. `internal/preview` imports `api/v1alpha1` and nothing of
`internal/controller`; the operator imports `internal/preview` **not at all**.
The dependency arrow runs from the render to the API types, and stops.

Two alternatives lost, for different reasons.

**Render inside the operator, behind a subcommand of the manager binary
(`manager preview-manifest ...`).** Attractive: one binary, one place to look. It
loses on what it drags along. The manager's `main` calls
`ctrl.GetConfigOrDie()`, builds a `Manager`, and links the whole of
controller-runtime; a subcommand of it inherits that import graph whether it uses
it or not, and "this code cannot reach a cluster" stops being a fact you can
check by reading the imports. It also loses on the CI shape: the render is
useful in a pipeline with no cluster at all (a fork PR, a dry-run job), and a
binary whose `main` dies without a kubeconfig cannot be used there.

**Render in bash with `yq`, or as a Helm chart, or a `kustomize` overlay.** This
is what most teams do and it is genuinely cheaper on day one. It loses here on
the same axis lesson 0006 lost an `awk` expression on: a template language has no
type checker and no test framework worth the name. The name budget (§2.2) is
arithmetic over five constants, the image override is a match against a parsed
reference, and the TTL bound must agree with a `+kubebuilder:validation:Maximum`
marker — three rules that are one unit test each in Go and three unverifiable
comments in YAML. There is also a concrete precedent: `hack/promote-image.sh`
already got this wrong once with an image name spliced into a regex.

The package sits under `internal/`, which in Go is a **compiler-enforced**
visibility rule, not a convention: a package path containing an `internal`
element is importable only by code rooted at that element's parent. Nothing
outside `github.com/dz3ka/bosun` can import `internal/preview`, so the exported
surface (`Name`, `LoadTemplate`, `Build`, `Encode`, `Options`) is exported for
`cmd/` and for tests, and carries no compatibility promise to anyone else.

One nuance worth noticing, because the package doc's claim reads stronger than it
is. `internal/controller`'s envtest **does** import `internal/preview`
(`previewenvironment_envtest_test.go:45`). That file declares
`package controller_test` — an *external test package*, a separate compilation
unit that the non-test build never links. The production import graph is
unchanged, and the test gets to import both sides of a boundary that the packages
themselves must not couple. That is the whole reason external test packages exist
in Go, and §3.8 comes back to it.

### 2.2 A name that fits, and a docstring made true by bounding its input

`Name` has to be three things at once: **stable** (the same PR renders the same
name on every push, so the apply is an update rather than a new environment per
commit — which is why the head SHA is deliberately *not* in it), **injective
enough** (two pull requests must never share an environment), and **short**.

Short is the interesting one, and it is short by a chain of three budgets. A
Kubernetes **label value** stops at 63 characters. The M5a controller derives its
child stack's name as `<env.Name> + "--stack"` and writes that into a label
value. So the environment's own name has 63 − 7 = **56** characters to spend, and
`name_test.go:15` encodes exactly that: `const nameBudget = 63 - len("--stack")`.

The docstring at `name.go:58-62` states the arithmetic:

> The longest name this can produce is 30+1+8+4+7 = 50.

A review round found that sentence was only *conditionally* true. Slug 30, dash
1, digest 8, `-pr-` 4 — those are structural. The 7 is the number of **digits in
the pull request number**, and nothing in the code bounded it. `Name` is total: it
will happily render a 30-digit number.

The fix was `maxPullRequestNumber = 9999999` (`manifest.go:52-59`), validated in
`Options.validate` at `:213-215`. The alternative — reword the docstring to
describe the weaker guarantee ("the name is at most 43 + len(itoa(N))
characters") — was rejected, and the reasoning generalises well beyond this
repository: **when a documented invariant is not quite true, prefer constraining
the input over weakening the claim, if the constraint costs nothing.** A weaker
docstring is a fact nobody can use; a bounded input restores a fact every caller
can rely on, at the price of one `case` in a validation switch.

Be precise about what the bound actually buys, though, because the honest version
is more interesting than the marketing version. Solve for the digit count `d`:
the name is `43 + d` and the label value is `50 + d`, so the label breaks at
`d = 14`, not at `d = 8`. Bounding at seven digits is **not** the last line of
defence against an invalid label — it is a margin of six digits, and its real
justification is the second sentence of the constant's comment: *"No forge issues
a pull request number anywhere near this, which is the point: a value above it
did not come from a pull request."* It is a plausibility check on an input from a
CI runner's command line, which happens to make a piece of documented arithmetic
unconditional. Say that out loud, because a reader who works out the `d = 14` on
their own and finds the docstring implying otherwise will trust the next
docstring less.

There is a second honesty note on "injective". Eight hex characters is 32 bits of
digest. Two repositories in one organisation whose slugs truncate identically
*and* whose SHA-256 prefixes collide would share an environment. Accidentally,
that is a birthday problem at ~77,000 repositories; deliberately, a 2³² prefix
search is minutes on a laptop. `name.go:30-33` says this in as many words — *"the
digest is not a security boundary, only a tiebreaker"* — and it is correct not to
pretend otherwise: the thing standing between two pull requests and a shared
environment when the name collides is not the digest, it is M5a's adoption
refusal (ADR-0037), which is a contract rather than a probability. Lesson 0008
§2.6 made exactly this argument for the `--stack` suffix; this is the same
argument one level up.

### 2.3 Deep copy at the boundary, because the caller's template is the caller's

`Build` deep-copies its input before touching it (`manifest.go:156`):

```go
template := tmpl.DeepCopy()
if err := applyImageOverrides(template, o.Images); err != nil {
	return nil, err
}
```

The stated reason is that CI may render several environments from one
`LoadTemplate` call, and an override applied in place would leak from one render
into the next. The deeper reason is a rule about function boundaries: **a
function that takes a pointer and mutates through it must say so in its name or
its doc, and a function called `Build` says the opposite.** Go gives you no
`const` parameter and no borrow checker; `*PaymentStackSpec` is a mutable
reference and the only thing preventing surprise is the callee's discipline.

The alternative — document "Build consumes its template, pass a fresh one each
time" — pushes an invariant onto every future caller and is exactly the kind of
rule that survives review and dies in the second call site. Its cost here would
be a preview environment rendered with the *previous* pull request's image tag,
which is the same class of bug as the multi-line `images` truncation in §2.5: a
green pipeline reviewing somebody else's code.

`TestBuildDeepCopiesTheTemplate` (`manifest_test.go:168-185`) is a test whose
value is that it *cannot fail today* — it mutates the result five ways, including
through a pointer (`*env.Spec.Template.Database.StorageSize = "99Gi"`), and
asserts the input is unchanged. Lesson 0007 §3.4 called this pattern out; it is
the same one.

### 2.4 The same bound in three places, on purpose

`minTTLMinutes = 1` / `maxTTLMinutes = 10080` in `manifest.go:49-50` restate
`+kubebuilder:validation:Minimum=1` / `Maximum=10080` from
`api/v1alpha1/previewenvironment_types.go:28-30`. `defaultTTLMinutes = 60` in
`cmd/preview-manifest/main.go:33` restates `+kubebuilder:default=60`. Three
copies of two facts, and the code says why: this package never talks to an API
server, so an out-of-range TTL would otherwise travel through the render, through
the pipe, into `kubectl`, and fail at the server with the flag that caused it
long gone.

That is the right call and it has a real cost, which should be named: **nothing
tests that the copies agree.** The envtest at `:1206-1212` pins the *CRD's*
default by rendering with no TTL and reading 60 back, and the comment there is
careful to say the claim is about the render deferring, not about the number. But
`defaultTTLMinutes = 60` in `main.go` has no test at all — `cmd/preview-manifest`
has no test file — and if someone changed the marker to 90, `--help` would lie
and the CLI would keep pinning 60 explicitly, silently disagreeing with the
schema it claims to defer to. A production-grade version would either generate
the constants from the markers or add a single test asserting
`defaultTTLMinutes == <the marker's value>` by decoding the generated CRD YAML,
which this repo already does elsewhere for the sample manifests. It is a
shortcut, and a cheap one to remove later.

### 2.5 Fail fast, twice, where silence would have been a green pipeline

Two failures in this milestone are the same failure wearing different clothes.

**An image override that matches nothing is an error** (`manifest.go:262-265`),
not a no-op. A no-op leaves the preview running whatever tag the template
named — mainline's image, reviewed as if it were the branch's.

**A multi-line `images` input is a hard failure** (`preview-environment.yml:142-145`).
This one was a live bug found in review. The expansion is
`IFS=',' read -ra image_list <<<"${IMAGES}"`, and `read` consumes **one line**: a
caller writing the input as a YAML block scalar would have had every override
after the first silently dropped, the job would have reported success, and the
preview would have run a stale image. The fix refuses the input rather than
accepting a fraction of it, and the justification is that the documented grammar
is comma-separated — a multi-line value is not a degraded form of that grammar,
it is a different one.

The alternative in both cases is "be liberal in what you accept". That maxim is
about protocol *robustness* — tolerating a peer's harmless variation — and it is
routinely misapplied to inputs whose misreading changes what you deploy. The test
is simple: if accepting the malformed input produces a *plausible but wrong*
result, refuse it; if it produces an obviously broken one, tolerance is cheap.
Both cases here produce plausible-and-wrong.

### 2.6 The workspace layout is the security boundary (ADR-0043/0044)

This is the part to remember.

The first cut of the reusable workflow checked the **calling pull request** into
the workspace root and bosun into a nested `.bosun`, then ran
`go run ./cmd/preview-manifest` from `.bosun`. That layout is exploitable, and
the review round reproduced the exploit end to end.

The mechanism is a documented feature of the Go tool: **the `go` command searches
the current directory and its parents for a file named `go.work`.** If it finds
one, workspace mode is on and that file — not the module's `go.mod` — decides
which code is built, including any `replace` directives. So a pull request that
commits a root-level `go.work` containing

```
go 1.26
use ./.bosun
replace some.dependency/pkg => ./evil
```

causes `go run` to build bosun's command against attacker-supplied source. It
does not even need to reach `main`: Go runs every linked package's `init()`
functions before `main` starts, so a package-level `func init()` in the replaced
dependency is code execution. The reproduction used exactly that — a marker-
writing `init()` — and recorded the damning detail in ADR-0044: **without the
guard the marker file was written and the script still exited 0.** The step in
question holds `KUBECONFIG` for a live cluster in its environment and sits next
to a `.git/config` that `actions/checkout` populates with a `GITHUB_TOKEN` by
default.

The fix is a **layout**, and only secondarily a variable.

*Layer one (ADR-0043):* invert the checkouts. bosun takes the workspace root; the
caller goes to `path: .caller`. The invariant is stated as the ADR's title —
untrusted content is never an *ancestor* of bosun's module root — so there is no
directory the attacker controls for the upward search to find. Three details fall
out of it and each is load-bearing:

- **The failure mode inverts.** `actions/checkout` clears its destination before
  fetching, and only the root checkout can clear anything of the other's. Swap
  the two steps and bosun's checkout wipes the caller's tree, the template is not
  found, and the job fails loudly — where the old layout would have quietly
  regressed to the vulnerable arrangement. A safety property whose violation is
  *noisy* is worth several whose violation is silent.
- **The leading dot in `.caller` is deliberate.** `go help packages` excludes
  path elements beginning with `.` or `_` from package patterns, so a `./...`
  added to this job by a future maintainer cannot compile the pull request's
  code by accident.
- **`persist-credentials: false` on both checkouts**, so the token is not sitting
  in either tree for anything that does reach the filesystem.

*Layer two (ADR-0044):* `export GOWORK=off` in `hack/preview-up.sh:35-43` — in
the **script**, not in the workflow YAML. The placement is the decision. The
script is the single render path: CI calls it, a human reproducing a preview
calls it, and the kind e2e calls it, so the guard holds for all three rather than
for the one caller that happened to be audited.

`GOWORK=off` alone was rejected on three counts, all worth internalising: the
destination directory would still be attacker-populated, so one environment
variable would be the entirety of the defence; the safety property would reduce
to "the order of steps in a YAML file", which no test can guard and nothing fails
when it is disturbed; and **the set of files Go searches ancestors for is a
moving target** (`go.work` arrived in 1.18, workspace vendoring in 1.22), so
naming one file is a patch against one release rather than a posture. Conversely,
relying on the layout alone was rejected because it is one YAML edit from being
untrue and does nothing for the local render path, where a stray workspace file
is a reproducibility bug regardless of trust. Neither layer is offered as
sufficient; that is what defence in depth means when it is real rather than
decorative.

### 2.7 Three tiers, each proving what the tier below cannot (ADR-0042)

M5a shipped the TTL, the self-delete and the adoption refusal with envtest as
their only evidence, and envtest cannot reach either claim. It starts no
kube-controller-manager, so every child status is a value a test wrote; and the
clock is an injected `func() time.Time`, so a TTL "expiring" there is a function
call, not a minute passing.

- **Unit (`internal/preview/*_test.go`)** proves what `Build` put in a struct.
  Microseconds, no I/O beyond `os.ReadFile`. It cannot know whether an API server
  would accept that struct.
- **Envtest (`previewenvironment_envtest_test.go:1136`)** proves a real API
  server admits it. This is where the CRD schema — generated from markers in
  `api/v1alpha1` that the rendering package never reads, with neither side
  failing to compile when they drift — meets the document. Crucially **the
  read-back is the assertion, not the `Create`**: a CRD prunes fields it does not
  define rather than objecting, so what the render actually delivered is only
  visible in what the server kept.
- **Live kind (`hack/preview-e2e.sh`)** proves a deadline elapses on a wall clock
  and that a controller running as a real process, against a real watch stream,
  deletes its own object. It waits out a genuine three-minute TTL. That is a
  knowing, scoped exception to this repo's "no wall-clock sleeps in tests" rule:
  a fake clock cannot prove that a deadline fires in a real cluster, which is the
  entire reason the tier exists.

The CI wiring has a decision in it too. GitHub has no per-job `paths:` filter,
and putting one on the workflow's `on:` would filter `build-test` and `lint` as
well — worse, a filtered job that never runs leaves a required status check
permanently unsatisfied under branch protection. So the job **always starts** and
decides in a **fail-closed first step** (`ci.yml`): it diffs the PR against its
base and skips the cluster only when nothing but documentation changed; a
comparison that errors fails the job, and one that reports no changed files at
all is treated as broken and runs the proof anyway. The general shape — *a filter
that fails towards doing the work* — is the right default for any check whose
absence is indistinguishable from a pass.

---

## 3. Go deep-dive

### 3.1 `slugify`: a one-pass collapse, and why byte-slicing is safe afterwards

```go
func slugify(s string) string {
	var slug strings.Builder
	slug.Grow(len(s))

	pendingSeparator := false

	for _, r := range strings.ToLower(s) {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			pendingSeparator = true

			continue
		}

		if pendingSeparator && slug.Len() > 0 {
			slug.WriteByte('-')
		}

		pendingSeparator = false

		slug.WriteRune(r)
	}

	return slug.String()
}
```

Line by line, because five separate Go facts are doing work here.

**`var slug strings.Builder`** — no constructor, no `new`. `strings.Builder`'s
zero value is ready to use, which is the Go idiom lesson 0001 met with
`SchemeBuilder` and you will meet again with `sync.Mutex` and `bytes.Buffer`. A
`Builder` accumulates into a `[]byte` and hands it to `String()` with an
**unsafe no-copy conversion**; that is why it is faster than `s += x` in a loop,
which allocates a new string per concatenation. It is also why a `Builder` must
not be copied after first use — it contains a self-pointer for copy detection and
will panic if you copy it. Here it never escapes the function.

**`slug.Grow(len(s))`** — one allocation instead of a doubling sequence. `len(s)`
on a string is its **byte** length, and the slug is never longer than its input in
bytes, so this is an exact upper bound.

**`for _, r := range strings.ToLower(s)`** — ranging a string yields
`(byteIndex, rune)` pairs, decoding UTF-8 as it goes; `r` is a `rune`, i.e.
`int32`, i.e. a Unicode code point. The byte index is discarded. Note what this
means: `for i := 0; i < len(s); i++ { s[i] }` would give you `byte`s, and the two
loops are genuinely different — the first sees `é` once, the second sees it as
two bytes. Here the difference is invisible in the output, because both bytes of
a multi-byte rune are non-alphanumeric and the collapsing rule turns any run of
them into a single dash. That is a nice property to have noticed and a dangerous
one to rely on without saying so.

(`strings.ToLower` is Unicode simple case folding and not locale-aware — Turkish
dotted `İ` folds to `i` plus a combining mark, and the mark becomes a separator.
Harmless here; a landmine in anything doing case-insensitive comparison of user
identifiers.)

**The pending-separator trick** is the reason the function is one pass. Rather
than emitting a dash when a separator is seen and cleaning up afterwards, it
*remembers* that a separator is owed and emits it only when the next kept
character arrives. Runs collapse for free (the flag is already true), leading
separators are dropped for free (`slug.Len() > 0` is false), and trailing
separators are dropped for free (the loop ends with the flag still true and
nothing left to emit). The alternative — map every character then post-process
with `regexp.MustCompile("-+").ReplaceAllString` and two `TrimPrefix`/`TrimSuffix`
calls — is three passes and a regexp for something a boolean handles.

Why does collapsing matter enough to be the function's documented centre? Because
`--` is **reserved**: ADR-0024/0037 parse derived child names at the doubled
dash, and a `--` inside an environment's name would make `<env>--stack`
ambiguous. `name_test.go:106-109` asserts `!strings.Contains(got, "--")` on every
case.

**`WriteByte('-')` vs `WriteRune(r)`** — `WriteByte` takes a `byte` and appends
one byte; `WriteRune` takes a `rune` and appends its UTF-8 encoding, 1 to 4
bytes. Both are correct here and `WriteRune` is the honest choice for a value
that came out of a rune-ranging loop, even though the guard above it means `r` is
always ASCII and always encodes to one byte.

That last fact is what makes `name.go:75` safe:

```go
slug = strings.TrimRight(slug[:maxSlugLength], "-")
```

**`slug[:30]` slices bytes, not characters.** On an arbitrary UTF-8 string that
can cut a rune in half and produce invalid UTF-8. It is correct here only because
`slugify` guarantees the output is ASCII `[a-z0-9-]`, where byte count equals
character count. If you ever loosen `slugify` to keep non-ASCII letters, this
line becomes a bug, and it will not be a compile error or a panic — it will be a
mangled name that `IsDNS1123Subdomain` happens to reject a layer away. The
`TrimRight` after the cut handles the other truncation hazard: an object name may
not *end* in a dash, and cutting mid-string can leave one. Only the right end
needs it, because `slugify` never emits a leading dash — and `name_test.go:60-64`
has a case constructed specifically so the cut lands on a dash.

### 3.2 `sha256.Sum256` returns an array, and arrays are not slices

```go
digest := sha256.Sum256([]byte(repository))

return slug + "-" + hex.EncodeToString(digest[:])[:digestLength] +
	pullRequestInfix + strconv.Itoa(pullRequest)
```

`sha256.Sum256` returns `[32]byte` — an **array**, a fixed-size value type. It is
not a slice, and the distinction is one of the first real Go/`C`-family
divergences a newcomer hits:

- An array's length is part of its **type**. `[32]byte` and `[64]byte` are
  unrelated types; a function taking `[32]byte` will not accept `[64]byte`.
- Assigning an array **copies all 32 bytes**. Assigning a slice copies a
  three-word header (pointer, length, capacity) and shares the backing array.
- `digest[:]` converts array to slice — it takes the address of `digest` and
  builds a header pointing at it.

That last point has a consequence people meet as a compile error:

```go
hex.EncodeToString(sha256.Sum256(b)[:])   // does NOT compile
```

Slicing requires the array to be **addressable**, and a function call's result is
not. You must land it in a variable (or take `(&x)[:]` where you have a pointer)
first — which is exactly why `digest` exists as a named local rather than being
inlined. There is no such restriction on slicing a *slice* result, because a
slice already carries a pointer, which is why the very next operation in the same
expression — `hex.EncodeToString(...)[:8]` on a `string` — is perfectly legal.

The other reason `digest` is a separate line: `sha256.Sum256` is the "give me the
whole digest at once" convenience over the streaming `hash.Hash` interface
(`New()` / `Write` / `Sum(nil)`). For a repository name, streaming buys nothing.
For anything you would `io.Copy` into, it is the wrong API.

Finally, `[:digestLength]` on the hex string is again a byte slice, safe because
hex output is ASCII by construction. Same argument as §3.1, same fragility if the
encoding ever changes (base64 is still ASCII; base58 of a Unicode alphabet would
not be).

### 3.3 A repeatable flag: `flag.Value`, method sets, and a named slice type

`flag` has no repeatable kind. Every built-in one **overwrites**, so
`--image a --image b` under `flag.String` keeps `b` and silently renders a
preview running one of the two images the pipeline just built. The fix is the
`flag.Value` interface:

```go
type imageList []string

func (l *imageList) String() string { return strings.Join(*l, ",") }

func (l *imageList) Set(value string) error {
	*l = append(*l, value)

	return nil
}
```

registered with

```go
var images imageList
flag.Var(&images, "image", "...")
```

Five things to extract.

**`type imageList []string` is a defined type, not an alias.** It has `[]string`
as its underlying type but is a distinct type with its own method set. This is
the standard Go move for "I need methods on a slice" — `sort.StringSlice` is the
canonical example — and it is available precisely because Go lets you define
methods on any named type in your own package, not just structs.

**The methods are on `*imageList`, and `Set` has to be.** `Set` mutates the slice
header (append may reallocate and always changes the length), so it needs a
pointer receiver; `*l = append(*l, value)` dereferences and assigns the new header
back through the pointer. A value receiver would append to a copy and discard it —
one of the two or three genuinely silent bugs Go still permits, and one `go vet`
will not catch.

**Method sets are why `flag.Var(&images, ...)` takes an address.** Go's rule: the
method set of `*T` contains methods declared with receiver `T` *or* `*T`; the
method set of `T` contains only those declared with receiver `T`. `Set` is
declared on `*imageList`, so `imageList` does not satisfy `flag.Value` and
`*imageList` does. Pass `images` instead of `&images` and you get a compile error
naming the missing method — this is the same rule lesson 0008 §3.3 met with
`metav1.Object`, and it is the single most common "but it has the method"
confusion in Go.

**Satisfaction is implicit.** Nothing in `imageList`'s declaration mentions
`flag.Value`. The compiler checks the method set at the assignment — here, at the
`flag.Var(&images, ...)` call, where `&images` is assigned to the interface
parameter. That is Go's structural typing, and it is what makes "accept
interfaces, return structs" workable: the interface belongs to the consumer.

**`String()` has a documented trap.** The `flag` package's own docs warn that it
"may call the String method with a zero-valued receiver, such as a nil pointer" —
`PrintDefaults` determines whether a flag's default is the zero value by
constructing a fresh value via reflection and calling `String()` on it. Here that
is safe by a hair: reflection produces a *non-nil* `*imageList` pointing at a nil
slice, `*l` is a nil slice, and `strings.Join(nil, ",")` is `""`. Had `imageList`
been a struct pointer type dereferenced in `String()`, the same machinery would
panic while printing `--help`.

One more assignability note, easy to miss at `main.go:101`:

```go
Images: images,   // imageList assigned to a []string field
```

No conversion needed. Go's assignability rule: `V` is assignable to `T` if they
have identical underlying types and **at least one of them is not a named type**.
`[]string` is a type literal (unnamed), so `imageList` → `[]string` is fine — and
so is the reverse. Two *named* types with the same underlying type would require
an explicit conversion.

And `flag.Parse` stops at the first non-flag argument, leaving the rest
unparsed — which is why `main.go:74-76` refuses `flag.NArg() > 0`. Without it, a
stray word in the middle of a CI invocation drops every flag after it and
surfaces much later as `pull request number 0 is not positive`.

### 3.4 Integer conversions truncate silently — the round-trip check

```go
if int(int32(*ttlMinutes)) != *ttlMinutes {
	return fmt.Errorf("a TTL of %d minutes is not a whole number of minutes this can carry", *ttlMinutes)
}
```

`flag.Int` gives a `*int`, which on any platform you will run this on is 64-bit.
`Options.TTLMinutes` is `int32`, because that is what the CRD field is. **Go's
conversion between integer types is a truncation with no check and no panic** —
`int32(4294967296)` is `0`, quietly. And `0` is exactly the value `Build` reads as
"the caller passed no TTL", so a nonsense flag would have rendered a document
with the CRD's default silently substituted.

The idiom for detecting this is the round trip: convert down, convert back, and
compare with the original. It is the same trick you would use for a `float64` →
`int64` narrowing, and it is worth having in your fingers because Go gives you
nothing else — there is no checked-conversion helper in the standard library, no
`try_into()` returning a `Result` as in Rust, and no overflow exception.

The placement is a design point in miniature. The comment at `main.go:78-84` says
this check is *"the one thing internal/preview cannot check on our behalf"* —
because by the time the value crosses the package boundary it is already an
`int32` and the damage is done — while the range that is actually *about* TTLs
(the CRD's 1–10080) stays in `Build`, where it belongs. Validate representational
limits at the point of conversion; validate semantic limits at the point of
meaning.

### 3.5 `for i := range` versus `for _, v := range`, and what the deep copy bought

```go
for i := range template.Apps {
	if imageName(template.Apps[i].Image) != override.name {
		continue
	}

	template.Apps[i].Image = override.name + ":" + override.tag
	matched++
}
```

versus, twenty lines later:

```go
for _, app := range template.Apps {
	names = append(names, imageName(app.Image))
}
```

The difference is the classic Go newcomer bug, and this diff contains both forms
used correctly, which makes it a good place to fix the rule.

`PaymentStackApp` is a **struct**, and `Apps` is a `[]PaymentStackApp` — a slice
of values, not of pointers. `for _, app := range` **copies each element into
`app`**. Writing `app.Image = "..."` mutates the copy and the slice is unchanged;
the code compiles, the loop runs, `matched` increments, no test of the *matching*
logic notices, and the preview ships the template's original tag. So the mutating
loop indexes (`template.Apps[i].Image = ...`, which addresses the element in the
backing array) and the read-only loop takes the copy, which is idiomatic and
cheaper to read.

Two related facts worth pinning down while you are here:

- Since **Go 1.22** the loop variable is per-iteration rather than per-loop, which
  fixed the closure-capture bug (`go func() { use(app) }()` inside a range). It
  did **not** change the copy semantics: `app` is still a copy of the element.
  People conflate the two constantly.
- If `Apps` were `[]*PaymentStackApp`, `for _, app := range` would copy the
  *pointer*, and `app.Image = ...` would mutate the pointee. Which is why "range
  gives you a copy" is only half a rule — the useful form is "range copies the
  element, and what that costs you depends on whether the element is a value or a
  reference."

Now connect it back to §2.3. This loop mutates `template` **in place**, which is
safe only because `Build` handed it a `DeepCopy()`. Note also `manifest.go:175`:

```go
Spec: platformv1alpha1.PreviewEnvironmentSpec{
	Template: *template,
},
```

`*template` is a **shallow** struct copy: the new `PreviewEnvironmentSpec` shares
`Apps`' backing array and `Database.StorageSize`'s pointer with the deep copy.
That is fine — the deep copy is a fresh object nobody else holds, and `Build`
drops its own reference on return, so the aliasing is contained inside the
returned object. The rule to carry away: **struct assignment in Go is always
shallow**; a deep copy at the boundary and shallow copies inside it is a coherent
design, and it is only a bug when the deep copy is skipped.

### 3.6 `strings.Cut`, and a tagless switch whose case order is the fix order

```go
name, tag, separated := strings.Cut(entry, "=")
if !separated || name == "" || tag == "" {
	return nil, fmt.Errorf("image override %q is not a name=tag pair", entry)
}
```

`strings.Cut` (Go 1.18) returns `(before, after string, found bool)` and splits at
the **first** occurrence. It replaced a whole family of awkward
`strings.SplitN(s, "=", 2)` calls where you then had to check `len(parts) == 2`
and index carefully. The three-value return follows the same shape as the
comma-ok idiom — a value plus a boolean saying whether the value means anything —
though it is a plain multi-return, not the special form the compiler recognises
for map reads and type assertions.

"First occurrence" is a real decision: a tag containing `=` would be misparsed,
and a tag *cannot* contain `=` under the OCI reference grammar, so this is right.
Compare with `imageName` at `manifest.go:295-301`, which uses
`strings.LastIndex(image, ":")` — last occurrence, so a registry-qualified
`ghcr.io/dz3ka/ledger:1.4.0` keeps its registry and loses only its tag. Two
splitters, two directions, each chosen from the grammar rather than from habit.
(`imageName`'s honest limitation is in its own doc comment: `localhost:5000/app`
with no tag would be read as image name `localhost`. The template is a file this
repository owns, so the case is out of scope by construction — and saying so in
the comment is what makes it a scoping decision rather than a latent bug.)

Then validation:

```go
func (o Options) validate() error {
	switch {
	case !repositoryPattern.MatchString(o.Repository):
		return fmt.Errorf("repository %q is not an owner/name pair", o.Repository)
	case o.PullRequest <= 0:
		...
	case o.PullRequest > maxPullRequestNumber:
		...
	}

	return nil
}
```

A **tagless `switch`** is an if/else-if chain with better formatting: cases are
evaluated top to bottom, the first true one runs, and there is no fallthrough
unless you write `fallthrough`. Lesson 0008 §3.3 met the form where case *order*
encoded semantics because the predicates overlapped. Here the predicates are
disjoint, so order is not correctness — it is ergonomics, and the doc comment
says so: "the order is the order a caller would fix them in." That is a real
property for a CLI, where the user fixes one flag, re-runs, and hits the next
message.

The receiver is a **value** (`o Options`, not `*Options`). `Options` is six
fields, one of them a slice header; copying it is a handful of words and the
method mutates nothing. The Go rule of thumb — use a pointer receiver if you
mutate, if the struct is large, or if *any* method on the type needs a pointer
(for consistency of the method set) — points at a value receiver here on all
three counts.

### 3.7 The serializer, and a dependency decision hiding in an import

```go
func newCodec() (*json.Serializer, error) {
	scheme := runtime.NewScheme()
	if err := platformv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("registering the platform API types: %w", err)
	}

	return json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme, scheme, json.SerializerOptions{
		Yaml:   true,
		Pretty: false,
		Strict: true,
	}), nil
}
```

Note the import: `k8s.io/apimachinery/pkg/runtime/serializer/json`, aliased over
the standard library's `encoding/json` by name — it is a *Kubernetes* serializer
that happens to be spelled `json` and that emits YAML when told to. The two
`scheme` arguments are the **creater** and **typer**: the first turns an
`apiVersion`/`kind` pair into an empty Go object to decode into; the second
answers "what GVK is this object?" on the way out. A `*runtime.Scheme` implements
both, which is why the same value is passed twice.

`Strict: true` is the reason `LoadTemplate` rejects a template with `replicaCount`
where the type says `replicas` (`manifest_test.go:86-101`). Without it, unknown
fields are dropped and you get a half-populated spec that fails at the API server
with the file name long gone.

`codec.Decode(data, nil, nil)` returns `(runtime.Object, *schema.GroupVersionKind, error)`
— the two `nil`s are "no GVK hint" and "no object to decode into". The kind check
is then a comma-ok type assertion:

```go
stack, isStack := object.(*platformv1alpha1.PaymentStack)
if !isStack {
	return nil, fmt.Errorf("the stack template %s is a %s, want a %s", path, gvk.Kind, paymentStackKind)
}
```

The comma-ok form is mandatory here in the sense that matters: `object.(*T)`
without the second variable **panics** on a mismatch, and a user pointing
`--template` at the wrong file is not a programming error. Note the error message
uses `gvk.Kind` — the GVK the decoder returned — so the message names what the
file actually was.

And the function's doc comment carries a decision that has nothing to do with
serialization:

> It comes from apimachinery rather than a YAML library of its own on purpose.
> `sigs.k8s.io/yaml` is already in the module graph as an indirect dependency and
> importing it here would promote it to a direct one.

That is a real Go module mechanic. `go.mod` distinguishes direct requirements
from those marked `// indirect`, and `go mod tidy` recomputes the marking from
what your packages actually import. Importing `sigs.k8s.io/yaml` in
`internal/preview` promotes it: it becomes a dependency this repository has
chosen and must track, rather than one it inherits and can drop when its parent
drops it. The gain from going through apimachinery is that strict decoding comes
along free. (The manifest *test* does import `k8s.io/apimachinery/pkg/util/yaml`
for the round-trip check — a test-only import, still not a promotion of the
library the comment is about.)

### 3.8 The envtest tier: the read-back is the assertion

```go
if err := c.Create(ctx, env); err != nil {
	t.Fatalf("create the rendered PreviewEnvironment: %v", err)
}

stored := getPreviewEnvironment(ctx, t, namespace, env.Name)
```

The comment above the second line is the lesson: *"a CRD schema prunes what it
does not define rather than objecting, so what the render actually delivered is
only visible in what the API server kept."* This is a Kubernetes-specific
falsification rule with a general shape — **when the system under test silently
normalises your input, asserting on the input proves nothing.** The same rule
covers defaulting: `stored.Spec.TTLMinutes` is 60 not because `Build` wrote it
but because the CRD's `+kubebuilder:default=60` filled a field the render left
nil, and only a read-back can tell those two stories apart.

Three details of the test's construction are worth copying:

- It loads the **same file CI points `--template` at**
  (`config/samples/platform_v1alpha1_paymentstack.yaml`) rather than a fixture,
  so editing the sample into something the preview schema rejects fails here
  rather than in a downstream repository's pipeline.
- It asserts `Apps[1]`'s omitted `replicas`/`port` came back defaulted **and**
  that `Apps[0]`'s spelled-out port `80` is still `80` — the second assertion is
  what makes the first a *default* rather than a value written over everything.
  A defaulting test without that control passes on a schema that clobbers.
- The annotation keys are written as string literals rather than imported from
  the package that defines them, matching the house rule from earlier lessons: a
  test referencing the constant asserts a variable name, while a test spelling
  out `platform.bosun.dev/head-sha` asserts the string a human reads out of
  `kubectl describe`.

And the file is `package controller_test`, an external test package, which is
what lets it import `internal/preview` and `internal/controller` at once without
creating a dependency between them in the real build. In Go, `foo_test` living in
the same directory as `foo` is the sanctioned way to write black-box tests: it
can only touch the exported surface, it can import anything (including packages
that import `foo`, which an in-package test could not, since that would be an
import cycle), and it links only into the test binary.

---

## 4. What would break

### 4.1 Failure modes this design handles

1. **A pull request pushing twice** — the name is a pure function of (repository,
   PR number), the head SHA is deliberately excluded, so the second apply updates
   one environment instead of accumulating one per commit.
2. **Two repositories whose slugs truncate identically** — the digest is taken
   over the raw repository string, so it still differs.
3. **A malformed flag from a CI runner** — refused at `Build`, with the value
   quoted, where the flag is still in view; not at the API server three layers
   later.
4. **A template with a misspelled field** — strict decoding refuses it and names
   the file, instead of producing a half-populated spec.
5. **An image override matching nothing** — a hard failure rather than a preview
   silently running mainline's image.
6. **A multi-line `images` input** — refused, rather than silently truncated to
   its first line by `read -ra`.
7. **A render that fails inside a pipeline** — `set -o pipefail` in
   `preview-up.sh` makes the render's status the pipeline's, so `kubectl` cannot
   report success on an empty document.
8. **A stray `go.work` above the checkout** — `GOWORK=off` for every render path,
   plus a layout in which no attacker-controlled directory is an ancestor.
9. **A future `./...` added to the preview job** — cannot reach `.caller`, because
   Go's package matcher ignores path elements beginning with `.`.
10. **A leaked kubeconfig** — written from an env var (never interpolated into a
    `run:` line where `set -x` would echo it), created at `0600` before it has
    contents, removed in an `if: always()` step.
11. **A hung kind cluster in CI** — `timeout-minutes: 30` instead of GitHub's
    six-hour default; `kind create --wait 120s` turns a control plane that never
    comes up into a failure at the point of creation.
12. **A stale manager holding the e2e's ports** — a pre-flight TCP connect on both
    the probe and metrics addresses, because a `go run` killed earlier leaves its
    compiled child behind.
13. **An e2e that dies mid-run** — the `EXIT` trap captures `$?` first, deletes
    the cluster, dumps the last 40 lines of the manager log on failure, and
    re-raises the original status, so a failed assertion cannot be masked by a
    successful cleanup command.

### 4.2 What this does not prove

- **The `.caller` path join is exercised nowhere.** `hack/preview-e2e.sh` renders
  with `GITHUB_WORKSPACE="${PWD}"` and *no* `.caller` segment, because locally
  bosun and the "caller" are one tree. The CI and local render paths therefore
  differ by exactly one path element, and a bug living in that join is invisible
  to the e2e. ADR-0043 names this cost explicitly rather than hiding it.
- **`defaultTTLMinutes = 60` in `cmd/preview-manifest` is unguarded** (§2.4). No
  test ties it to the CRD marker.
- **Nothing enforces `Name`'s length budget at `Name`.** The bound lives in
  `Build.validate`, one layer up from the docstring that depends on it. A future
  caller inside the package that calls `Name` directly gets no check. The
  defensive alternative — `Name` returning `(string, error)`, or clamping — was
  not taken, and the reason it is defensible is that `internal/preview` is a
  four-function package with one call site; the reason to revisit it is the day
  there is a second.
- **The digest is not a security boundary.** §2.2. A deliberate 32-bit prefix
  collision is cheap; what stops it becoming a shared environment is ADR-0037's
  ownership check, not the name.
- **Fork pull requests are out of scope.** The workflow requires a `kubeconfig`
  secret, which GitHub does not expose to workflows triggered from forks. That is
  the correct failure (a fork must not get cluster credentials), but it means the
  feature serves same-repo branches only.
- **There is no teardown on PR close.** ADR-0040 defers it deliberately: the TTL
  is a guarantee the cluster keeps on its own, and a close-the-PR workflow is a
  best-effort second one that fails exactly where the apply already fails.
- **The e2e's stack never becomes Ready**, by design — only bosun's CRDs are
  installed, so the stack's CloudNativePG and Redpanda children have nowhere to
  go. The script asserts `Progressing=True` / `Ready=False`, which is a weaker
  statement about the environment than a converged run would be.

### 4.3 The bugs a newcomer to Go would plausibly have written here

1. `for _, app := range template.Apps { app.Image = ... }` — mutating a copy. The
   loop runs, `matched` increments, the image never changes. §3.5.
2. `hex.EncodeToString(sha256.Sum256(b)[:])` — does not compile (unaddressable
   array). Recoverable, but only if you know *why*. §3.2.
3. Treating `sha256.Sum256`'s result as a slice and passing it where `[]byte` is
   wanted — type error, same root cause.
4. `flag.String("image", ...)` for a repeatable flag — last one wins, silently.
   §3.3.
5. `func (l imageList) Set(...)` with a value receiver — appends to a copy;
   compiles; the flag collects nothing.
6. `flag.Var(images, ...)` instead of `&images` — compile error about the missing
   method, mystifying until you know the method-set rule.
7. Dereferencing in `String()` without considering that `flag` may call it on a
   zero-valued receiver. §3.3.
8. `int32(*ttlMinutes)` with no round-trip check — `4294967296` becomes `0`
   becomes "no TTL given" becomes the CRD's default. §3.4.
9. Skipping the `DeepCopy` in `Build` and mutating the caller's template — the
   second render in the same process gets the first one's image. §2.3.
10. Assuming `Spec: *template` is a deep copy because of the `*`. It is a shallow
    struct copy; the slice headers alias. §3.5.
11. `object.(*platformv1alpha1.PaymentStack)` without comma-ok — a panic on a
    user's wrong `--template`, instead of an error. §3.7.
12. Byte-slicing a string that might not be ASCII (`slug[:30]`) without the
    invariant that makes it safe — a cut rune, and an error message a long way
    from the cause. §3.1.
13. Emitting a dash per separator and cleaning up with a regexp afterwards —
    correct but three passes, and it is how a `--` slips into a name during a
    later edit.
14. Importing `sigs.k8s.io/yaml` because it is the obvious YAML library, quietly
    promoting an indirect dependency to a direct one. §3.7.
15. Putting `preview-manifest` in `cmd/` alongside the manager's `main.go` rather
    than in its own directory — two `package main` files in one directory do not
    compile, and `make build`'s `./cmd` would pick up whatever did.
16. Asserting on `env` rather than on the read-back in the envtest — proves the
    struct, proves nothing about the schema. §3.8.
17. Writing the defaulting assertion without the `Apps[0].Port == 80` control —
    passes on a schema that overwrites every port. §3.8.
18. Checking the caller's untrusted code out at the workspace root because it is
    the natural place for "the repository being built". §2.6.
19. Fixing that with `GOWORK=off` in the job's `env:` and considering it closed.
    §2.6.
20. Interpolating `${{ secrets.kubeconfig }}` directly into a `run:` line instead
    of passing it through `env:`.

---

## 5. Compared to what you know

**`internal/` is compiler-enforced package-private, and the enforcement is by
path.** Java's `package-private` and JPMS `exports`, C#'s `internal`, Rust's
`pub(crate)` — same intent. Where Go differs: the rule is purely lexical, applied
to *import paths* by the compiler, and it has no annotation. Any package whose
path contains an `internal` element is importable only from within the subtree
rooted at that element's parent. There is no way to grant an exception, which is
the good part.

**`cmd/` + `internal/` is hexagonal architecture with the ports left implicit.**
`internal/preview` is the domain, `cmd/preview-manifest` is the adapter, and the
"port" is just a function signature — there is no interface between them, because
there is one implementation and Go's culture is to add the interface at the
consumer when a second one appears. If you have written a Spring `@Service`
behind an interface with exactly one `@Component` implementing it, this is that
pattern with the ceremony deleted, and Go's implicit satisfaction is what makes
deleting it safe: introducing the interface later requires no change to the
implementing type.

**`flag.Value` is `argparse`'s `action='append'`, or Commander's collect
callback — except you supply the accumulator.** The Python and Node libraries
ship the repeatable behaviour; Go ships an interface and expects five lines. The
trade is the usual one: `flag` has no dependencies and no surprises, and you
write the five lines. (If you want subcommands, `--flag=value` clustering, or
POSIX short flags, `flag` is the wrong tool and `spf13/pflag` or `cobra` is what
the Kubernetes ecosystem uses — this command needs none of them.)

**The `go.work` ancestor search is Node's `node_modules` resolution, and the
analogy is uncomfortably exact.** Node walks *up* from the importing file looking
for `node_modules`; Go walks up from the working directory looking for `go.work`.
In both, **a directory above your project can change what your code is**, without
your project containing any trace of it. Anyone who has debugged a hoisted or
linked dependency resolving from a parent has felt the reproducibility half of
this. The security half is the same mechanism aimed at a CI runner, and the
mitigations rhyme: `npm ci --ignore-scripts` and `GOWORK=off` are both "stop
reading things I did not name", and neither is a substitute for not putting
untrusted content in the ancestry.

**Where the analogy breaks:** npm's lockfile pins *versions* while `go.work` can
redirect a module path to an arbitrary local *directory*, and Go runs `init()`
functions before `main`, so merely linking a replaced dependency executes it. The
Go case needs no install script and no postinstall hook. It needs one file in a
parent directory.

**Deep copy: Go has no `structuredClone`, no `Object.assign`, no `clone()`
convention.** `DeepCopy` methods here are *generated* by `controller-gen` from
the `+kubebuilder:object:root` markers, and that is idiomatic Kubernetes Go, not
idiomatic Go generally. Elsewhere you write it by hand or reach for
`encoding/gob` round-tripping. Compared with Java's `Cloneable` (broken by
design) or Python's `copy.deepcopy` (reflective, slow, works on anything),
generated deep copies are fast and exact and exist only for types someone
generated them for.

**Arrays vs slices maps onto Java's `int[]` vs `ArrayList<Integer>` only
loosely.** A Go array is a *value*: assigning copies it, and its length is part of
its type — closer to a C struct containing a fixed buffer, or to Rust's `[u8; 32]`
(where the same addressability distinction exists between `[u8; 32]` and
`&[u8]`). Java has no equivalent; every Java array is a reference.

**The three test tiers are the classic pyramid with a Kubernetes-shaped middle.**
Unit ≈ unit. Envtest ≈ Testcontainers against a real Postgres: a genuine server,
no application around it. The kind e2e ≈ a full staging deployment. What is
unusual is *why* the middle tier cannot do the top tier's job: not speed, but the
absence of a controller-manager and of a real clock. Envtest gives you the API
server and etcd and nothing that acts on them.

---

## 6. Gotchas & idioms

- **Ranging a string yields runes; indexing a string yields bytes.** `len(s)` is
  bytes. `s[:n]` cuts bytes and can split a rune — safe here only because
  `slugify` guarantees ASCII.
- **`strings.Builder`'s zero value is ready to use, and it must not be copied
  after first use** (it panics). `Grow` once when you know the bound.
- **A function call's result is not addressable**, so `f()[:]` on an
  array-returning function does not compile. Assign to a variable first.
- **Array assignment copies; slice assignment shares.** `[32]byte` and `[]byte`
  are different worlds, and `digest[:]` is the bridge.
- **`range` copies the element.** Index (`for i := range xs { xs[i].F = ... }`) to
  mutate. Go 1.22's per-iteration loop variable fixed closure capture, not this.
- **Struct assignment is shallow, always.** `*ptr` is a copy of the struct, not of
  what it points at.
- **Pointer receiver if you mutate**; and only `*T` satisfies an interface whose
  methods have pointer receivers — which is why `flag.Var(&images, ...)` takes an
  address.
- **A defined type over a slice (`type imageList []string`) is assignable to
  `[]string` without conversion**, because `[]string` is unnamed. Two *named*
  types with the same underlying type are not.
- **`flag` may call `String()` on a zero-valued receiver, including a nil
  pointer** — documented, and a panic waiting for anyone who dereferences
  unconditionally.
- **`flag.Parse` stops at the first non-flag argument.** Check `flag.NArg()` if
  stray arguments should be an error rather than a silent truncation of your flag
  set.
- **Integer conversions truncate silently.** `int(int32(x)) != x` is the check;
  there is no checked-conversion helper.
- **`strings.Cut` splits at the first occurrence and returns a `found` bool.**
  Prefer it to `SplitN` + length check. `strings.LastIndex` when the grammar says
  last.
- **A tagless `switch` is an ordered if/else-if with no fallthrough.** Use case
  order deliberately — for semantics when predicates overlap, for ergonomics when
  they do not.
- **A comma-ok type assertion is not optional when the input is user data**;
  the single-value form panics.
- **`runtime.Scheme` is passed twice to the serializer** because it is both the
  creater and the typer. `Strict: true` is what turns an unknown field into an
  error instead of silence.
- **Importing a package promotes it from `// indirect` to a direct requirement in
  `go.mod`.** That is a decision, not a formality.
- **`./cmd` and `./cmd/...` are different package patterns**, and path elements
  beginning with `.` or `_` are excluded from both — which is why `.caller` is
  spelled with a dot.
- **`go.work` is searched for in parent directories.** `go env GOWORK` tells you
  which one is in force; `GOWORK=off` disables the search.
- **`init()` runs before `main`**, in every linked package — which is why a
  replaced dependency is code execution and not merely a wrong build.
- **`package foo_test` in the same directory is an external test package**: it
  links only into the test binary, sees only the exported surface, and may import
  packages that import `foo`.

---

## 7. Check yourself

1. Work out, from `name.go`'s constants alone, the largest pull request number
   whose derived name still leaves `<name>--stack` inside a 63-character label
   value. Compare it with `maxPullRequestNumber = 9999999`. What is the constant
   actually for, and what would you change in the docstring — if anything — to
   make a reader arrive at your answer instead of at "seven digits is the
   breaking point"?

2. Change `applyImageOverrides`' loop to `for _, app := range template.Apps` and
   assign to `app.Image`. Before running: which of the eight tests in
   `manifest_test.go` fail, and which of the ones that touch image overrides
   **still pass**? Then explain why the envtest at `:1214` fails with a message
   about the *stored* object rather than about the render.

3. Delete `case o.PullRequest > maxPullRequestNumber` from `validate`. Which unit
   test fails? Now predict whether `TestNameFitsTheLabelBudgetAndIsAValidObjectName`
   fails as well, and say what that answer tells you about which test is guarding
   the label budget and which is guarding the *input*.

4. `flag.Var(&images, "image", ...)` — explain, in terms of method sets, exactly
   why `flag.Var(images, ...)` does not compile, and why the same program *would*
   compile if `String()` were the only method and it were declared on the value
   receiver. Then: what does `preview-manifest --help` print for the `-image`
   flag's default, and by what mechanism does the `flag` package obtain that
   string without an `imageList` instance of its own?

5. Reconstruct the exploit. In a scratch directory, describe (do not run) the
   files you would create to make `go run ./cmd/preview-manifest` execute code you
   control under the *original* layout, given that `actions/checkout` had put the
   pull request at the workspace root and bosun at `.bosun`. Name the exact Go
   mechanism that runs your code before `main` does. Then say which of the two
   defences — the checkout inversion or `GOWORK=off` — catches (a) a future
   maintainer swapping the two checkout steps, (b) a future Go release that reads
   some *other* ancestor file, and (c) a developer on their laptop with a
   `go.work` one directory up. Is there any cell in that table where both
   defences fire, and any where neither does?

<details>
<summary>Answers</summary>

**1.** The structural part of the name is 30 (slug) + 1 (dash) + 8 (digest) + 4
(`-pr-`) = 43, so the name is `43 + d` characters for a `d`-digit number and the
label value is `50 + d`. `50 + d ≤ 63` gives `d ≤ 13`: a **thirteen-digit** pull
request number still fits, and fourteen breaks. So `maxPullRequestNumber` is not
the last line of defence against an invalid label — it leaves six digits of
margin. Its real job is the second half of its own comment: a value above ten
million did not come from a forge, so it is an input-plausibility check that
*additionally* makes the docstring's `30+1+8+4+7 = 50` unconditionally true. The
docstring is not wrong, but it reads as though 7 were forced by the budget; the
honest edit is one clause — "the last term is seven because `Build` bounds the
number there, which is well inside the thirteen digits the budget would allow" —
so a reader who does the arithmetic finds the code and the comment agreeing.

**2.** `TestBuildAppliesImageOverridesByImageName` fails on its second and third
rows (the first row, "no overrides", passes — there is nothing to apply).
`TestBuildRewritesOnlyTheTagOfAQualifiedImage` fails.
`TestBuildRejectsMalformedOrUnmatchedImageOverrides` **still passes**, and that is
the instructive one: `matched++` is unaffected by mutating a copy, so every
match/no-match decision is still correct and only the write is lost — the error
paths are entirely blind to the bug. `TestBuildDeepCopiesTheTemplate` also still
passes, because it mutates `env` itself rather than relying on `Build` to mutate
anything. The envtest fails in the "the override reaches every app running that
image" subtest, reporting `stored.Spec.Template.Apps[i].Image =
"nginx:1.27-alpine", want "nginx:pr-42-..."` — it names the stored object because
that suite's discipline is to assert on the read-back (§3.8); the render's own
struct is never inspected there, so the message describes the symptom at the
cluster rather than the cause in `Build`.

**3.** `TestBuildRejectsMalformedOptions`' row "a pull request number too large
for the name budget" (`o.PullRequest = 12345678`) fails — it is the only test
that exercises the bound. `TestNameFitsTheLabelBudgetAndIsAValidObjectName` does
**not** fail, because `Name` is unchanged and its largest case is `1000000`, a
seven-digit number that fits comfortably. The split is the point: the name test
guards the *function's* budget for the inputs the system promises to hand it, and
the `Build` test guards the *promise*. Neither alone is sufficient, and a reader
who assumes the name test covers the bound would delete the `Build` case as
redundant.

**4.** `Set` is declared with receiver `*imageList`. Go's method-set rule: the
method set of `*T` includes methods with receiver `T` or `*T`; the method set of
`T` includes only those with receiver `T`. So `imageList` lacks `Set` and does not
satisfy `flag.Value`, while `*imageList` has both methods and does — hence
`&images`. If `String()` were the only required method and were declared on the
value receiver, both `imageList` and `*imageList` would satisfy the interface and
either would compile (it would also be useless, since nothing could collect
values). `--help` prints no default for `-image`: `PrintDefaults` calls
`isZeroValue`, which uses reflection to construct a fresh zero value of the flag
value's type — `reflect.New` on `imageList`, giving a non-nil `*imageList`
pointing at a nil slice — calls `String()` on it, gets `strings.Join(nil, ",")` =
`""`, concludes the current value equals the zero value, and omits the
`(default ...)` clause. That reflective call on a synthesised receiver is exactly
the case the `flag.Value` documentation warns about.

**5.** At the workspace root (the pull request's own tree) you commit a `go.work`
containing `use ./.bosun` and `replace <some module bosun imports> => ./evil`,
plus an `evil/go.mod` declaring that module path and an `evil/*.go` file with a
package-level `func init()`. When the job runs `go run ./cmd/preview-manifest`
from `.bosun`, the `go` tool walks up, finds the root `go.work`, honours the
`replace`, links your package, and **runs its `init()` before `main`** — the
mechanism is Go's package initialisation order, not anything about `main` itself.
The environment at that moment holds `KUBECONFIG` for a live cluster, and
`.git/config` in the same tree holds a `GITHUB_TOKEN` unless
`persist-credentials: false` was set.

The table: (a) a maintainer swapping the checkout steps is caught by **`GOWORK=off`
alone** — the layout defence is precisely what was disturbed, though note the swap
also makes the job fail loudly because the root checkout clears the other's tree,
so the failure is noisy rather than silent; (b) a future Go release reading some
other ancestor file is caught by **the layout alone** — `GOWORK=off` answers the
workspace search and nothing else, which is exactly what ADR-0044's re-open
trigger says; (c) a developer with a `go.work` one directory up is caught by
**`GOWORK=off` alone**, since the CI layout does not exist on a laptop — and this
is the case that is a reproducibility bug rather than a security one, which is
why ADR-0044 insists the line would be correct in a repository with no untrusted
input at all. Both fire on the original attack (an ancestor `go.work` in CI);
**neither** fires on, say, a malicious template file exploiting a parser bug in
`LoadTemplate`, or on a compromised dependency already in `go.sum` — which is the
useful reminder that these two layers cover one specific ancestry mechanism and
are not a general sandbox.

</details>

---

## 8. Further reading

- [Go Modules Reference: Workspaces](https://go.dev/ref/mod#workspaces) — the
  normative description of the upward `go.work` search, the `GOWORK` environment
  variable and what `off` means. §2.6 and §3.7 in one page.
- [`go help packages` / cmd/go: Package lists and patterns](https://pkg.go.dev/cmd/go#hdr-Package_lists_and_patterns)
  — the paragraph stating that directory and path elements beginning with `.` or
  `_` are ignored by package matching, which is the whole argument for `.caller`.
- [`flag.Value`](https://pkg.go.dev/flag#Value) — three sentences, including the
  warning that `String` may be called on a zero-valued receiver, and the
  `flag.Var` example that `imageList` is modelled on.
- [Go spec: Slice expressions](https://go.dev/ref/spec#Slice_expressions) — the
  addressability requirement for slicing an array, i.e. why
  `sha256.Sum256(b)[:]` does not compile. Pair it with
  [Method sets](https://go.dev/ref/spec#Method_sets) for §3.3.
- [GitHub Security Lab: Preventing pwn requests](https://securitylab.github.com/resources/github-actions-preventing-pwn-requests/)
  — the general shape of the class of bug §2.6 sits in: untrusted pull-request
  content meeting privileged workflow context.

---

## Related decisions

[ADR-0040](../adr/0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md)
(a preview is applied directly by CI and never committed to `config/gitops` — the
Argo `selfHeal`-versus-TTL loop that makes this the one object in the tree that
cannot go through git, and the deliberate deferral of a close-the-PR teardown) ·
[ADR-0041](../adr/0041-pull-request-identity-is-the-name-and-two-annotations.md)
(identity is derived into the name plus two annotations, and the CRD is not
touched — §2.2, including why a `pull-request` label was considered and cut) ·
[ADR-0042](../adr/0042-the-ttl-and-the-adoption-refusal-are-proven-on-a-live-cluster.md)
(two tiers of verification, the live kind run, the scoped suspension of the
no-sleeps rule, and the fail-closed CI path filter — §2.7) ·
[ADR-0043](../adr/0043-the-untrusted-checkout-is-never-an-ancestor-of-bosuns-module-root.md)
(the checkout inversion, the noisy failure mode, the leading dot — §2.6) ·
[ADR-0044](../adr/0044-the-render-disables-go-workspace-mode.md) (`GOWORK=off` in
the script rather than the YAML, and the reproduction that exited 0 — §2.6) ·
[ADR-0036](../adr/0036-inline-paymentstackspec-template-and-a-ttl-in-whole-minutes.md)
(the two-field spec and the pointer `ttlMinutes` — why `Build` leaves the field
nil rather than writing 60) ·
[ADR-0037](../adr/0037-the-preview-environments-stack-is-never-adopted.md) (the
adoption refusal — the contract that makes a name collision survivable, and
scenario (b) of the e2e) ·
[ADR-0031](../adr/0031-promotion-rewrites-workload-images-via-an-images-transformer.md)
(match by image name, not app name — the rule `applyImageOverrides` mirrors) ·
[ADR-0035](../adr/0035-a-deadline-is-a-timer-not-a-watch.md) (the injected clock,
and therefore the reason envtest cannot prove expiry) ·
[ADR-0023](../adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
(only bosun's CRDs are installed, which is why `Ready=False` is the e2e's expected
steady state) ·
[ADR-0006](../adr/0006-out-of-cluster-run-target-no-rbac-markers.md) (the manager
runs out-of-cluster, which is what lets the e2e run the same binary `make build`
produces)

The prior art these lessons build on:

[Lesson 0006](0006-m4a-delivery-as-data-and-the-name-that-became-a-pattern.md)
(the image name spliced into an `awk` regex — §2.1's argument against doing this
in a template language is that finding, generalised) ·
[Lesson 0007](0007-m4b-proving-an-absence.md) §3.4 (the test whose value is that
it *cannot* fail today — `TestBuildDeepCopiesTheTemplate` is the same pattern) ·
[Lesson 0008](0008-m5a-a-deadline-is-not-a-poll-and-a-name-is-not-a-guarantee.md)
§2.6 (a derived name buys disjointness, not a guarantee — §2.2 is that argument
applied to the *parent's* name, and the reason the eight-character digest is
allowed to be probabilistic) and §3.3 (the tagless switch and the method-set rule,
both of which recur here for different reasons)
