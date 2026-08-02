# ADR-0043: The untrusted checkout is never an ancestor of bosun's module root

- **Status:** Accepted
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
M5b's reusable workflow ([ADR-0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md))
runs two repositories' contents in one workspace: bosun's tooling, which is trusted, and the
calling pull request's tree, which by definition is not — a preview environment exists to stand up
code somebody proposed. The first cut put the caller at the workspace root and bosun in a nested
`.bosun`, and ran `hack/preview-up.sh` from there.

That layout is exploitable, and the security review round reproduced it end to end rather than
arguing it. The `go` tool searches *parent* directories for a `go.work`. A pull request that commits
a root-level `go.work` with a `replace` directive pointing at its own code makes
`go run ./cmd/preview-manifest` build and execute that code — in a step that holds `KUBECONFIG` for
a live cluster in its environment, and next to a `.git/config` still carrying a `GITHUB_TOKEN`,
because `actions/checkout` persists credentials by default. Untrusted content sitting above a module
root is not a Go quirk to be patched around at one call site; it is the wrong shape.

## Decision
The checkout roles are inverted. **bosun takes the workspace root; the caller's pull-request code
goes to `path: .caller`.** The invariant is this ADR's title: untrusted content is never an ancestor
of bosun's module root, so there is no directory an attacker controls for the `go` tool's upward
search to find.

Three properties fall out of the layout, and each is load-bearing:

- **The failure mode is inverted.** `actions/checkout` clears its destination before it fetches, and
  only the root checkout can clear anything of the other's. Reorder the two steps and bosun's
  checkout wipes the caller's tree, the template is not found, and the job **fails loudly** — where
  the old layout would have quietly regressed to the vulnerable arrangement.
- **The leading dot in `.caller` is deliberate.** `go help packages` excludes path elements
  beginning with `.` or `_` from package patterns, so a `./...` added to this job later cannot
  compile the pull request's code even by accident.
- **`persist-credentials: false` on both checkouts**, so the token is not left in either tree for
  anything that does reach the filesystem.

The workflow's **public interface is unchanged**: `template-path` is still documented and resolved
relative to the caller's checkout, with the job joining `${GITHUB_WORKSPACE}/.caller/` onto it.
Calling repositories need no edit for this.

## Alternatives considered
- **`GOWORK=off` alone, set in the workflow YAML.** Rejected on three counts. The destination
  directory would still be attacker-populated, so the mitigation would be a single variable standing
  between a pull request and code execution. The safety property would reduce to "the order of steps
  in a YAML file", with no test guarding it and nothing that fails when it is disturbed. And the set
  of files Go searches ancestors for is a **moving target** — `go.work` arrived in Go 1.18,
  workspace vendoring in 1.22 — so naming one file is a patch against one release, not a posture.
  `GOWORK=off` is still adopted, as defence in depth and in the script rather than the YAML; that is
  [ADR-0044](0044-the-render-disables-go-workspace-mode.md).
- **Check bosun out somewhere outside `$GITHUB_WORKSPACE`.** Unreachable rather than unattractive:
  `actions/checkout` documents `path:` as relative to `$GITHUB_WORKSPACE` and rejects paths that
  escape it. There is no supported placement outside the workspace to have this argument about.

## Consequences
The workspace layout is now a security boundary, and it reads like one: the comment above the two
checkout steps states the invariant, why the order follows from it, and what breaks if it is
disturbed. A reviewer of a future edit to that job has the reason in front of them.

The cost is a divergence between the two render paths. `hack/preview-e2e.sh` renders locally with
`GITHUB_WORKSPACE="${PWD}"` and **no `.caller` segment**, which is correct there — locally bosun and
the "caller" are one tree, and there is nothing untrusted to separate — but the local and CI layouts
now differ by exactly that one path segment. A template-path bug that lives only in the join is the
kind of thing the e2e cannot see.

This contradicts nothing already decided.
[ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md),
[ADR-0006](0006-out-of-cluster-run-target-no-rbac-markers.md),
[ADR-0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md),
[ADR-0037](0037-the-preview-environments-stack-is-never-adopted.md) and
[ADR-0040](0040-a-preview-is-applied-by-ci-and-never-committed-to-gitops.md) are all silent on
checkout layout; the prior ordering rationale existed only as a comment in the workflow, which this
change rewrote.

> **Re-open trigger:** a requirement that bosun's tooling read the caller's tree with a Go package
> pattern, or an `actions/checkout` release that changes what `path:` may point at.
