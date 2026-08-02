# ADR-0042: Preview environments are verified in two tiers, and the second one is a live kind cluster

- **Status:** Accepted · confirms [ADR-0035](0035-a-deadline-is-a-timer-not-a-watch.md) and [ADR-0037](0037-the-preview-environments-stack-is-never-adopted.md) live
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
M5a shipped the TTL, the self-delete and the adoption refusal with envtest as their only evidence,
and envtest cannot reach either claim. It starts no kube-controller-manager, so every child status
is a value a test wrote; and the clock is an injected `func() time.Time`
([ADR-0035](0035-a-deadline-is-a-timer-not-a-watch.md)), so a TTL "expiring" there is a function
call rather than a minute passing. ADR-0035's own rejected alternatives say why that seam had to
exist: without it a test would need a real ≥60 s sleep, which the engineering standards ban.

That leaves the two claims that matter most — an environment deletes *itself* at its deadline, and
it never writes over a stack it did not create — proven nowhere outside the test process.

## Decision
Two tiers, each proving what the other structurally cannot.

**Tier 1, envtest** (`internal/controller/previewenvironment_envtest_test.go`): a real API server
admits exactly what `Build` renders — the annotations survive the round trip, `ttlMinutes` comes
back defaulted to 60 from the CRD marker, and an `--image` override reaches every matching app.
Schema truth, no cluster.

**Tier 2, a live kind run** (`hack/preview-e2e.sh`, `make preview-e2e`, and a third CI job): its
own kind cluster, the manager out-of-cluster against it, and a deadline that elapses on a wall
clock. **This was run, and these are results rather than assertions:** the TTL expired, the
environment deleted itself, its child `PaymentStack` went with it and an `Expired` event was
emitted; and a pre-existing *foreign* stack sitting at the derived child name left the environment
`Ready=False` with a `ReconcileFailed` event while its `.spec` and `.ownerReferences` stayed
byte-unchanged. A **negative control was run** for the second: deleting the
`!controlledByEnvironment(...)` guard branch in `previewenvironment_controller.go` made the
scenario fail — the `ReconcileFailed` event never arrived — and the restored file re-ran green.

`Ready=False` is the **expected** steady state there. Only bosun's own CRDs are installed
([ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)), so the stack's
CloudNativePG and Redpanda children have nowhere to go, and the script asserts
`Progressing=True` / `Ready=False` rather than chasing a readiness this cluster cannot produce.

**A knowing exception to the standards.** The e2e waits 60–90 s of real time for the TTL. A fake
clock cannot prove that a deadline fires in a real cluster — that is the whole reason this tier
exists — so the no-wall-clock-sleeps rule is suspended **for acceptance runs only**. The unit and
envtest tiers stay clock-injected and sleep-free, and nothing here weakens them.

**The CI job always starts, and decides in a fail-closed first step.** GitHub's `paths:` filter is
not used: a filtered job that never runs leaves a required status check permanently unsatisfied
under branch protection. The step compares the pull request against its base and skips the cluster
only for a documentation-only change; a diff that errors, or that lists no files at all, runs the
proof anyway.

## Alternatives considered
- **Envtest alone, with the injected clock.** Rejected: that is precisely the evidence M5a already
  had. The map's Hotspot 1 records what it costs — M1's `Progressing` logic passed every envtest
  case and sat wedged at `Ready=True` on a live cluster.
- **`paths:` on the workflow's `on:`.** Rejected twice over: GitHub has no per-job `paths:`, so it
  would filter build-test and lint too, and it makes the check unsatisfiable under branch
  protection.
- **Install CNPG and Redpanda so the stack can reach Ready.** Rejected: minutes of setup to prove
  two third-party operators, and neither claim under test needs a converged stack.

## Consequences
This **discharges the live-run debt M5a shipped without** — Hotspot 1 named it "the first debt to
pay in M5b" — and it is the first live acceptance run this repository has ever executed; the
app-of-apps and the secrets runbook remain documented-but-not-run.

The price is the slowest job in CI by minutes, and a change to conditions or teardown that now
breaks a check needing a real cluster to reproduce. That is the intended trade.

> **Re-open trigger:** an acceptance claim a bounded wait cannot cover, or the first flake that
> traces to the wait rather than to the code.
