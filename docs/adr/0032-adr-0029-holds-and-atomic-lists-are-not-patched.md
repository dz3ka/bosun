# ADR-0032: ADR-0029's re-open trigger has not fired, and atomic lists may not be patched per entry

- **Status:** Accepted
- **Date:** 2026-07-31
- **Deciders:** Bogdan Dzekic

## Context
[ADR-0029](0029-name-uniqueness-by-cel-not-listtype-map.md) kept `spec.apps` and
`spec.messaging.topics` on the default `atomic` merge strategy — uniqueness enforced by a CEL
`self.all(...)` rule rather than `listType=map` — because declaration order is load-bearing in
exactly one place: which not-ready child the stack's aggregate `Ready` message names first. It
then wrote down the condition under which that decision must be re-argued:

> **Re-open trigger:** the first consumer that must patch a single `apps` or `topics` entry
> without sending the list whole — a second field manager, or a GitOps tool doing per-entry
> patches.

M4a introduces a GitOps tool. The trigger names one explicitly, so it has to be answered rather
than assumed away, and the answer decides whether M4a can ship without reopening the API.

## Decision
**The trigger has not fired. ADR-0029 stays exactly as written.** Kustomize is a GitOps tool,
but it is not "a GitOps tool doing per-entry patches", for a mechanical reason:

- Kustomize renders **client-side into a complete document**. `kubectl kustomize
  config/gitops/envs/dev` emits a whole `PaymentStack`, both `apps` entries present and in
  declaration order. Nothing partial is ever produced.
- Argo CD then applies **that whole object** under a single field manager. The atomic list is
  sent whole on every sync, which is the precondition 0029 relies on, not a violation of it.
- The one place an overlay could have reached inside the list — moving an image tag — does not
  reach inside it at all: [ADR-0031](0031-promotion-rewrites-workload-images-via-an-images-transformer.md)
  rewrites the tag through an `images:` transformer over a fieldSpec, which visits every entry
  and preserves the list it rewrites.

So no second field manager exists, no entry is addressed by name or by index, and order is
preserved end to end. There is nothing here to pay for.

The second half of this decision is the **prohibition** that ADR-0031's measurements earned:

> **No strategic-merge patch and no positional JSON6902 patch may target `spec.apps` or
> `spec.messaging.topics`** — in `config/gitops/`, or anywhere else.

Both failure modes were reproduced, not reasoned about. A strategic-merge patch naming one app
**replaced the whole list and silently deleted the other entry** — atomic lists have no merge
key, so a partial list *is* the new list, and the render succeeds with an app missing. A
JSON6902 patch at `/spec/apps/0/image` works today and breaks the day someone reorders the
spec, which ADR-0029 makes an ordinary, sanctioned edit.

## Alternatives considered
- **Treat the trigger as fired and move the lists to `listType=map` now.** Rejected: it would
  pay ADR-0029's stated price — an explicit priority field, or a status message reporting every
  offender instead of the first — to buy per-entry patching that nothing in this repo performs.
- **Leave the prohibition implicit, as comments in the two overlay files.** Rejected: the
  comments exist (`config/gitops/base/images-fieldspec.yaml` says it well), but a comment in a
  file explains why *that* file is shaped as it is. The next person reaching for a patch will
  be writing a new file, and will rediscover the silent deletion the expensive way.

## Consequences
ADR-0029 is **confirmed, not amended** — no `Supersedes`, `Amends in part` or `Narrows in
part` relationship holds, because nothing about its decision, its scope or its trigger changes.
Its trigger stays armed for the next candidate: a controller, a policy engine or a second
operator that patches one entry of either list.

The prohibition costs the ability to vary a single app between environments by patching it.
That is not free — a future "dev runs `checkout` at a different tag than `ledger`" needs
distinct image names in the base, or an environment-specific base, rather than a two-line
patch. The alternative on offer is a patch mechanism that deletes data without saying so, and
the trade is not close.
