# ADR-0034: Secrets arrive through External Secrets, not SOPS+age, and the pair ships un-synced

- **Status:** Accepted · confirms 0024's deferral · extends 0023
- **Date:** 2026-07-31
- **Deciders:** Bogdan Dzekic

## Context
PRD goal 5 and F6 ask that no secret ever land in git, name External Secrets Operator (ESO) and
SOPS+age as the two candidates, and require the trade-off be written down here. The axis that
actually decides it is **what git ends up holding**. SOPS+age puts *encrypted ciphertext* in the
repository: rotation is re-encrypt, commit, resync, and the old blob stays in history forever, so
a key compromise is retroactive over every version ever committed. ESO puts *references* in the
repository — a store, a path, a property name — and the material never enters it at all. The cost
runs the other way: ESO needs a controller and a secret backend, neither of which exists on this
host (no cluster runs here), while SOPS+age needs a keypair and a binary and works offline today.

## Decision
**ESO, un-synced.** The pair — `SecretStore` `bosun-vault` (HashiCorp Vault, Kubernetes
ServiceAccount auth) and `ExternalSecret` `checkout-payment-gateway` — ships in
`config/gitops/secrets/`, a fifth kustomize root in namespace `bosun-secrets` that **no Argo CD
`Application` references**. The un-verifiable half is paid for once, at the point of use; the
history problem is not paid for at all.

**Direction is pull-only**: external backend → Kubernetes `Secret`. The demo credential is an
external payment-gateway key, deliberately *not* CloudNativePG's `<cluster>-app` secret — reading
that back out of the cluster would be a `PushSecret`, the opposite direction, and the two must not
be conflated.

**Why nothing syncs it: there is no consumer.** `desiredDeployment` sets a container's name, image
and ports and nothing else (`internal/controller/managedapp_objects.go:144-149`), so consuming a
`Secret` is Go this milestone excludes. **Wire-in trigger:** the first `ManagedApp` spec field that
projects a `Secret` into the container (`envFrom`). At that point a real consumer exists, and the
pair joins an environment overlay with an `Application` behind it.

This **extends [ADR-0023](0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)**: ESO's
two CRDs are vendored verbatim under the same `config/crd/vendor/`, under the same rules and with
no fetch target. One clause is honestly *adapted* rather than met — bosun takes no Go dependency on
External Secrets, so there is no module-cache copy to `cmp` these bytes against, and the pinned
release tag `v2.8.0` is the sole provenance anchor. Both vendored headers say exactly that. (0023's
prose fixes a count of vendored files that is already stale; ADRs are immutable, so this one cites
the *directory* and no edit to 0023 is owed.)

## Alternatives considered
- **SOPS+age.** Rejected on the history property above. Its real advantage — it runs on a host with
  no cluster — buys verification of a mechanism this repo would then have to unpick.
- **ESO's `fake` provider, to make the pair self-contained.** Rejected: its schema *requires*
  `data`, i.e. literal key/value pairs written into the manifest — secret-shaped material under
  `config/gitops/`, breaking the README's standing "nothing sensitive in git" claim in the very
  commit that exists to support it. Vault + `auth.kubernetes` carries zero credential bytes.
- **Vault auth by `tokenSecretRef`.** Rejected: a `Secret` holding a static Vault token is the
  anti-pattern the whole mechanism exists to remove.
- **AWS or GCP Secrets Manager providers.** Rejected: PRD §3 targets a local kind cluster.
- **Putting the pair in `bosun-dev`/`bosun-stage`.** Rejected: that places permanently un-synced
  objects inside namespaces Argo CD actively reconciles, where "not synced" reads as drift.

## Consequences
**[ADR-0024](0024-flat-app-list-with-deterministic-child-names.md)'s secret-wiring deferral is
confirmed, not superseded.** Its reason — the acceptance bar, not taste — is unchanged: no CNPG
operator runs here and nothing consumes a `Secret`. This ADR chooses the *mechanism* for the day
0024's trigger fires; it does not fire it, and 0024's own status line is untouched.

**What the envtest gate proves.** The exact file bytes in `config/gitops/secrets/` are structurally
valid against ESO's own `v1` schema, admitted by a real envtest API server, and every asserted
field survives that server's pruning round-trip. A third subtest proves the schema is *enforced*
rather than merely registered — a `SecretStore` naming two providers is rejected by
`spec.provider`'s `minProperties: 1, maxProperties: 1` — and every "this field is absent" claim
rests on that.

**What it does not prove, plainly.** (a) Nothing about ESO's *behaviour*: no controller, no Vault
and no sync ran here, so no claim in this repo says a secret was ever delivered. (b) CRDs prune
unknown fields, so a typo in a field ESO never defined survives silently. (c) ESO's `ExternalSecret`
`v1` schema declares **no required fields under `spec` at all** — one naming no store would be
admitted; only the field assertions catch that, and ESO's validating webhook does not run in
envtest. (d) `hack/gitops-render.sh` proves "renders as kustomize", never "an API server accepts
it", and it never opens a kubeconfig.

Two manifest fields depart from the schema's defaults on operational grounds, and say why inline:
`deletionPolicy: Delete` (the default `Retain` leaves a live synced credential in the cluster after
the object explaining it is gone), and `refreshInterval: 1h` spelled out rather than inherited,
because that is the number an operator reads when asking how long a rotated credential takes to
arrive. The rotation runbook lives in the README under GitOps delivery and carries the same
DOCUMENTED-NOT-RUN marker for the same reason: rotation is a Vault write and a cluster read, and
this host has neither.
