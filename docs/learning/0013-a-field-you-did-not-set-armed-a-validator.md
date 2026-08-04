# Lesson 0013: A field you did not set armed a validator

- **Milestone:** none — this is maintenance, and it is the most instructive
  maintenance the repo has had. The CI `lint` job had been **red on every push
  to `main` since M1**: staticcheck `SA1019` on `mgr.GetEventRecorderFor`, three
  times in `cmd/main.go`. Fixing it turned out not to be a rename. Changed:
  `cmd/main.go` (3 lines), the `Recorder` field type in all three reconcilers,
  **20** emission sites, one new pure function with **6** call sites, two new
  tests, and four test-helper signatures. 465 insertions, 73 deletions, no new
  files.
- **Language:** Go 1.26, controller-runtime v0.24.1, client-go v0.36.0,
  apimachinery v0.36.0. New imports that carry the whole lesson:
  `k8s.io/client-go/tools/events` (replacing `k8s.io/client-go/tools/record`),
  `unicode/utf8`, and `k8s.io/api/events/v1`.
- **Reading order:** the three new `const` blocks and `truncateEventNote` in
  `internal/controller/managedapp_objects.go:39-104` first — that is the whole
  finding in 65 lines → then any one emission site, e.g.
  `managedapp_controller.go:168-180`, to see the call shape → then
  `TestTheAPIServerRejectsAnEventNoteOverAThousandAndTwentyFourBytes` at
  `managedapp_envtest_test.go:3478`, which is where the number comes from → then
  `TestTruncateEventNoteKeepsEveryNoteWithinTheAPIServersLimit` at
  `managedapp_objects_test.go:1313` → then `waitForEventReason` at
  `managedapp_envtest_test.go:3435`, which changed from a wait into a wait *and
  a read* for one reason.

Line numbers are against the uncommitted tree at `8104701`+dirty. Locate by
symbol; the surrounding quote is the durable part.

---

**Three ideas, and the second one is the reason this lesson exists.**

The first: **a deprecation notice can be lying about the size of the change.**
`GetEventRecorderFor` → `GetEventRecorder` reads like a rename. It is not. The
two methods return **different interfaces** from different packages, describing
different API groups (`core/v1` vs `events.k8s.io/v1`), with different method
sets. `record.EventRecorder` has `Event`, `Eventf` and `AnnotatedEventf`;
`events.EventRecorder` has exactly one method, `Eventf`, with two more
parameters. Changing `cmd/main.go` alone does not compile, because the
`Recorder` field in three reconcilers is typed on the old interface. The
migration is 20 call sites wide, and the compiler is the only thing that tells
you so. §2.1, §3.1.

The second, and the one worth the lesson: **a field this code never sets, and
never even names, silently armed a validation branch in the API server and
capped a contract the repo had already promised.** The new recorder populates
`EventTime`; the deprecated one left it zero and populated
`FirstTimestamp`/`LastTimestamp` instead. The kube-apiserver's event validator
only enters its strict branch when `EventTime` is non-zero — and that branch
enforces `message` ≤ **1024 bytes**. Before the migration the limit was
unreachable. After it, it applies to every event bosun emits. And the failure is
invisible from the reconciler: the event is created on a goroutine the
reconciler does not own, the rejection never comes back, and the whole 380-test
suite — which asserts on a *fake* recorder — structurally cannot see it. §2.2,
§3.2.

The concrete break is exact and slightly grim. A `PaymentStack` may declare ten
apps (`maxItems: 10`). A teardown that fails against several of them returns an
`errors.Join`, flattened into a single event note. Ten ordinary wrapped delete
errors at ~150 bytes each are past 1024 bytes. **The event whose comment says it
exists to report multi-child failure would have become the one case it could not
report** — and only in the multi-child case, which is the case the one-failure
tests do not construct.

The third: **the number was proved, not read.** `k8s.io/kubernetes` is not in
this machine's module cache, so rather than restate a constant from memory the
limit was asserted against the real envtest kube-apiserver: 1024 two-byte runes
(2048 bytes) rejected, 1025 ASCII rejected, exactly 1024 accepted and read back
intact. That distinction — **bytes, not runes** — is the difference between a
truncation that works and one that passes its own unit tests while dropping half
the events it was written to save. §2.4, §3.4.

---

## 1. What we built

Nothing user-facing. Every event bosun emits still carries the same `reason`,
the same type, the same message text, hanging off the same object. That
invariance is the deliverable: [ADR-0017](../adr/0017-teardown-is-reported-with-events-not-only-logs.md)
pins the event stream as an **observable contract** — which object each event
attaches to, which reason it carries, which code paths emit at all — and a lint
fix is not allowed to renegotiate it.

Underneath, the API changed. All three reconcilers now hold
`Recorder events.EventRecorder` (`k8s.io/client-go/tools/events`) instead of
`record.EventRecorder` (`k8s.io/client-go/tools/record`), and all 20 emission
sites now call the single-method `Eventf`, naming an *action* and passing `nil`
for the *related* object. `cmd/main.go` calls `mgr.GetEventRecorder(name)`; no
broadcaster is constructed, started or stopped by bosun, because
controller-runtime's manager already builds and drives one.

And a new pure function, `truncateEventNote`, sits between six of those sites
and the recorder. It is 15 lines long, it returns any note that already fits
**byte-identical**, and it exists because of a limit that did not apply to this
code the day before.

Two ADRs record the decisions: [ADR-0072](../adr/0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md)
(migrate, don't suppress; the three observable deltas the migration could not
avoid) and [ADR-0073](../adr/0073-related-stays-nil-because-involvedobject-is-the-contract-0017-pins.md)
(`related` stays `nil` at all 20 sites).

---

## 2. The design decision

### 2.1 Migrate rather than suppress, and what that cost

The cheap fixes were on the table and were rejected by ruling:

| Option | Cost | Why it lost |
|---|---|---|
| `//nolint:staticcheck` ×3 | 3 lines | Turns the badge green and teaches nothing. Leaves the repo on an API that will eventually be *removed*, not merely scolded. |
| `SA1019` exclusion in `.golangci.yml` | 2 lines | Strictly worse: disables the rule for every *future* deprecation too, so the next one arrives silent. |
| Migrate `cmd/main.go` only | — | Does not compile. Listed because it is the shape the deprecation notice implies, and finding out otherwise is the actual content of this migration. |
| Build our own `events.NewBroadcaster` at start-up | ~20 lines + a `Stop` | Re-implements what controller-runtime already starts, and a broadcaster you construct is one you must also stop — a shutdown leak in exchange for nothing. |
| **Migrate all three reconcilers** | 465 lines | **Chosen.** |

The one worth dwelling on is the fourth. The instinct when swapping an event API
is "I now need to wire the new broadcaster." You do not, and the reason is worth
knowing because it is the same shape as a lot of controller-runtime: the
manager's recorder provider (`pkg/internal/recorder/recorder.go`) constructs
**both** broadcasters — deprecated and new — behind a single `sync.Once`, and
starts both the first time anybody asks for a recorder. `GetEventRecorder(name)`
hands back a `*lazyRecorder` that has not touched the broadcaster at all; the
broadcaster is built on the first `Eventf`. So the migration's start-up cost is
literally zero lines.

That laziness has a second consequence you get for free. The provider guards
each `Eventf` with `p.lock.RLock()` and a `p.stopped` check, so an event emitted
after the manager has shut down is dropped rather than written to a closed
channel. If you had hand-rolled the broadcaster, that race would have been yours
to lose.

**A note on the process failure, because it is the more transferable lesson.**
The lint job had been red for twelve pushes across four milestones. Two things
made that survivable: `GetEventRecorderFor` *works* (deprecation is not removal,
and every event ADR-0017 promises was being emitted the whole time), and a local
`golangci-lint` run reports `0 issues` off a **warm cache** while CI's cold cache
reports the failure. So the one check that would have contradicted the red badge
agreed with the developer instead. During this goal that same trap produced a
false GREEN from a sub-agent, and a later cold run caught a real `gofmt` issue a
warm run had hidden. The house rule now is `go tool golangci-lint cache clean`
before trusting any local lint result in this repo. **A check that has never been
green is not a check** — it is a decoration, which is the same failure mode
lesson 0012 found in a bash `for` loop.

### 2.2 The finding: a field you did not set changed the rules

Here is the whole thing in five steps.

1. `record.EventRecorder` (deprecated) built a `corev1.Event` with
   `FirstTimestamp` and `LastTimestamp` set and `EventTime` **zero**.
2. `events.EventRecorder` (new) builds an `eventsv1.Event` with `EventTime` set
   to `metav1.MicroTime{Time: time.Now()}` — unconditionally, in
   `recorderImpl.makeEvent`.
3. The kube-apiserver's event validation has two branches. The lenient one
   applies to a legacy event; the strict one applies when `EventTime` is
   non-zero. The strict branch enforces `len(message) <= 1024`. Go's `len`, so
   **bytes**.
4. Therefore: on the day of the migration, a limit that had been unreachable for
   the entire life of the project became live on every event bosun emits.
5. And there is no way to observe it from the reconciler. `Eventf` returns
   nothing. It spawns a goroutine. The rejection is handled inside client-go.

Step 5 is the part that makes this a *design* problem rather than a bug. Look at
the shape of the call:

```go
Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any)
```

No `error` return. There is nowhere for a failure to go, so the contract is
implicitly "this always succeeds" — and it does, from the caller's point of view,
regardless of what the API server thinks. The only correct response to an API
you cannot get a failure back from is to **make the failure impossible before you
call it**. That is what `truncateEventNote` is: not error handling, but a
precondition enforced at the last point where the process still has the
information.

**How the drop actually happens — and where the shipped comments overstate it.**
The code comments in the diff say the broadcaster "retries the create twelve
times on its own goroutine, logs `Unable to write event (retry limit exceeded!)`
and drops it." Read `recordEvent` in
`client-go/tools/events/event_broadcaster.go` and the real path is different, and
tighter:

```go
switch err.(type) {
case *restclient.RequestConstructionError:
    ...
    return nil, false
case *errors.StatusError:
    if errors.IsAlreadyExists(err) { ... }
    else {
        klog.FromContext(ctx).Error(err, "Server rejected event (will not retry!)", "event", event)
    }
    return nil, false
case *errors.UnexpectedObjectError:
default:
}
return nil, true
```

A 422 Invalid comes back from the typed client as a `*errors.StatusError`, which
hits the second case and returns `retry == false` — so the event is abandoned on
the **first** attempt, not the twelfth, and the log line is `Server rejected
event (will not retry!)`, not `retry limit exceeded`. The twelve-try loop with
jitter is for transport errors, where the server never answered.

The conclusion is unchanged and if anything sharper: the event is gone
immediately and the reconciler is never told. But the operational consequence
differs — anyone grepping the manager log for `retry limit exceeded` to diagnose
missing events would find nothing. Worth fixing in a follow-up; the comments are
right about the *outcome* and wrong about the *mechanism*, which is exactly the
kind of comment that costs an hour eighteen months from now.

One correction to "silent", too. The rejection **is** logged, at `Error` level,
to the manager's own logger — controller-runtime calls
`log.IntoContext(ctx, p.logger)` before `StartRecordingToSinkWithContext(ctx)`,
and `klog.FromContext` reads a `logr` out of the context via `logr.FromContext`,
so the two agree on the context key. So the accurate statement is: **silent to
the reconciler, silent to every test in this repo, and visible only as an error
line emitted by a client-go goroutine that no test asserts on.** That is quite
different from "invisible", and better to say precisely.

### 2.3 Truncate at six sites, not two

The literal criterion — "a note built from an unbounded `errors.Join`" — matches
exactly two sites: `ManagedAppReconciler`'s `ensureOwnedObjects` funnel (four
observability applies) and `PaymentStackReconciler`'s teardown funnel (up to ten
children). The wider reading was accepted, and applied at six.

The argument for the other four is that each interpolates **text bosun neither
authors nor bounds**:

- A server-side apply conflict names *every* field it conflicted on. That list
  grows with the object; on a `PaymentStack` it grows with the app list.
- An admission webhook returns arbitrary prose. A validating webhook in someone
  else's cluster can return a paragraph.
- A `NotFound` on a long `namespace/name` is short; a `Forbidden` from a policy
  engine is not.

The counter-argument is real: unconditional truncation is a transformation
applied to strings that never needed it, and every transformation is a place a
bug can live. It was answered structurally rather than by argument —
`truncateEventNote` returns an under-limit note **byte-identical**, with a single
`len` comparison and an early return, and the unit test's first three cases exist
to pin exactly that. If the common path is provably a no-op, applying it widely
costs one integer comparison and buys uniformity.

The line that was **not** crossed: `err` itself is returned and logged in full at
all six sites. Only the note is cut.

> **The event is the lossy channel, and it is the only lossy one.**

That sentence is the whole policy. A reader who wants the full error reads the
manager log or the returned error's propagation; the event is the *summary*, and
a summary is allowed to be a summary. Truncating the returned error instead —
which would have been a one-character difference at each site — would have made
the loss permanent.

### 2.4 Bytes, not runes — and why that had to be proved

`1024` could have been written down from memory. The failure mode of doing so is
specific and nasty: if you assume the limit is **runes**, you write
`[]rune(note)[:1024]`, every unit test you write passes, and every note
containing non-ASCII silently exceeds the real byte limit and gets dropped.
Error messages from a Kubernetes API server routinely contain non-ASCII —
quoted user input, and the `…` this repo itself puts in the marker.

So the number was asserted against the real thing. `k8s.io/kubernetes` is not in
the module cache, and even if it were, reading a constant out of a vendored
source tree proves what *some* version does, not what the version envtest runs
does. The test creates three `eventsv1.Event` objects against the envtest
kube-apiserver:

| Note | Bytes | Result |
|---|---|---|
| `strings.Repeat("a", 1024)` | 1024 | **accepted**, and read back with the note intact |
| `strings.Repeat("a", 1025)` | 1025 | rejected, `IsInvalid`, error names `message` |
| `strings.Repeat("é", 1024)` | 2048 | rejected — 1024 *runes* is not the limit |

The third row is the one that earns the test. It is also the row that falsifies
the rune-based implementation, and it is the only row that can.

The first row earns its place for a different reason: it pins "longer than", not
"as long as". `truncateEventNote`'s guard is `<= maxEventNoteBytes`, and if the
server's check were `>=` that guard would be off by one in the direction that
drops events.

**What this test does not prove.** It does not prove the pre-migration claim —
that a legacy event with zero `EventTime` could carry a 2000-byte message. There
is no negative control for that, and adding one (create a `corev1.Event` with no
`EventTime` and an over-long message; assert it is accepted) would be a
worthwhile five lines. The "it was unreachable before" half of the story is read
from upstream behaviour, not asserted here. Given how much of this repo's culture
is negative controls (lessons 0001, 0007), that is a real gap and it should be
named rather than glossed.

### 2.5 `action` names the exit, not the operation

`events.k8s.io/v1` requires a non-empty `action` — the API server rejects an
event without one — so the migration was forced to invent a value for 20 sites
that previously had none. Four options:

1. **`action == reason`.** Free, and carries zero information: the field would
   be a duplicate column in `kubectl get events`.
2. **One action per call site.** 20 magic strings, each used once. A field with
   cardinality equal to the number of call sites is a call-site identifier, not a
   dimension you can filter on.
3. **A single `"Reconcile"` everywhere.** Also free, and erases the distinction
   the repo actually has: `Deleted` is emitted both by teardown and by the orphan
   reap, and those mean different things — a stack going away versus a stack that
   shrank.
4. **Three values naming the reconcile's *exit*.** Chosen:
   `actionConverging`, `actionTearingDown`, `actionExpiring`.

Option 4 is the only one where `(reason, action)` carries more than `reason`
alone. Concretely: `reason == "Deleted" && action == "TearingDown"` is a
teardown; `reason == "Deleted" && action == "Converging"` is the orphan reap.
`reason == "ReconcileFailed"` is emitted by every exit there is, so the action is
the only thing that says *which*.

`actionExpiring` appears only in `PreviewEnvironmentReconciler` — it is the one
controller with three exits rather than two, which is a fact about the design
(TTL expiry is a distinct terminal path, not a flavour of teardown; see lesson
0008) now visible in the event stream.

### 2.6 `related` stays nil, 20 times

`Eventf` takes two object parameters. `regarding` is the event's subject — the
field a `core/v1` reader sees as `involvedObject`. `related` is optional, meant
for the *secondary* object an action touched.

Every site has an obvious candidate: `ManagedApp`'s converge events are about a
Deployment or a Service; `PaymentStack`'s are about a child `ManagedApp`;
`PreviewEnvironment`'s are about the child stack. The data is in hand. Filling it
in is one token per site.

That is exactly why it needed a decision. ADR-0017 pins the *stream*, and
populating `related` **adds a field to it**. The migration's job was to keep the
observable stream identical while replacing the API underneath; three deltas were
unavoidable (§2.7). A fourth, chosen freely, would be a contract change wearing a
lint fix's clothes.

There is a second-order argument too, and it is the stronger one: the
"just fill it in where we have one" option is **asymmetric**. Sites with a
natural child would carry `related`; the finalizer and validation sites would
not. A field that is present on some events and absent on others is read by
operators as *meaning something*, and here it would mean only "which branch
produced this."

The re-open trigger is written down: a consumer that needs to **filter** events
by child. Filtering on a structured field is the one thing a note genuinely
cannot do.

### 2.7 What the migration could not preserve

Three deltas, all recorded in ADR-0072:

1. **`source.component` is gone.** `events.k8s.io/v1` has no such field. A
   renderer falling back to `reportingInstance` shows
   `managedapp-controller-<hostname>`. Deliberately **not** asserted anywhere:
   `k8s.io/kubectl` is not in this machine's module cache and the exact
   `kubectl describe` rendering was never checked against a live cluster. Writing
   an assertion for a rendering you have not observed is how you get a test that
   pins your guess.
2. **De-duplication moves from `count` to `series`.** The mechanism survives; the
   field does not. ADR-0017's Consequences reason about a rising `count`, which
   is now a `series.count`.
3. **Notes are capped at 1024 bytes.** §2.2.

The risk that could have broken the acceptance suite silently was none of these:
it was whether `hack/preview-e2e.sh`'s **core/v1 field selector on
`involvedObject.*`** still matches events published through `events.k8s.io/v1`.
It does — the API server serves the same underlying objects under both groups,
mapping `note`↔`message` and `regarding`↔`involvedObject` — and it was verified
by running the acceptance script on live kind, not by reasoning about it. That is
the right instinct: the read path is the one thing a compile and a unit test
cannot check.

---

## 3. Go deep-dive

### 3.1 An interface that is a type alias to an internal package

```go
// internal/controller/managedapp_controller.go:117
Recorder events.EventRecorder
```

Follow that type and you find something unusual:

```go
// k8s.io/client-go/tools/events/interfaces.go:29
type EventRecorder = internalevents.EventRecorder
```

Note the `=`. This is a **type alias**, not a type definition, and the
distinction matters more in Go than in most languages:

```go
type A = B   // alias: A and B are the SAME type. Identical method sets,
             // identical identity, assignable both ways with no conversion.
type A B     // definition: A is a NEW type with B's underlying representation
             // but an EMPTY method set. Not assignable without conversion.
```

The target, `k8s.io/client-go/tools/internal/events.EventRecorder`, lives under a
directory named `internal`. Go's `internal` rule is enforced by the *compiler*,
not by convention: a package path containing an `internal` element is importable
only by code rooted at `internal`'s parent. So bosun cannot import
`k8s.io/client-go/tools/internal/events` at all — the build would fail with
"use of internal package not allowed."

The alias is the escape hatch, and it is a legitimate and quite elegant one.
`k8s.io/client-go/tools/events` *can* import the internal package (it is rooted
under `tools/`), and re-exporting the interface via an alias gives external code
a name for a type it cannot name directly. Because it is an alias and not a
definition, `events.EventRecorder` and `internalevents.EventRecorder` are the
same type — so a value satisfying one satisfies the other, and there is no
conversion anywhere.

Why does client-go do this? Because `tools/record` (the deprecated package) and
`tools/events` (the new one) both need to refer to the shared
`EventRecorderLogger` machinery without importing each other. The internal
package is the shared root; the two public packages are aliases onto it.

**Why any of this matters to you as the implementer:** it does not, and that is
the point. Because Go interface satisfaction is **structural and implicit**,
`events.FakeRecorder` satisfies `events.EventRecorder` by having the right
method, not by declaring anything. Bosun's reconcilers satisfy nothing — they
*hold* the interface. Nothing in bosun ever names the internal package, and
nothing breaks if client-go reorganises it, as long as the alias and the method
signature stay put.

Contrast with Java, where you would `implements EventRecorder` and the internal
package would be a compile error you could not work around; or with TypeScript,
where structural typing is the same idea but the "internal" boundary would be a
lint rule rather than a compiler rule.

The interface itself:

```go
type EventRecorder interface {
    Eventf(regarding runtime.Object, related runtime.Object,
           eventtype, reason, action, note string, args ...interface{})
}
```

One method. No `error` return. The old one had three methods (`Event`, `Eventf`,
`AnnotatedEventf`) and also no error returns. The shrink to one method is why
every site in the diff became `Eventf` — **there is no plain `Event` any more**,
which drives §3.3.

### 3.2 `truncateEventNote`: 15 lines, and every one of them is load-bearing

```go
// internal/controller/managedapp_objects.go:90
func truncateEventNote(note string) string {
	if len(note) <= maxEventNoteBytes {
		return note
	}

	// The cut is the last rune boundary at or before the budget. note is longer
	// than maxEventNoteBytes and therefore longer than budget, so the index is
	// always in range, and the loop walks back at most three bytes: a UTF-8
	// sequence is four bytes at most, and only its first byte is a rune start.
	cut := maxEventNoteBytes - len(eventNoteTruncationMarker)
	for cut > 0 && !utf8.RuneStart(note[cut]) {
		cut--
	}
	return note[:cut] + eventNoteTruncationMarker
}
```

**`len(note)` on a string is bytes.** This is the single most important Go fact
in the function, and it is the one a newcomer from Python or Java gets wrong. A
Go `string` is an immutable byte slice with a length; `len` is O(1) and counts
bytes. To count *runes* you need `utf8.RuneCountInString(note)`, which is O(n).
Python's `len("é") == 1`; Go's `len("é") == 2`. Java's `"é".length() == 1` (and
2 for anything outside the BMP, which is its own trap). Since the API server's
check is also on bytes, `len` is exactly right here — but only by a coincidence
of two systems agreeing, and the envtest test in §3.4 is what pins the
coincidence.

**`note[cut]` indexes a byte, not a character.** `note[i]` has type `byte`
(`uint8`). This surprises people because `for i, r := range note` yields `r` as a
`rune` (`int32`) and `i` as a *byte offset* that skips. Indexing and ranging over
the same string give you different element types. That is not an inconsistency —
`range` over a string is defined to decode UTF-8, and indexing is defined to
address the underlying bytes.

**`utf8.RuneStart(b byte) bool` is a one-line bit test:**

```go
func RuneStart(b byte) bool { return b&0xC0 != 0x80 }
```

UTF-8 continuation bytes all have the high bits `10`. Every other byte — ASCII
(`0xxxxxxx`), and the leading byte of a 2/3/4-byte sequence (`110xxxxx`,
`1110xxxx`, `11110xxx`) — is a rune start. So the loop walks backwards over
continuation bytes until it finds a byte that could begin a rune. Since the
longest UTF-8 sequence is 4 bytes and only its first byte is a start, the loop
runs **at most 3 iterations**. The comment says so; the code makes it true.

Be precise about what `RuneStart` does *not* do: it does not validate. `0xFF` is
not a legal UTF-8 byte at all, and `RuneStart(0xFF)` returns `true`. If the input
string were invalid UTF-8, this function could produce invalid UTF-8 output. It
cannot happen here — the inputs are Go error strings, which come from format
verbs and API-server responses that are themselves UTF-8 — but "this is a bit
test, not a validity check" is the honest reading.

**The index is provably in range, and the proof is one line of arithmetic.**
`cut` starts at `1024 - 15 = 1009`. We only reach that line when
`len(note) > 1024`, so `note[1009]` is safe. The `cut > 0` guard in the loop
condition is belt-and-braces for a hypothetical marker longer than the limit; it
can never fire with these constants. A newcomer would plausibly write
`note[:maxEventNoteBytes]` and get a panic-free but *mojibake* result — the last
rune sliced in half, rendering as `�` in `kubectl describe`.

**The marker is counted inside the budget, not added on top.** `cut` is
`1024 - len(marker)`, so `len(result) <= cut + len(marker) <= 1024`. The
alternative — cut at 1024 then append — produces a 1039-byte note that the API
server rejects, which is the exact bug the function exists to prevent, now
introduced by the fix. This is why the constant's doc comment says "counted
inside the budget rather than added on top of it, so the marker can never be what
pushes a note over."

**`len(eventNoteTruncationMarker)` is 15, not 13.** The marker is
`" …(truncated)"`: 13 runes, but `…` is U+2026 and encodes as three bytes. Notice
that the function never hard-codes 1009 — it computes it from `len(marker)` — and
so does the test (`budget := maxEventNoteBytes - len(eventNoteTruncationMarker)`).
Changing the marker changes both, consistently, and nothing in the suite needs
editing. That is what a derived constant buys you.

**`note[:cut] + marker` allocates once.** Go strings are immutable, so `+`
produces a new string; the compiler's concat of two operands allocates a single
buffer of the summed length and copies both. `note[:cut]` itself allocates
nothing — a slice of a string shares the same backing array and only the string
header (pointer + length) is new. So the whole over-limit path is one allocation
of ≤1024 bytes, on a path that only runs when something is already going wrong.

**And the early return is the contract.** `if len(note) <= maxEventNoteBytes {
return note }` returns the *same string header* — same backing array, no copy, no
allocation. Byte-identical is not an approximation here; it is the same bytes at
the same address. The 20 emission sites' messages are asserted verbatim by the
envtest suites and matched on a live cluster by `hack/preview-e2e.sh`, so this is
the branch that keeps ADR-0017 true.

### 3.3 The call shape: `Eventf(..., "%s", msg)` and a `nil` that is not laziness

Before, at a site with a pre-built message:

```go
r.Recorder.Event(&app, corev1.EventTypeWarning, reasonReconcileFailed,
	strings.ReplaceAll(err.Error(), "\n", "; "))
```

After:

```go
// internal/controller/managedapp_controller.go:176
r.Recorder.Eventf(&app, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionTearingDown,
	"%s", truncateEventNote(strings.ReplaceAll(err.Error(), "\n", "; ")))
```

Three things changed, and each is a decision.

**`nil` for `related`.** §2.6 has the argument. The Go detail: `related` is
declared `runtime.Object`, an interface, so passing the untyped `nil` gives a
**nil interface value** — both the type word and the data word are zero. client-go
checks `if related != nil` before calling `reference.GetReference`, and that
check works precisely because the interface is entirely nil. The classic Go trap
is one step away: if you had a `*corev1.Service` variable holding `nil` and passed
*that*, the interface would be non-nil (type word `*corev1.Service`, data word
`nil`), the `!= nil` check would pass, and `GetReference` would dereference a nil
pointer. **A typed nil in an interface is not nil.** Passing the literal `nil` is
the only form that is safe here.

**`"%s"` as the format string.** This is the subtle one. The new interface has no
plain `Event`, so a pre-built message must go through a printf-style call. The
tempting form is:

```go
r.Recorder.Eventf(&app, nil, ..., msg)   // WRONG
```

which passes `msg` as the *format string* with no arguments. If `msg` contains a
`%` — and it is an API-server error, so it might contain `100%`, or a percent-
encoded path, or a `%d` from someone else's format string — `fmt.Sprintf` renders
it as `%!d(MISSING)` or `%!(NOVERB)`. In the one place an operator is reading to
find out what went wrong. The `"%s"` form is a **constant** format with the
message as data, which is the same discipline as parameterised SQL, or as
`log.Printf("%s", userInput)` rather than `log.Printf(userInput)`.

`go vet`'s `printf` analyser catches the non-constant-format case for functions
it recognises as printf-like, and it does recognise `Eventf` by name convention —
but relying on a vet heuristic for a correctness property you can state directly
in the code is a bad trade.

Sites that *do* have real format arguments keep their natural form:

```go
// internal/controller/managedapp_controller.go:352
r.Recorder.Eventf(app, nil, corev1.EventTypeNormal, reasonDeleted, actionTearingDown,
	"Deleted %s %s", kind, app.Name)
```

No `truncateEventNote` here, and correctly so: `kind` is a compile-time-bounded
string and `app.Name` is bounded by the API server at 253 bytes. The note cannot
approach 1024. Truncation is applied where the *unbounded* text lives, and the
comments say which is which at each site.

**`args ...interface{}` and what the variadic costs.** Each `Eventf` boxes its
arguments into an `[]interface{}`, which for non-pointer values means a heap
allocation per argument (escape analysis rarely saves a variadic that is passed
onward). At bosun's event rate — events fire only on state *changes*, per
ADR-0017 — this is irrelevant. It would not be in a hot loop, which is why the
standard library's `log/slog` went to lengths to avoid exactly this shape.

### 3.4 The envtest test that turns a constant into an assertion

```go
// internal/controller/managedapp_envtest_test.go:3478
func TestTheAPIServerRejectsAnEventNoteOverAThousandAndTwentyFourBytes(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	tests := []struct {
		name       string
		note       string
		wantStored bool
	}{ /* 1024 / 1025 / 1024×"é" */ }

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			event := &eventsv1.Event{
				ObjectMeta:          metav1.ObjectMeta{GenerateName: "note-limit-", Namespace: namespace},
				EventTime:           metav1.NowMicro(),
				ReportingController: "bosun.dev/note-limit-test",
				ReportingInstance:   "note-limit-test",
				Action:              eventActionConverging,
				Reason:              eventReasonReconcileFailed,
				Type:                corev1.EventTypeWarning,
				Regarding: corev1.ObjectReference{
					Kind: "Namespace", Name: namespace, Namespace: namespace, APIVersion: "v1",
				},
				Note: tc.note,
			}

			err := c.Create(ctx, event)
			...
```

**`EventTime: metav1.NowMicro()` is not decoration — it is the experimental
condition.** The whole finding is "the strict branch is armed by a non-zero
`EventTime`", so a test that omitted it would exercise the lenient branch and
report that no limit exists. The test's doc comment says this explicitly, which
is the right place for it: a reader deleting a "redundant" field would silently
invert the result.

`metav1.NowMicro()` returns a `metav1.MicroTime`, not a `metav1.Time`. The
difference is the JSON marshalling precision — `Time` serialises to RFC3339 at
second granularity, `MicroTime` to microseconds. Events needed microseconds
because a controller can legitimately emit several in the same second and the
de-duplication key includes the timestamp. This is a good example of a Go type
existing purely to change a `MarshalJSON` implementation: both wrap `time.Time`,
the difference is entirely in the codec.

**`GenerateName` makes `Create` an in/out parameter.** The struct is built with
`GenerateName: "note-limit-"` and no `Name`; the API server picks the suffix, and
`c.Create` **writes the response back into the object you passed**. That is why
the accept branch can immediately do:

```go
key := types.NamespacedName{Namespace: namespace, Name: event.Name}
```

`event.Name` was empty before `Create` and is populated after. This is the same
in/out-parameter idiom lesson 0003 flagged for apply configurations, and it is
worth internalising because it is *everywhere* in controller-runtime: `Create`,
`Update`, `Patch` and `Get` all mutate their argument. If you have a Java or C#
reflex to treat method arguments as inputs, controller-runtime will surprise you
about once a week. (In the reject branch the test returns early precisely because
`event.Name` is meaningless there.)

**The read-back is the assertion, not the absence of an error.**

```go
if stored.Note != tc.note {
	t.Errorf("stored note is %d bytes, want the %d it was created with", ...)
}
```

A `Create` that returns `nil` proves the server accepted the request. It does not
prove the server stored what you sent — the server could have truncated it
itself, which would have been a perfectly reasonable API design and would have
made `truncateEventNote` unnecessary. Reading it back distinguishes "accepted
whole" from "accepted and silently trimmed". This is the same rule lesson 0009
states as "read the generated value back; never recompute it."

**The negative cases assert on the reason, not just on failure.**

```go
if !apierrors.IsInvalid(err) {
	t.Fatalf("create failed with %v, want an Invalid error naming the note's length", err)
}
if !strings.Contains(err.Error(), "message") {
	t.Errorf("create was rejected for %v, want a rejection naming the message field", err)
}
```

Without those two, a typo in the namespace, an RBAC denial, or a missing CRD
would make the test pass for the wrong reason — the classic false-green. The
second check is the interesting one: it names `message`, the **core/v1** field
name, even though the object created was `eventsv1.Event` with a `Note` field.
That is not sloppiness, it is evidence: the validation is running in the shared
legacy validator, which is exactly the mechanism the finding claims.

`apierrors.IsInvalid` is `errors.Is`-adjacent but not `errors.Is`: it unwraps to
a `*errors.StatusError` and inspects `Status().Reason == metav1.StatusReasonInvalid`.
Worth knowing that the k8s `apierrors` package predates `errors.Is`/`As` and uses
its own reason-code inspection; lesson 0005 covers the one case
(`meta.IsNoMatchError`) where the package *did* adopt a custom `Is` method.

### 3.5 The unit test that pins a boundary in two rune widths

```go
// internal/controller/managedapp_objects_test.go:1313
budget := maxEventNoteBytes - len(eventNoteTruncationMarker)
splitTwoByteRune := strings.Repeat("a", budget-1) + strings.Repeat("é", 100)
splitThreeByteRune := strings.Repeat("a", budget-2) + strings.Repeat("€", 100)
```

Trace the two-byte case. `budget` is 1009, so the string is 1008 `a`s followed by
100 `é`s. Byte 1008 is `0xC3` (the `é` lead byte); byte 1009 is `0xA9` (its
continuation). The function starts at `cut = 1009`, finds `0xA9` is not a rune
start, decrements to 1008, finds `0xC3` **is** a rune start, and stops. Result:
1008 bytes + the 15-byte marker = 1023. One walk-back step.

The three-byte case: 1007 `a`s then `€` (`E2 82 AC`). Bytes 1007/1008/1009 are
`E2`/`82`/`AC`. Start at 1009 (`AC`, continuation) → 1008 (`82`, continuation) →
1007 (`E2`, start). **Two** walk-back steps, landing on a different byte offset.

That is why both cases exist. A single rune width would exercise the loop but
could not distinguish "walks back correctly" from "always walks back exactly
one". Two widths pin the loop's *arithmetic*, not merely its presence. (A 4-byte
case — an emoji — would pin the "at most three" bound; it is absent, and adding
it would cost one line.)

The per-case invariant assertions are the other half:

```go
if len(got) > maxEventNoteBytes {
	t.Errorf("len(truncateEventNote(...)) = %d bytes, want at most %d", len(got), maxEventNoteBytes)
}
if !utf8.ValidString(got) {
	t.Errorf("truncateEventNote(...) is not valid UTF-8: %q", got[max(0, len(got)-16):])
}
if got != tc.want { ... }
```

Two universal properties checked on **every** case, plus an exact expectation.
That is a good table-driven shape: the properties are what the function promises;
`want` is what this particular input produces. If someone adds a case and forgets
to compute `want` precisely, the properties still guard the two things that
actually matter (fits, and is valid UTF-8).

`utf8.ValidString` is the check `RuneStart` is not: it decodes the whole string
and rejects any malformed sequence. Using it in the test and the cheap bit test
in the implementation is the right split — O(n) validation in the test where it
costs nothing, O(1) in the hot path.

**`min` and `max` are builtins now.** The error messages use
`got[:min(16, len(got))]` and `got[max(0, len(got)-16):]` to print the head and
tail rather than dumping 102,400 bytes into the test log. Since Go 1.21, `min`
and `max` are predeclared builtins over any ordered type — no `import "math"`, no
float64 conversion, no hand-rolled `intMin`. If you learned Go before 1.21 you
wrote that helper a hundred times; it is gone.

The failure message is worth copying as a habit: printing the first 16 and last
16 bytes of a truncated 102 KB string tells you *which* invariant broke without
making the log unreadable.

### 3.6 The fake recorder discards the field the migration added

```go
// k8s.io/client-go/tools/events/fake.go
func (f *FakeRecorder) Eventf(regarding runtime.Object, related runtime.Object,
	eventtype, reason, action, note string, args ...interface{}) {
	if f.Events != nil {
		f.Events <- fmt.Sprintf(eventtype+" "+reason+" "+note, args...)
	}
}
```

Look at what survives: `eventtype`, `reason`, `note`. **`regarding`, `related`
and `action` are dropped on the floor.** So every direct-invocation test in this
repo — the ones that build a reconciler with `events.NewFakeRecorder(32)` and
read strings off a channel — is *structurally incapable* of asserting on the
action the migration just introduced.

That is why `waitForEventReason` changed shape:

```go
// internal/controller/managedapp_envtest_test.go:3435
func waitForEventReason(ctx context.Context, t *testing.T, namespace, reason string) corev1.Event {
	var found corev1.Event
	err := wait.PollUntilContextTimeout(ctx, pollInterval, pollTimeout, true,
		func(ctx context.Context) (bool, error) {
			var list corev1.EventList
			if err := apiClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
				return false, nil
			}
			for _, event := range list.Items {
				if event.Reason == reason {
					found = event
					return true, nil
				}
			}
			return false, nil
		})
	...
	return found
}
```

It went from a wait to a wait-and-return, so the two tests that run a **real
manager** — and therefore a real broadcaster writing real `Event` objects — can
assert `created.Action == eventActionConverging` and
`deleted.Action == eventActionTearingDown`. Those are the only two places in the
repo where the action is observable at all.

Three Go details in that function:

**The closure writes to `found` in the enclosing scope.** `found` is declared
before the poll and captured by reference (Go closures capture variables, not
values). The poll function returns `(bool, error)`; returning `true` stops the
poll, and the side effect on `found` is how the value escapes. This is the same
pattern as `waitQuiescent` in lesson 0011. It is safe here because
`PollUntilContextTimeout` calls the condition **synchronously** on the caller's
goroutine — no data race, no synchronisation needed. If it spawned goroutines,
this would need a mutex, and that is worth checking before you copy the idiom.

**The rename `events` → `list`.** The local variable used to be `var events
corev1.EventList`, which now **shadows the imported package `events`**. Go
permits it — the shadow is scoped to the function — but every later reference to
`events.EventRecorder` inside that function would be a confusing compile error.
The rename is not cosmetic; it is the kind of thing that makes an import feel
"impossible to add" three months later.

**The list is `corev1.EventList`, deliberately.** The controllers publish through
`events.k8s.io/v1`; the test reads through `core/v1` and it works, because the
API server serves the same stored objects under both groups. That is not an
accident being exploited — it is the compatibility guarantee the whole migration
rests on, and `hack/preview-e2e.sh` depends on it with a field selector on a live
cluster. Asserting it here means the guarantee has a test, not just a paragraph.

One more thing about `FakeRecorder` worth knowing before you use it: the channel
send is **blocking**. `NewFakeRecorder(32)` gives a 32-buffered channel, and if a
test emits a 33rd event without draining, the reconciler under test blocks
forever inside `Eventf` and the test hangs until the `go test` timeout. The
production recorder cannot do this — it spawns a goroutine per event and its
broadcaster is configured `watch.DropIfChannelFull` — so this is a hazard the
fake introduces, not one it models.

---

## 4. What would break

### 4.1 Failure modes this design handles

- **A joined teardown error over ten children.** Flattened (newlines → `; `, so
  the `kubectl describe` events table survives — the M6 finding in lesson 0010)
  and then truncated to 1024 bytes, so the event is published rather than
  rejected. The full error is still returned and logged.
- **An admission webhook that returns a paragraph.** Same path. The four "one
  error is not a short error" sites exist for this.
- **A `%` in an API-server error message.** `Eventf(..., "%s", msg)` treats it as
  data. The naive form renders `%!d(MISSING)`.
- **A multi-byte rune straddling the cut.** The walk-back keeps the output valid
  UTF-8, so `kubectl describe` shows text and not `�`.
- **A future Kubernetes moving the limit.** The envtest test creates a 1025-byte
  note and requires a rejection. If the server ever accepts it, the test fails
  and tells you the constant is stale — which is the risk an unexported
  hard-coded `1024` otherwise carries silently.
- **Events emitted after manager shutdown.** controller-runtime's provider takes
  an `RLock` and checks `stopped` before delegating, so a late event is dropped
  rather than written to a closed channel.

### 4.2 What this does not prove

- **That the limit was unreachable before the migration.** No negative control
  (§2.4). The claim is from upstream behaviour, not from this suite.
- **The `kubectl describe` rendering after `source.component` disappeared.**
  Deliberately unasserted, deliberately written down in ADR-0072, and correctly
  so — nobody ran it.
- **That truncation never fires on a real cluster.** Nothing counts truncations.
  A metric on the truncated branch would be the production-grade version of this
  and it is not here; today the only way to know a note was cut is to see the
  marker in `kubectl describe`.
- **That the reject path logs what the comments say it logs.** §2.2 — the
  comments describe the twelve-retry transport path, and a 422 takes the
  no-retry path with a different message.

### 4.3 Bugs a Go newcomer would plausibly have written here

**Rune-based truncation.**

```go
r := []rune(note)
if len(r) > 1024 { return string(r[:1024]) }
```

Every unit test you write against this passes. Every note containing non-ASCII —
including the `…` in the marker — still exceeds the byte limit and is dropped by
the server, silently. This is the bug the third envtest case exists to make
impossible.

**Naive byte slice.**

```go
return note[:1024] + marker
```

Two bugs at once: the result is 1039 bytes (over the limit, rejected — the fix
introducing the bug it fixes), and the cut can land mid-rune, producing invalid
UTF-8.

**Passing the message as the format string.** `Eventf(obj, nil, t, r, a, msg)`.
Compiles, passes tests with ASCII messages, mangles the one message an operator
needs.

**A typed nil for `related`.**

```go
var svc *corev1.Service   // nil
r.Recorder.Eventf(&app, svc, ...)   // interface is NOT nil
```

client-go's `if related != nil` passes, `reference.GetReference` dereferences,
and you get a nil-pointer panic inside the recorder — on the reconcile goroutine,
so it takes the controller down. Passing the literal `nil` cannot do this.

**Truncating the returned error too.** One character different at each site
(`truncateEventNote(err.Error())` fed back into `fmt.Errorf`), and the loss
becomes permanent instead of confined to the event.

**Building your own broadcaster.** Compiles, works, and leaks: you now own a
goroutine and a watch that nothing stops, and events emitted during shutdown race
against your own `Shutdown`.

**Draining the fake recorder lazily.** Emit 33 events in a table-driven test
without draining and the reconciler blocks inside `Eventf` forever. The symptom
is a test timeout with a stack trace pointing at a channel send in client-go,
which reads like a client-go bug and is not.

---

## 5. Compared to what you know

**Type alias vs type definition.** `type A = B` has no equivalent in Java; the
closest is TypeScript's `type A = B` (a true alias — structurally identical) as
opposed to a branded/nominal wrapper. C#'s `using A = B;` is the same idea but
file-scoped. The Go subtlety that has no direct analogue: `type A B` creates a
type with the *same layout* and an *empty method set*, which is a deliberate tool
for saying "I want the data but none of the behaviour" — used constantly in
`MarshalJSON` implementations to break infinite recursion.

**`internal/` packages.** Java's `module-info.java` `exports` clause is the
closest equivalent (JPMS), and it is enforced at the same strength — by the
compiler and the runtime. Rust's `pub(crate)` is closer still in spirit. Where
the analogy breaks: Go's rule is purely path-based, so it is a directory naming
convention that the compiler happens to enforce, and it has no notion of
"exported to *these* modules" — only "exported to the subtree".

**Interfaces with no error return.** `Eventf` returning nothing is the same
contract shape as `java.util.logging.Logger.log` or `console.error`: fire and
forget, failures are the implementation's problem. The place the analogy breaks
is that here the "implementation's problem" includes a network call to an API
server that can reject you. A logger dropping a line is annoying; an event
recorder dropping an event breaks an observability contract you documented. The
lesson generalises: **when an API gives you no way to learn about failure, the
only correctness strategy is to make failure impossible at the call site.**

**Strings are bytes.** Java's `String` is UTF-16 code units; `length()` on an
emoji is 2. Python 3's `str` is code points; `len("é")` is 1. Rust's `String` is
UTF-8 like Go's, and `s.len()` is bytes like Go's — but Rust *panics* if you
slice on a non-boundary (`&s[..1009]` on a multi-byte boundary is a runtime
panic), where Go happily hands you half a rune. Go trades a panic for silent
corruption; that trade is why `utf8.RuneStart` has to be called explicitly, and
why Rust's equivalent of this function would use `char_indices()` or
`floor_char_boundary` and could not have the mid-rune bug at all.

**Structural interface satisfaction.** `events.FakeRecorder` satisfies
`events.EventRecorder` without saying so — the same as TypeScript's structural
typing, unlike Java/C# where `implements` is mandatory. The Go-specific
consequence in this diff: when the interface changed from `record.EventRecorder`
to `events.EventRecorder`, **nothing in bosun needed an "implements" declaration
updated** — only the field types and the call sites, both of which the compiler
found. Migration under structural typing is a mechanical compile-fix loop, which
is exactly what you want.

**Variadic `...interface{}` boxing.** Java's varargs allocate an array too, and
autoboxing has the same cost; C#'s `params object[]` likewise. This is the one
place the analogy holds almost perfectly, including the mitigation (overloads for
the common arities, which is what `slog`'s `Attr` API is doing in spirit).

---

## 6. Gotchas & idioms

- **`len(string)` is bytes, `len([]rune(string))` is runes, and `range` over a
  string yields byte offsets with rune values.** Three different notions of
  "length" reachable from the same value. Pick deliberately; here the API server
  picked for us.
- **`s[i]` on a string is a `byte`; `for _, r := range s` gives a `rune`.** Not
  an inconsistency — indexing addresses storage, `range` decodes.
- **`utf8.RuneStart` is `b&0xC0 != 0x80`.** A boundary test, not a validity test.
  `utf8.ValidString` is the validity test, and it is O(n).
- **A typed nil pointer in an interface is not `nil`.** The single most-reported
  Go surprise. Relevant at 20 call sites in this diff, all of which pass the
  literal.
- **Type alias (`=`) preserves the method set; type definition does not.**
  `events.EventRecorder = internalevents.EventRecorder` is why an internal
  interface is usable from outside client-go.
- **`min`/`max` are builtins since Go 1.21** and work on any ordered type. Delete
  your `intMin` helper.
- **controller-runtime's `Create`/`Update`/`Patch`/`Get` mutate their argument.**
  `GenerateName` + read `obj.Name` after `Create` is the idiom, not a hack.
- **`metav1.MicroTime` vs `metav1.Time`** differ only in JSON precision. Events
  use micro because a controller can emit several per second and the dedup key
  includes the timestamp.
- **`sync.Once` for lazy start-up** is the controller-runtime recorder pattern:
  `broadcasterOnce` on the provider, `recOnce` per lazy recorder. Two `Once`s,
  because the broadcaster is shared and the recorder is per-name.
- **`events.FakeRecorder` drops `regarding`, `related` and `action`**, and its
  channel send is blocking. Both facts shape what your tests can and cannot
  prove.
- **`apierrors.IsInvalid` is not `errors.Is`.** The k8s `apierrors` package
  inspects `Status().Reason`; it predates `errors.Is`/`As`.
- **`errors.Join`'s `Error()` joins with `"\n"`.** Lesson 0010 found that it
  breaks the `kubectl describe` table; this lesson found that it is also how a
  note outgrows 1024 bytes. One idiom, two independent failure modes at the same
  sink.

---

## 7. Check yourself

1. `truncateEventNote` computes `cut := maxEventNoteBytes - len(eventNoteTruncationMarker)`
   rather than hard-coding `1009`. Give two distinct bugs that the hard-coded
   version would introduce, one of which no existing test would catch.

2. Suppose the marker were changed from `" …(truncated)"` to `" [truncated]"`.
   Without running anything: does the unit test still pass? Does any `want` value
   in the table need editing? Explain precisely why or why not.

3. The `related` parameter is `nil` at all 20 sites. Write the two-line change
   that would introduce a nil-pointer panic in the reconcile goroutine *without*
   passing anything that looks like nil, and say which client-go line panics.

4. The envtest test asserts a 1024-byte note is accepted and a 1025-byte one is
   rejected. Design the missing negative control from §2.4 — the one proving the
   limit did not apply before the migration — and say which single field
   distinguishes it from the existing cases.

5. `events.FakeRecorder` throws away the `action`. Name a change to
   `ManagedAppReconciler` that would break the event contract in production and
   pass every direct-invocation test in this repo, then say which of the two
   real-manager tests catches it and why the *other* one does not.

<details>
<summary>Answers</summary>

**1.** (a) If the marker's length changed, `cut` would no longer leave room for
it and the concatenated result would exceed 1024 — the fix reintroducing the bug.
The existing unit test *would* catch this one, because it computes `budget` from
`len(marker)` too and the `want` values would diverge. (b) The subtler one: the
hard-coded `1009` encodes the *byte* length of a marker containing a 3-byte `…`.
A reader "correcting" it to 1011 (13 runes) would produce a 1026-byte result on
the ASCII path — over the limit, rejected by the server, and invisible to any
test that does not create a real Event. The unit test's `len(got) > maxEventNoteBytes`
check would in fact catch it, but only because that invariant is asserted on
every case; drop it and the exact-`want` comparisons alone would too, since they
also derive from `len(marker)`. The genuinely uncaught version is hard-coding
`1009` in the *function* while the test keeps deriving it — then both agree and
both are wrong the moment the marker changes. Which is the argument for deriving
in both places from one constant.

**2.** It still passes, and no `want` value needs editing. Every `want` is
expressed as `strings.Repeat("a", budget-N) + eventNoteTruncationMarker`, where
`budget` is derived from `len(eventNoteTruncationMarker)`. `" [truncated]"` is 12
bytes, so `budget` becomes 1012 and every `want` shifts with it. The two
rune-split cases still split, because they are constructed at `budget-1` and
`budget-2` by construction rather than at literal offsets. This is the payoff of
deriving the test's arithmetic from the same constant the implementation uses —
and the reason to be suspicious of any test that hard-codes `1009`.

**3.** 
```go
var svc *corev1.Service          // nil pointer, typed
r.Recorder.Eventf(&app, svc, corev1.EventTypeNormal, reasonCreated, actionConverging, "...")
```
The interface value is non-nil (type word `*corev1.Service`, data word nil), so
client-go's `if related != nil` in `recorderImpl.eventf` is true, and
`reference.GetReference(recorder.scheme, related)` dereferences the nil pointer
to read its `ObjectMeta`. Note it panics on the goroutine that called `Eventf` —
the reconcile goroutine — so it takes the controller worker down, not a
background one.

**4.** Create a `corev1.Event` (not `eventsv1.Event`) with `FirstTimestamp` and
`LastTimestamp` set, `EventTime` left at its zero value, a `Message` of ~2000
bytes, and `wantStored: true`. The single distinguishing field is `EventTime`: it
is the presence of a non-zero `EventTime` that arms the strict validation branch,
so the control is "identical event, zero `EventTime`, over-long message,
accepted." If it is *rejected*, the finding's premise is wrong and the limit
always applied — which would be worth knowing, since it would mean events have
been silently dropping since M1.

**5.** Change any emission site's action, e.g. the orphan reap in
`reapOrphanedChildren` from `actionConverging` to `actionTearingDown`. That
collapses the reap-vs-teardown distinction §2.5 exists to preserve. Every
direct-invocation test passes because `events.FakeRecorder` never records the
action. `TestPaymentStackTeardownKeepsTheDatabaseWhileAManagedAppIsTerminating`
is the test that could catch it — but only for the sites it observes, and its
assertion is on the *teardown* `Deleted` event, whose action is unchanged by this
edit. So in fact **neither** real-manager test catches this particular change:
`TestOwnedDeploymentIsRecreatedByWatch` asserts on a `Created`/`Converging` event
and the PaymentStack test asserts on a `Deleted`/`TearingDown` one, and no test
runs the orphan-reap path against a real manager. The honest answer is that the
action assertions cover 2 of 20 sites, and the reap — the one site where the
action carries information no reason does — is not one of them. Writing that gap
down is more useful than the assertion would have been.

</details>

---

## 8. Further reading

- [`k8s.io/client-go/tools/events` package docs](https://pkg.go.dev/k8s.io/client-go/tools/events) —
  the `EventRecorder` interface, `EventBroadcaster`, and `FakeRecorder`. Read
  `event_broadcaster.go`'s `recordEvent` in the source tab; it is 30 lines and it
  is where the drop decision lives.
- [The Go Blog: Strings, bytes, runes and characters in Go](https://go.dev/blog/strings) —
  Rob Pike on exactly the byte/rune/character distinction §3.2 turns on, including
  why `range` decodes and indexing does not.
- [`unicode/utf8` package docs](https://pkg.go.dev/unicode/utf8) — `RuneStart`,
  `ValidString`, `DecodeLastRuneInString`. The last of these is the standard
  library's own answer to "walk back to a boundary", and is worth comparing
  against the loop in `truncateEventNote`.
- [Go spec: Type declarations](https://go.dev/ref/spec#Type_declarations) — the
  normative statement of alias declarations (`type A = B`) versus type
  definitions, which is what makes `events.EventRecorder` work.
- [Go: Internal packages](https://go.dev/doc/go1.4#internalpackages) — the
  original announcement of the `internal/` import rule the alias in §3.1 routes
  around.

---

## Related decisions

- [ADR-0017: Teardown is reported with events, not only logs](../adr/0017-teardown-is-reported-with-events-not-only-logs.md) —
  the contract this migration was required not to break.
- [ADR-0072: A deprecation is migrated, not suppressed — and this one swaps the interface](../adr/0072-a-deprecation-is-migrated-not-suppressed-and-this-one-swaps-the-interface.md)
- [ADR-0073: `related` stays nil, because `involvedObject` is the contract 0017 pins](../adr/0073-related-stays-nil-because-involvedobject-is-the-contract-0017-pins.md)
- Two further ADRs from this batch — the `action`-names-the-exit decision and the
  1024-byte truncation — are referenced by 0072 and 0073 as **0074** and **0075**
  but are not in the tree at the time this lesson was written. If they are still
  absent, the two dangling links in 0072 and 0073 need fixing; the reasoning is
  in §2.5 and §2.2/§2.3 here in the meantime.
