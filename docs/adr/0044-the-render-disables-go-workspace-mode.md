# ADR-0044: The render disables Go workspace mode

- **Status:** Accepted · extends [ADR-0043](0043-the-untrusted-checkout-is-never-an-ancestor-of-bosuns-module-root.md)
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
`go run ./cmd/preview-manifest` walks *upwards* from the module root looking for a `go.work`, and
whatever it finds there decides which code is built. In CI that search used to cross the calling
pull request's checkout, which is how the security review's finding worked;
[ADR-0043](0043-the-untrusted-checkout-is-never-an-ancestor-of-bosuns-module-root.md) removes that
ancestor. But the search itself does not stop existing. On a developer's laptop the directory above
a checkout is an ordinary place for a workspace file to sit, and on a runner it is a directory
nobody in this repository named.

The render's output is piped straight into `kubectl apply` against a real cluster. A manifest whose
contents depend on what happens to be parked above the checkout is not a manifest anyone can
reproduce, and the machine where it differs is the machine where it matters.

## Decision
**`export GOWORK=off` lives in `hack/preview-up.sh` (`:35-44`), not in the workflow YAML.**

The placement is the decision. The script is the single render path — CI calls it, a human
reproducing a preview by hand calls it, and the kind end-to-end proof
([ADR-0042](0042-the-ttl-and-the-adoption-refusal-are-proven-on-a-live-cluster.md)) calls it — so
the guard holds everywhere the render happens rather than in the one caller that happened to be
audited. Put the same line in the workflow and the property becomes a function of one job's step
list, invisible to the other two callers and silently lost the first time someone inlines or
reorders it.

**The justification is not only security.** The script's own stated reason is reproducibility: the
manifest that reaches a cluster must not depend on an ancestor directory. The security benefit is
real and is why it was written now, but the line would be correct in a repository with no untrusted
input at all.

**Its relationship to ADR-0043 is defence in depth, and neither is offered as sufficient alone.**
ADR-0043 removes the attacker's ability to place an ancestor file; this ADR removes the toolchain's
willingness to read one. A future edit that disturbs the checkout layout meets this guard; a future
Go release that reads some other ancestor file meets the layout.

## Alternatives considered
- **Rely on the checkout inversion alone.** Rejected: it is one YAML edit away from being untrue,
  and it does nothing for the local and e2e render paths, where a stray workspace file is a
  reproducibility bug regardless of trust.
- **`GOWORK=off` in the workflow's job `env:`.** Rejected for the reason above — it protects the
  caller that was reviewed and no other, and it would leave `hack/preview-up.sh` correct only when
  invoked by CI.
- **`GOFLAGS=-mod=mod` or an equivalent narrowing.** Rejected: it addresses module resolution rather
  than the workspace search, and would leave the ancestor `go.work` in force.

## Consequences
The render is now independent of any workspace file anywhere above it, for every caller. Anyone who
does want to develop `cmd/preview-manifest` inside a Go workspace will find that this script ignores
it, which is the intended trade: the script exists to reproduce what CI did, and CI has no
workspace.

**This is proof rather than assertion.** The implementer built a full code-execution reproduction —
an attacker `go.work` in the parent directory `replace`-ing a real dependency with a copy carrying a
marker-writing `init()`, driven through `hack/preview-up.sh` itself. **Without the export the marker
file was written and the script still exited 0**: the finding, reproduced, succeeding silently.
**With the export there was no marker and the manifest was correct.** The scratch tree was deleted
afterwards, and a `go.work*` search over the repository and its parent directory returns nothing —
confirmed twice, independently.

> **Re-open trigger:** any future Go release that adds another ancestor-searched configuration file.
> `GOWORK=off` answers the workspace search and nothing else, and the point of ADR-0043's layout is
> that this line is not the only thing standing there.
