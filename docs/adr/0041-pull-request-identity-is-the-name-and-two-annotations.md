# ADR-0041: A pull request's identity lives in the preview's name and two annotations, not in the CRD

- **Status:** Accepted · confirms [ADR-0036](0036-inline-paymentstackspec-template-and-a-ttl-in-whole-minutes.md)
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
`PreviewEnvironmentSpec` has exactly two fields — `ttlMinutes` and an inline `template`
([ADR-0036](0036-inline-paymentstackspec-template-and-a-ttl-in-whole-minutes.md)) — and neither
says which pull request the environment is for. CI needs that identity twice over: the *same* pull
request must render the *same* object name, so a second push updates one environment rather than
accumulating one per commit; and a human reading `kubectl get previewenvironment` has to be able
to tell whose it is.

The obvious move is to add the fields. The obvious move is also the one this repo's own rule
forbids: a field the reconciler never reads is a promise the operator does not keep.

## Decision
Identity is **derived into the object's name**, and the CRD is not touched.

	previewName = trunc(slug(repository), 30) + "-" + sha256hex(repository)[:8] + "-pr-" + N

Three properties earn each part. It **fits the budget**: the longest name this produces is
30+1+8+4+7 = 50, comfortably inside the 56 characters left once the controller appends the child
stack's `--stack` suffix to a 63-character label value. It **preserves the `--` invariant**:
`slugify` collapses runs of separators to a single dash, so no doubled dash can appear inside the
name, and the joint [ADR-0024](0024-flat-app-list-with-deterministic-child-names.md) and
[ADR-0037](0037-the-preview-environments-stack-is-never-adopted.md) parse child names by stays
unambiguous. And it is **injective where truncation alone is not**: the digest is taken over the
raw repository string, so two repositories that slug to the same thirty characters still differ.
The head SHA is deliberately absent — it moves every push, and the apply must be an update.

The raw values travel as annotations, `platform.bosun.dev/repository` and
`platform.bosun.dev/head-sha`. Neither could be a label: a label value may not contain the `/` an
`owner/name` repository carries.

## Alternatives considered
- **Add `spec.repository` and `spec.pullRequest`.** Rejected: the reconciler would read neither,
  and both would be *mutable* — a spec edit could then disagree with the name that was derived
  from it, with no mechanism to say which one is right.
- **The slug alone, no digest.** Rejected: thirty characters collide easily inside one
  organisation, and a collision here means two pull requests silently sharing one environment.
- **A `pull-request` label, for selection.** Considered and cut. Its only reader would be the
  close-the-PR teardown [ADR-0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md)
  defers — a selector for a query nothing makes.

## Consequences
ADR-0036's two-field spec stands, so this cost nothing in schema: no `make manifests`, no new
validation, no second CRD to keep in step.

Identity is **queryable but not selectable**. The annotations answer "whose is this?" through
`kubectl get -o jsonpath`; nothing can list previews *by* pull request until a label exists, and
the trigger for adding one is named above.

The naming rule lives in `internal/preview` as a pure function and is deliberately implemented
nowhere else — `hack/preview-up.sh` reads the name back out of `kubectl apply -o name` rather than
recomputing it in bash, so there is one implementation to keep correct rather than two.

> **Re-open trigger:** the first consumer that must *select* previews by pull request — a teardown
> workflow, a dashboard, a per-PR quota.
