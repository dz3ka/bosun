# ADR-0031: Promotion rewrites workload images through a kustomize `images:` transformer over a CRD fieldSpec

- **Status:** Accepted · narrowed in part by [ADR-0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md)
- **Date:** 2026-07-31
- **Deciders:** Bogdan Dzekic

## Context
"Promote an image" needs an object of the verb, and the obvious one is wrong here. **There is
no bosun image to promote:** the repo has no `Dockerfile` and CI builds no image
([ADR-0006](0006-out-of-cluster-run-target-no-rbac-markers.md),
[ADR-0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md)), and
`ghcr.io/dz3ka/bosun:v0.1.0` appears exactly once in the tree — as a CRD round-trip literal in
`api/v1alpha1/managedapp_envtest_test.go:185`. What GitOps actually delivers is custom
resources, so what a promotion moves is the **workload images inside them**: `spec.image` on a
`ManagedApp`, and `spec.apps[].image` on a `PaymentStack`.

kustomize will not find those unaided. Its `images:` transformer has built-in paths for
PodSpec-shaped kinds only; against a `ManagedApp` it sees an ordinary string, leaves it alone,
and reports nothing. Whatever mechanism is chosen has to reach into a custom resource.

## Decision
The image paths are declared as a **fieldSpec** in `config/gitops/base/images-fieldspec.yaml`
— `spec/image` for `ManagedApp` and `spec/apps[]/image` for `PaymentStack`, both under group
`platform.bosun.dev` — and loaded by a single `configurations:` entry in
`base/kustomization.yaml`. **Measured: a base's `configurations` are inherited by every
overlay built on it**, so `envs/dev` and `envs/stage` carry only `resources`, `namespace` and
their own one-entry `images:` block. Repeating the fieldSpec per environment would only create
a second copy to forget.

Promotion is `hack/promote-image.sh <env> <image-name> <new-tag>` plus a README procedure, and
**deliberately not a Makefile target** — every target in this Makefile is a zero-argument verb,
and promotion takes three arguments. (`make gitops-render` *is* a target, precisely because it
is a zero-argument verb.) The script rewrites one `newTag` line, re-renders the overlay through
`hack/gitops-render.sh`, and **never runs `kubectl apply`: a promotion is a git commit, not a
cluster write.** A script that pushed the tag at the API server would put running state ahead
of the repository, which is the one failure GitOps exists to prevent.

## Alternatives considered
- **A strategic-merge patch naming one app inside `spec.apps`.** Rejected because it was
  measured to be *destructive*: `spec.apps` is an atomic list with no merge key, so a patch
  listing only `checkout` **replaced the entire list** and silently deleted `ledger`. No error,
  no warning — a rendered manifest one app short.
- **A JSON6902 patch addressing `/spec/apps/0/image`.** Rejected: it works, but it couples the
  overlay to declaration order, and
  [ADR-0029](0029-name-uniqueness-by-cel-not-listtype-map.md) makes that order load-bearing.
  Reordering the spec would then silently promote the wrong app. See
  [ADR-0032](0032-adr-0029-holds-and-atomic-lists-are-not-patched.md), which turns both of
  these measurements into a standing prohibition.

## Consequences
The transformer **rewrites every entry sharing an image name** — measured on `envs/dev`, where
`checkout` and `ledger` both move to `1.29-alpine` from one two-line `images:` block. For a
stack promoted as a unit that is the correct behaviour, not a leak; per-app tags would need
distinct image *names*, at which point the same block gains a second entry and the script's
per-entry scoping already handles it.

Argo CD's `Application` CRD is vendored into `config/crd/vendor/argoproj.io_applications.yaml`
at tag `v3.4.5` so envtest can admit the three hand-written Application manifests
(`internal/controller/gitops_manifests_envtest_test.go`). This **applies**
[ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)'s existing rule —
verbatim body, provenance header, negative control, and deliberately absent from
`config/crd/kustomization.yaml` — rather than deciding anything new; a separate ADR for it was
cut for that reason.

**Residual risk:** a `CustomResourceDefinition` *prunes* fields its schema does not define
rather than rejecting them. The envtest admission check therefore catches a missing or
mistyped **known** field (the round-trip loses it) and does **not** catch a typo in a field
Argo's own schema has never heard of. It proves "Argo will parse this", not "Argo will do what
the comment says".
