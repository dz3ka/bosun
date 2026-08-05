# Runbooks

Two written procedures for the parts of the GitOps tree nothing here executes,
and the pointers to the one runbook that lives elsewhere: the SLO burn-rate
runbook is the [README section](../README.md#slo-burn-rate-alerts) both
generated alert rules name as their `runbook_url`.

## Live acceptance of the app-of-apps — DOCUMENTED, NOT RUN

> ⚠️ **The procedure below has never been executed.** Neither `kind` nor Argo CD
> is installed on the development host, so this is a written procedure, not a
> verified one. Everything upstream of it *is* verified — the render gate runs
> in CI, and the three Application manifests are admitted by a real API server
> in envtest against Argo CD's own vendored CRD. What is unproven is only the
> last mile: that a live Argo CD does with them what they say.

Against a kind cluster with Argo CD already installed in namespace `argocd`:

```bash
# 1. Apply the one object a human applies by hand.
kubectl apply -f config/gitops/argocd/root-app.yaml

# 2. The root should produce two children, in argocd, not in the workload namespaces.
kubectl -n argocd get applications

# 3. Dev syncs itself (automated + prune + selfHeal); stage waits for a human.
kubectl -n argocd get application bosun-env-dev   -o jsonpath='{.status.sync.status}'
kubectl -n argocd get application bosun-env-stage -o jsonpath='{.status.sync.status}'

# 4. The delivered custom resources, one namespace per environment.
kubectl -n bosun-dev get managedapp,paymentstack

# 5. Promote stage by syncing it, once its overlay holds the tag you want.
#    This step is the one that needs the Argo CD CLI as an extra prerequisite;
#    everything above it is plain kubectl.
argocd app sync bosun-env-stage
```

Three things to expect rather than debug:

- **The `PaymentStack` will sit Degraded on a bare kind cluster.** It creates a
  CloudNativePG `Cluster` and Redpanda `Topic`s, and the API server rejects
  those until each operator's CRDs are installed. That is the documented
  behaviour of the manual flow, unchanged by delivering it through Argo —
  expected, not a regression.
- **A live cluster shows `replicas: 1` where the render shows nothing.**
  `storefront` and `ledger` omit `replicas`, so the API server defaults it. A
  server-added default that the render does not contain is not drift.
- **`hack/` is GNU-only.** Between them the two cluster-free scripts use
  `chmod --reference` and `find -printf`, which are fine on Fedora and on
  `ubuntu-latest` and would break on macOS or BSD userland.

## Rotating a secret — DOCUMENTED, NOT RUN

> ⚠️ **The procedure below has never been executed.** There is no External
> Secrets controller, no Vault and no cluster on this development host, so none
> of these commands has been run and nothing here has ever synced a secret. What
> *is* verified: `config/gitops/secrets/` renders under the render gate, and its
> exact bytes are admitted by a real API server in envtest against External
> Secrets' own vendored CRDs, with every asserted field surviving the
> round-trip. That proves the manifests are well-formed. It proves nothing about
> what a live controller does with them.

The pair is one `SecretStore` (`bosun-vault`) and one `ExternalSecret`
(`checkout-payment-gateway`) in namespace `bosun-secrets`. Rotation happens in
Vault; the cluster catches up on the next refresh.

```bash
# 1. Write the new version in Vault. This is the whole rotation — git is untouched.
#    The trailing `-` reads the value from stdin. Passing it as an argument would
#    leave the credential in the shell history and in /proc/<pid>/cmdline, which
#    is the one place this mechanism is not supposed to put it.
vault kv put secret/payments/checkout gateway_api_key=-

# 2. Force an early sync rather than waiting out refreshInterval (1h).
kubectl -n bosun-secrets annotate externalsecret checkout-payment-gateway \
  force-sync="$(date +%s)" --overwrite

# 3. Confirm the ExternalSecret is Ready and refreshed just now.
kubectl -n bosun-secrets get externalsecret checkout-payment-gateway \
  -o jsonpath="{.status.conditions[?(@.type=='Ready')].status}{'\n'}{.status.refreshTime}{'\n'}"

# 4. Restart whatever mounted the old value — a Secret update is not a rollout.
kubectl -n bosun-secrets rollout restart deployment/<consumer>

# 5. Only once step 4 is healthy: revoke the previous version in Vault.
#    `metadata get` lists the versions; destroy the one step 1 superseded and only
#    that one. Deleting the key's metadata would take the new version with it, and
#    the next refresh would replace a working Secret with a 404.
vault kv metadata get secret/payments/checkout
vault kv destroy -versions=<previous-version> secret/payments/checkout
```

**Nothing consumes this Secret yet.** `ManagedApp` has no field that projects
one into a container, so step 4 has no target today and the pair is deliberately
synced by no Argo CD `Application` — see
[ADR-0034](adr/0034-eso-vs-sops-age.md) for the trigger that wires it in. And
note what step 1 is *not*: rotation touches no git object at all, because git
holds a reference and never a value. That is the property the whole mechanism
was chosen for.
