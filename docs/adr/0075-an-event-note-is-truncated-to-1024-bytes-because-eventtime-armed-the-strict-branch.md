# ADR-0075: An event note is truncated to 1024 bytes, because `EventTime` armed the strict branch

- **Status:** Accepted · closes a contract break introduced by [ADR-0072](0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md) · protects [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md)'s failure-path events
- **Date:** 2026-08-05
- **Deciders:** Bogdan Dzekic

## Context
**A field we did not set silently armed a validation branch and capped a contract we had already
promised.** This is the finding the review of
[ADR-0072](0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md)'s
migration turned up, and it is the reason that migration is not the no-op it appears to be.

The API server's `legacyValidateEvent` enters a strict branch **only when `EventTime` is
non-zero**. The deprecated `record.EventRecorder` set `FirstTimestamp`/`LastTimestamp` and left
`EventTime` zero, so the branch never ran and its limit was unreachable. The new
`events.EventRecorder` sets `EventTime` on every event. The branch now runs on every event bosun
emits, and it enforces **`message` ≤ 1024 bytes**.

The failure is silent to the reconciler by construction. `recordEvent`
(`client-go/tools/events/event_broadcaster.go:230`) treats a `*errors.StatusError` — which a `422
Invalid` is — as **non-retryable**: the event is abandoned on the *first* attempt, logging
`Server rejected event (will not retry!)` (`:268`, `:270`). The twelve-try jittered loop that logs
`Unable to write event (retry limit exceeded!)` (`:216`) is for **transport** errors only and never
runs here. Either way `Eventf` returns nothing, so the reconcile pass returns its error and
completes normally, and **no test can observe the loss**. The rejection *is* logged at Error level
to the manager's logger — the accurate framing is "silent to the reconciler and to every test",
not "silent" outright.

The concrete break is on the path
[ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md) built deliberately. A
`PaymentStack` admits up to ten apps (`maxItems: 10`). A teardown failing against several children
returns an `errors.Join`, which `paymentstack_controller.go` flattens into a single note — the
"one `Warning` from a single funnel" shape 0017 chose on purpose. Ten ordinary wrapped delete
errors at roughly 150 characters each clear 1024 bytes comfortably. **The event whose entire
purpose is to report multi-child failure became the one case it cannot report** — and every test
in the suite stayed green, because the suite exercises one or two children.

**Bytes, not runes — proved, not assumed.** `k8s.io/kubernetes` is not in this machine's module
cache, so the limit was established against the real envtest kube-apiserver rather than from
memory: 1024 two-byte runes (2048 bytes) rejected with `message: Too long: may not be more than
1024 bytes`; 1025 ASCII bytes rejected; exactly 1024 accepted and read back intact. That test —
`TestTheAPIServerRejectsAnEventNoteOverAThousandAndTwentyFourBytes` — is now in the suite, and it
constructs the `eventsv1.Event` directly rather than going through the recorder, because proving a
*drop* through the broadcaster means waiting out twelve jittered retries.

## Decision
**Every event note assembled from text bosun does not bound passes through `truncateEventNote`
before emission.** Defined once in `internal/controller/managedapp_objects.go`:

```go
const maxEventNoteBytes = 1024
const eventNoteTruncationMarker = " …(truncated)"
func truncateEventNote(note string) string
```

Three properties, in the order they matter:

1. **Under the limit, the note is returned byte-identical.** No marker, no copy, no reformatting.
   The overwhelming majority of events are unchanged, so the observable stream 0017 pins does not
   move for any event that fits.
2. **Over the limit, the cut lands on a rune boundary.** The index is walked back while
   `!utf8.RuneStart(...)`, so a multi-byte rune is never sliced into invalid UTF-8 — which would
   be a *second* validation failure and the same silent drop.
3. **The marker is counted inside the budget**, not appended to it. The cut is at
   `maxEventNoteBytes - len(marker)`, so the result is ≤ 1024 bytes including the marker.

**The error and the log lines are left untruncated. The event is the lossy channel; the log is
not.** An operator who needs all ten failures reads the controller log, which has always carried
them and now remains the only place that does.

**Applied at six sites, though only two meet the literal "unbounded join" criterion.**
`paymentstack_controller.go` (two sites) is the live defect above — a join over the spec's app
list. The other four (`managedapp_controller.go` ×2, `previewenvironment_controller.go` ×2) join
over fixed arity or are not joins at all today. The wider reading was accepted deliberately: each
of the four interpolates API-server text **bosun neither authors nor bounds** — a server-side-apply
conflict enumerates every conflicting field, and an admission webhook returns arbitrary prose — and
because property 1 makes under-limit notes byte-identical, the cost of covering them is zero.

Left unwrapped: the three `ensureFinalizer` sites (one `Update` error) and all seven non-error
sites (bounded format strings over names the API server itself length-caps).

## Alternatives considered
- **Truncate only the two provably-unbounded sites.** The minimal fix, and rejected on the
  asymmetry it leaves: the next site to interpolate a webhook's prose is unprotected, and nothing
  in the code says why two sites are wrapped and four are not. Property 1 makes the broader
  application free.
- **Truncate inside the recorder — a wrapper type implementing `events.EventRecorder`.** Rejected:
  it hides the lossiness at exactly the layer a reader is not looking at, and it would silently
  truncate the format-string sites too, where the fix is to bound the input rather than clip the
  output.
- **Cap the number of joined errors instead of the bytes** (`first 3 of 10 failures`). Attractive,
  and still wrong on its own — three SSA conflict messages can exceed 1024 bytes by themselves. It
  bounds the wrong quantity. A byte cap is the invariant the API server actually enforces.
- **Truncate the returned `error` as well, for symmetry.** Rejected firmly: the error propagates to
  the log and to the reconcile result, neither of which has a limit, and discarding diagnostics to
  match a display constraint is the inversion this ADR exists to prevent.
- **Runes, not bytes.** Rejected because it is wrong — established against a live API server, not
  argued.
- **Let the events drop.** Rejected: it is the status quo the review found, and its cost is that
  0017's most important failure event fails exactly when it is most needed.

## Consequences
The failure path 0017 built survives the migration in the one case that motivated it. A ten-child
teardown failure now emits a truncated note plus the full detail in the log, instead of emitting
nothing at all.

`TestTruncateEventNoteKeepsEveryNoteWithinTheAPIServersLimit` pins the three properties as unit
tests, and the envtest above pins the API server's actual limit — so if upstream moves the cap, a
test fails rather than events starting to disappear.

The standing cost: a seventh site added tomorrow will not be truncated unless someone remembers,
and nothing enforces the rule mechanically. The mitigation is the shape — an unbounded site is
always the one interpolating text from somewhere else, and `truncateEventNote` sits directly above
the `action` constants that every emission site already reads.

> **Re-open trigger:** the API server's limit moving, or a note that is *still* useless after
> truncation — ten SSA conflicts clipped at 1024 bytes shows roughly the first two. That would
> argue for summarising before truncating (`3 of 10 children failed; first: …`) rather than for
> raising the cap, which is not ours to raise.
