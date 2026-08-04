# ADR-0072: A deprecation is migrated, not suppressed — and this one swaps the interface

- **Status:** Accepted · amends the Consequences of [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md) with three observable deltas · superseded in part by nothing; the event *contract* of 0017 stands
- **Date:** 2026-08-05
- **Deciders:** Bogdan Dzekic

## Context
The CI `lint` job has been **red on every push to `main` since M1**. One rule, one cause:
staticcheck `SA1019` on `mgr.GetEventRecorderFor`, three times in `cmd/main.go`. A red job that
stays red stops being a signal — nobody reads a check that has never been green, which is how a
twelve-push failure survives four milestones in a repo that otherwise treats CI as the contract.

Two things made it survivable. The first is that `GetEventRecorderFor` **works**: deprecation is
not removal, and every event [ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md)
promises was being emitted the whole time. The second is that a local `golangci-lint` run reports
`0 issues` off a **warm cache** while CI's cold cache reports the failure — so the one check that
would have contradicted the red badge agreed with the developer instead. During this goal that
same trap produced a false GREEN from a sub-agent, and a later cold run caught a real `gofmt`
issue a warm run had hidden. **`go tool golangci-lint cache clean` before trusting a local lint
result here** is now a house rule, and it is recorded in the codebase map's Testing section.

The migration is not the rename it looks like. `GetEventRecorder` returns
`events.EventRecorder` from `k8s.io/client-go/tools/events` (`events.k8s.io/v1`), a **different
interface** from `record.EventRecorder` (core/v1): different method set, two additional
parameters, and no plain `Event` method at all. Changing `cmd/main.go` alone does not compile.

## Decision
**Migrate all three reconcilers to `events.EventRecorder`; do not suppress the diagnostic.** This
was a user ruling, made explicitly against a `//nolint:staticcheck` and against a `.golangci.yml`
exclusion. The `Recorder` field changes type in `ManagedAppReconciler`, `PaymentStackReconciler`
and `PreviewEnvironmentReconciler`, and all **20** emission sites move to `Eventf`.

**No start-up wiring is added.** controller-runtime's manager already constructs a working sink —
`pkg/cluster` builds an `events.NewBroadcaster` and starts it with the manager — so
`mgr.GetEventRecorder(name)` is the whole change in `cmd/main.go`.

**The core/v1 read path was proved on a live cluster, not reasoned about.** `events.k8s.io/v1`
objects remain readable through core/v1 field selectors on `involvedObject.*`;
`hack/preview-e2e.sh` selects exactly that way and passed on live kind. This was the risk that
would have silently broken the acceptance suite.

**Three observable deltas are recorded here as an amendment**, because
[ADR-0017](0017-teardown-is-reported-with-events-not-only-logs.md)'s body is not edited:

1. **`source.component` is gone.** `events.k8s.io/v1` has no such field, so a renderer falling
   back to `reportingInstance` shows `managedapp-controller-<hostname>`. The exact `kubectl
   describe` rendering is **deliberately not asserted** — `k8s.io/kubectl` is not in this
   machine's module cache and it was never run against a live cluster to check.
2. **De-duplication moves from `count` to `series`.** 0017's Consequences reason about a rising
   `count`; the mechanism survives, the field does not.
3. **Event notes are now capped at 1024 bytes** — see
   [ADR-0075](0075-an-event-note-is-truncated-to-1024-bytes-because-eventtime-armed-the-strict-branch.md),
   which is the consequential one.

None of the three changes a `reason`, an `involvedObject`, an event `type`, or message content.
**No consumer in this tree breaks:** the Grafana dashboards and the Prometheus rules read metrics,
not events, and the only event consumer — `hack/preview-e2e.sh` — filters on `reason` and never
reads the `SOURCE` column.

## Alternatives considered
- **`//nolint:staticcheck` at the three call sites.** Rejected by ruling. It turns green, teaches
  nothing, and leaves the repo on an API that will eventually be removed rather than merely
  scolded — in a repo whose stated purpose is to read as a reference implementation.
- **Exclude `SA1019` in `.golangci.yml`.** Worse than the `//nolint`: it disables the rule for
  every future deprecation too, so the next one arrives silent.
- **Migrate `cmd/main.go` only.** Does not compile. Listed because it is the shape the deprecation
  notice implies, and discovering otherwise is the actual content of this migration.
- **Build our own `events.NewBroadcaster` at start-up.** Rejected: it re-implements what
  controller-runtime already starts, and a broadcaster we construct is one we must also stop —
  a leak on shutdown in exchange for nothing.
- **Leave CI red and file an issue.** Rejected on the same ground the goal exists for: a check
  nobody expects to pass is not a check.

## Consequences
The `lint` job is green on a cold cache for the first time since M1, and `SA1019` is live again as
a signal rather than a permanent fixture.

Every call site is now `Eventf`, because the new interface has **no plain `Event` method**. Sites
that pass a pre-built message use `Eventf(..., "%s", msg)` rather than passing the message as the
format string — an `err.Error()` containing a `%` would otherwise render as `%!d(MISSING)` in the
one place an operator is reading to find out what went wrong.

Ongoing cost: two parameters that carry no information at most sites now appear at all 20 of them
(see [ADR-0073](0073-related-stays-nil-because-involvedobject-is-the-contract-0017-pins.md) and
[ADR-0074](0074-action-names-the-reconcile-exit-not-the-reason.md)), and any future reader
comparing the event stream to 0017's text must read this ADR's delta list alongside it.

> **Re-open trigger:** core/v1 `Event` losing its read compatibility with `events.k8s.io/v1` — at
> which point `hack/preview-e2e.sh`'s field selector stops matching and the acceptance suite, not
> a lint rule, is what goes red.
