# ADR-0040: A preview environment is applied directly by CI, and never committed to `config/gitops`

- **Status:** Accepted · narrows [ADR-0031](0031-promotion-rewrites-workload-images-via-an-images-transformer.md) in part
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
Everything bosun delivers, it delivers through git. `config/gitops/` holds the custom resources
([ADR-0030](0030-app-of-apps-manages-custom-resources-not-the-operator.md)) and
[ADR-0031](0031-promotion-rewrites-workload-images-via-an-images-transformer.md) states the rule
in as many words: **a promotion is a git commit, not a cluster write** — `hack/promote-image.sh`
has no `kubectl apply` on purpose, because running state ahead of the repository is the one
failure GitOps exists to prevent.

A preview environment is the first object in this tree that cannot obey that rule, and the reason
is mechanical rather than a matter of taste. `envs/dev` is synced by an Argo CD `Application` with
`automated` + `selfHeal`, and a `PreviewEnvironment` committed under such an Application would be
**recreated the instant the TTL controller deleted it** — to Argo the operator's expiry delete is
drift, and undoing drift is exactly selfHeal's job. The result is an infinite create/expire loop,
once per TTL, forever, escapable only by a commit.

## Decision
Previews are applied **directly at the API server** by CI: `hack/preview-up.sh` renders the
manifest and runs `kubectl apply`, and `.github/workflows/preview-environment.yml` calls that
script unchanged. A `PreviewEnvironment` never enters `config/gitops/`, never appears in the
app-of-apps, and is not a sixth root of the render gate.

**Teardown stays TTL-only.** Closing the pull request deletes nothing; the deadline does
([ADR-0035](0035-a-deadline-is-a-timer-not-a-watch.md)). M5b deliberately ships no
close-the-PR teardown path.

## Alternatives considered
- **Commit the preview and let Argo deliver it.** Rejected on the loop above. Turning `selfHeal`
  off only trades it for the opposite defect: the expired object is gone from the cluster and
  still in git, so the tree describes an environment that does not exist until a second commit
  removes it — and the TTL, the whole point of the feature, then reports to nobody.
- **A sixth kustomize root, excluded from the app-of-apps.** Rejected: it buys the delivery-shaped
  tree with none of the delivery. Someone still has to apply it, and a throwaway environment
  belonging to one branch would sit in the trunk's history permanently.
- **A `pull_request: closed` teardown workflow in M5b.** Deferred, not refused. The TTL is a
  guarantee the cluster keeps on its own; a workflow is a best-effort second one that fails
  exactly where the apply already fails (a fork PR has no `kubeconfig` secret), and it would be
  the only thing making the environment's name a query rather than a derivation.

## Consequences
ADR-0031's Status line gains `narrowed in part by ADR-0040`; its body stands unchanged. The
narrowing is one object shape only — a `PreviewEnvironment`, which belongs to a pull request and
outlives nothing. Promotion, the base and both overlays are untouched, and `hack/preview-up.sh` is
still the only script here that applies.

The cost is that previews are **invisible to git**: the record that one existed is the cluster,
the CI log, and the annotations the object carries
([ADR-0041](0041-pull-request-identity-is-the-name-and-two-annotations.md)). And a merged or
abandoned pull request's environment lives out its remaining TTL — up to a week, if a caller
passes the `Maximum=10080` this API allows.

> **Re-open trigger:** the first preview that must outlive its TTL, or a delivery path that can
> express "deleted on purpose" to Argo rather than having it read as drift.
