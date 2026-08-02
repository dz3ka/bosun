# Learning notes

Bosun is a Go-learning project as much as a portfolio one. Where
[`docs/adr/`](../adr/) records *what* was decided and why, these notes record
*what was learned building it* — the language mechanics behind the code, the
failure modes it avoids, and the bugs a newcomer to Go would plausibly have
written instead.

One note per milestone (or per non-trivial design decision that earns one).
Numbering is sequential at creation (`NNNN-kebab-title.md`). Unlike ADRs, these
are **not** immutable: a note may be corrected or extended if it turns out to be
wrong, since it documents understanding rather than a commitment.

Each note follows the same shape:

```markdown
1. What we built          — the feature, in plain language
2. The design decision    — the problem, the choice, the alternatives that lost
3. Language deep-dive     — the instructive snippets, line by line
4. What would break       — failure modes handled, and the bugs avoided
5. Compared to what you know — mapped onto Java/TypeScript/Python, and where that breaks
6. Gotchas & idioms       — the non-obvious stuff, only what this code touches
7. Check yourself         — exercises, answers in a collapsed block
8. Further reading        — authoritative sources
```

Notes cite real code as `file:line` against the commit that introduced them, so
a line reference may drift as the file changes; the surrounding quote is the
durable part.

## Index

| # | Title | Milestone | Concepts |
|---|-------|-----------|----------|
| [0001](0001-m0-api-machinery-and-what-tests-prove.md) | The API machinery, and what a test actually proves | M0 | `*int32` as a three-valued field · generated deepcopy & the `runtime.Object` contract · `SchemeBuilder` and pointer-receiver method values · `TestMain`/`os.Exit`/`defer` · typed clients vs `unstructured` · negative controls and false-green verification |
| [0002](0002-m1-level-triggered-reconciliation-and-fabricated-state.md) | Level-triggered reconciliation, and the limits of fabricated state | M1 | pure-function status derivation · the `Reconcile` error/`Result` contract as retry policy · `Owns()` level-triggering vs `RequeueAfter` · interface embedding & the decorator client · `CreateOrUpdate`'s mutate-closure contract and idempotent setters · `errors.Join`/`%w` · Deployment replica-count semantics and the maxSurge trap at one replica · envtest's ceiling and fabricated-state tests |
| [0003](0003-m2-server-side-apply-and-what-a-field-manager-owns.md) | Server-side apply, and what a field manager actually owns | M2 | typed apply configurations and pointer fields (unset vs zero) · the request body *as* the ownership claim · `listType=map` merge semantics · why `ForceOwnership` is scoped to conflicts · `$patch: replace` and `client.RawPatch` · the apply configuration as an in/out parameter · comma-ok carrying a real semantic distinction · the co-owned `managedFields` entry, read out of structured-merge-diff · negative controls on every new test |
| [0004](0004-m3a-finalizers-and-the-delete-that-waits.md) | Finalizers, and the delete that waits | M3a | single-pass teardown vs the two-pass wait · `NotFound` as success on every write · the removal `Update`'s outcome table and optimistic concurrency · a third write idiom (plain `Update` on metadata) and why the `ContainsFinalizer` guard is required · method calls on nil pointers (`(*metav1.Time).IsZero`) · closures, `errors.Join` and left-to-right operand evaluation · `%w` as a data structure (`errors.As` through wrapping) · non-blocking channel receive in tests · falsification by mutation over coverage |
| [0005](0005-m3b-composing-kinds-you-have-no-types-for.md) | Composing kinds you have no types for, and proving a name is unique | M3b | fixing at the layer where the invariant is provable (derived child names) · a two-mechanism contract split across a Go function and two CRD `Pattern` markers · unstructured server-side apply for kinds with no apply configuration · JSON-typed unstructured content (`int64`, `string(types.UID)`, `map[string]any`) and the `DeepCopyJSONValue` panic · `errors.Is` with a user-defined `Is` method (`meta.IsNoMatchError`) vs `errors.As` · two-phase ordered teardown superseding a prior ADR for one kind only · orphan reaping from an owner-UID-scoped list · CEL uniqueness vs `listType=map` when declaration order is load-bearing · per-iteration `for` variables since Go 1.22 · why a green suite and a reasoned ADR still missed a collision |
| [0006](0006-m4a-delivery-as-data-and-the-name-that-became-a-pattern.md) | Delivery as data, and the name that became a pattern | M4a | an image name spliced into an awk ERE (`ngin[x` rewrote `nginx` and exited 0) and why the fix is a string compare, not an escape · kustomize's `images:` transformer over a CRD fieldSpec, inherited from the base · a strategic-merge patch silently replacing an atomic list · ADR-0029's re-open trigger evaluated and held (client-side render, whole object, one field manager) · absent vs present-and-false `syncPolicy.automated`, and `*struct` as the third state in a test table · a render gate that counts documents because `kubectl kustomize` exits 0 on nothing · what a pruning CRD in envtest proves and does not · why the gate is its own target rather than folded into a skip-not-fail suite |
| [0007](0007-m4b-proving-an-absence.md) | Proving an absence, and the schema that has to be enforced for it to mean anything | M4b | what git holds is the deciding axis (references vs ciphertext that stays in history forever) · the auth mode selected by *omitting* two fields, and a review round that deleted a field to fix it · absence assertions are vacuous unless the schema defines the field and the server enforces it · the negative control (`apierrors.IsInvalid` on a two-provider `SecretStore`) that every other assertion rests on · `unstructured.NestedFieldNoCopy`'s three-valued return and when discarding `err` is the *correct* call · `os.ReadDir`'s documented sort making order-sensitive `slices.Equal` a strictly stronger guard than a directory walk · comma-ok type assertions over JSON-typed `[]any` · `t.Skip` reads as a pass, and a whole file gated on `KUBEBUILDER_ASSETS` |
| [0008](0008-m5a-a-deadline-is-not-a-poll-and-a-name-is-not-a-guarantee.md) | A deadline is not a poll, and a name is not a guarantee | M5a | a deadline vs a poll, and the only `RequeueAfter` in the operator · the clock as an injected `func() time.Time` because Go has no way to patch `time.Now` · method values capture their receiver at bind time (the value-receiver `fakeClock` that freezes and still compiles) · recompute-don't-stamp, and the TTL edit a stamped `expiresAt` gets wrong · delete-self at expiry so the finalizer path is reused rather than duplicated · a derived name buys disjointness, adoption refusal buys the guarantee — and both guards are deliberately the same function · `metav1.Object` as an accepted interface, method sets, and `GetControllerOf` returning nil · the tagless `switch` where case order is semantics · shallow struct copy vs `*DeepCopy()` · a `Result` returned beside an error is discarded · an absolute instant in a status message, because a countdown defeats the write-only-when-changed gate · proving a regression test by reverting the fix |
| [0009](0009-m5b-a-pure-render-and-a-hostile-ancestor.md) | A pure render, and the directory above you that is not yours | M5b | a cluster-free rendering package behind a thin `main`, and why the dependency arrow runs one way · a docstring made true by bounding its input (and the honest arithmetic: the label breaks at 13 digits, not 7) · the `go.work` ancestor hijack, reproduced end to end — untrusted checkout as an ancestor of a module root is code execution via `init()` · layout as the security boundary, with `GOWORK=off` as the second layer and neither offered as sufficient · `strings.Builder` and a one-pass separator collapse, and why byte-slicing the slug is safe · `sha256.Sum256` returns an array: addressability, `digest[:]`, and why the inline form will not compile · `flag.Value` for a repeatable flag — pointer receivers, method sets, and `String()` on a zero-valued receiver · silent integer truncation and the `int(int32(x)) != x` round trip · `for i := range` to mutate vs `for _, v := range` to read · the read-back *is* the assertion, because a CRD prunes and defaults rather than objecting · three tiers, each proving what the tier below structurally cannot |
