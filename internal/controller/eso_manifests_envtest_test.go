// This test exercises no bosun code. It proves that the two External Secrets
// manifests under config/gitops/secrets/ are valid against External Secrets'
// own schema, on a machine where no External Secrets controller is installed,
// no Vault exists and no cluster is reachable: the CRDs are vendored into
// config/crd/vendor (ADR-0023) and envtest's API server admits the manifests or
// does not.
//
// It reads the files with readApplicationManifest — a helper named for its first
// caller but generic in what it does: os.ReadFile plus a decode — the same way
// gitops_manifests_envtest_test.go does and for the same reason: those bytes are
// exactly what a syncing agent would send, so anything interposed between the
// file and the API server would be testing the interposer.
//
// What this does NOT prove, all four worth stating because none is obvious:
//
//   - Nothing about External Secrets' *behaviour*. No controller runs here, no
//     Vault is reached, no Secret is ever synced. This is a schema check.
//   - A CustomResourceDefinition *prunes* fields its schema does not define
//     rather than rejecting them, so a typo in a field ESO never defined
//     survives silently. That is why the assertions below are split into
//     present-with-this-value and absent-entirely: a pruned field and a field
//     the file never had are indistinguishable after the round-trip.
//   - ESO's ExternalSecret v1 schema declares NO required fields under spec at
//     all. The API server would happily admit a spec naming no store. Only the
//     field assertions below catch that; ESO's validating webhook, which would
//     reject it, does not run in envtest.
//   - hack/gitops-render.sh proves these files render as kustomize (:13-16) and
//     never opens a kubeconfig, so it proves nothing about whether an API server
//     would accept what it rendered. This test is the other half of that pair.
package controller_test

import (
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The GroupVersionKinds config/gitops/secrets/ writes without a typed Go import,
// spelled out as the literals they are for the same reason the other third-party
// GVKs in this package are. v1 is the only served version of either kind — ESO
// ships v1beta1 with served: false — so v1 is the only version the API server
// here answers to.
var (
	esoSecretStoreGVK    = schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "SecretStore"}
	esoExternalSecretGVK = schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"}
)

// esoNamespace is the namespace both manifests declare. Like the Argo tests'
// namespace it is fixed rather than generated: rewriting it here would mean
// testing an object the repository does not contain.
const esoNamespace = "bosun-secrets"

func TestESOSecretManifestsAreValid(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)

	// Created once for both subtests, since both manifests name it. An existing
	// namespace is not a failure: the name is fixed, so a second pass over the
	// same control plane — `go test -count=2` — finds the one the first created.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: esoNamespace}}
	if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create namespace %s: %v", esoNamespace, err)
	}

	t.Run("the SecretStore names a Vault reached with a ServiceAccount token", func(t *testing.T) {
		store := readApplicationManifest(t, filepath.Join("..", "..", "config", "gitops", "secrets", "secretstore.yaml"))

		if got := store.GroupVersionKind(); got != esoSecretStoreGVK {
			t.Fatalf("apiVersion/kind = %s, want %s", got, esoSecretStoreGVK)
		}
		if got := store.GetNamespace(); got != esoNamespace {
			t.Fatalf("metadata.namespace = %q, want %q", got, esoNamespace)
		}

		if err := c.Create(ctx, store); err != nil {
			t.Fatalf("create SecretStore: %v", err)
		}
		// Removed again so a second pass creates it rather than colliding with
		// it. The outer ctx on purpose: a subtest's own context is cancelled
		// before its cleanups run. No finalizer is involved, so unlike the
		// ManagedApp cases this delete completes immediately.
		t.Cleanup(func() {
			if err := c.Delete(ctx, store); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete SecretStore %q: %v", store.GetName(), err)
			}
		})

		// The Get is the assertion, not a formality: what comes back is what the
		// API server kept after pruning everything ESO's schema does not define.
		stored := getThirdPartyObject(ctx, t, c, esoSecretStoreGVK, esoNamespace, "bosun-vault")

		assertNestedString(t, stored, "http://vault.vault.svc.cluster.local:8200", "spec", "provider", "vault", "server")
		assertNestedString(t, stored, "bosun-external-secrets", "spec", "provider", "vault", "auth", "kubernetes", "role")

		// Two absences, and together they are the claim README.md makes about
		// this store: the credential is the External Secrets controller's *own*
		// bound ServiceAccount token. A secretRef would make it a static Vault
		// token parked in a Secret instead; a serviceAccountRef would make it a
		// token ESO mints for some other ServiceAccount instead. Neither being
		// present is what makes "the controller's own token" true, so both are
		// asserted here rather than only the one that reads as the scarier
		// alternative.
		for _, ref := range []string{"secretRef", "serviceAccountRef"} {
			if _, found, _ := unstructured.NestedFieldNoCopy(stored.Object, "spec", "provider", "vault", "auth", "kubernetes", ref); found {
				t.Errorf("spec.provider.vault.auth.kubernetes.%s is present on the stored SecretStore, want it absent — auth is the controller's own bound ServiceAccount token", ref)
			}
		}
	})

	t.Run("the ExternalSecret carries references and never values", func(t *testing.T) {
		secret := readApplicationManifest(t, filepath.Join("..", "..", "config", "gitops", "secrets", "externalsecret.yaml"))

		if got := secret.GroupVersionKind(); got != esoExternalSecretGVK {
			t.Fatalf("apiVersion/kind = %s, want %s", got, esoExternalSecretGVK)
		}
		if got := secret.GetNamespace(); got != esoNamespace {
			t.Fatalf("metadata.namespace = %q, want %q", got, esoNamespace)
		}

		if err := c.Create(ctx, secret); err != nil {
			t.Fatalf("create ExternalSecret: %v", err)
		}
		t.Cleanup(func() {
			if err := c.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete ExternalSecret %q: %v", secret.GetName(), err)
			}
		})

		stored := getThirdPartyObject(ctx, t, c, esoExternalSecretGVK, esoNamespace, "checkout-payment-gateway")

		// The link between the two files. Nothing in the cluster cross-checks it
		// — the API server does not resolve secretStoreRef — so renaming either
		// side would otherwise break only at sync time, in a cluster.
		assertNestedString(t, stored, "bosun-vault", "spec", "secretStoreRef", "name")
		// SecretStore, not ClusterSecretStore: the enum admits both and they are
		// different objects, so the wrong one resolves to nothing at sync time.
		assertNestedString(t, stored, "SecretStore", "spec", "secretStoreRef", "kind")
		// A stored "1h0m0s" would mean our line never reached the object and the
		// schema's default answered instead.
		assertNestedString(t, stored, "1h", "spec", "refreshInterval")
		assertNestedString(t, stored, "checkout-payment-gateway", "spec", "target", "name")
		assertNestedString(t, stored, "Owner", "spec", "target", "creationPolicy")
		// Delete, against a schema default of Retain: a synced credential
		// outliving the ExternalSecret that produced it is exactly the orphan
		// this milestone exists to avoid.
		assertNestedString(t, stored, "Delete", "spec", "target", "deletionPolicy")

		// data is a list, which the NestedString path helpers cannot walk, so
		// the one entry is pulled out and checked directly. Exactly one entry:
		// a second key appearing here would be a secret nobody reviewed.
		data, found, err := unstructured.NestedSlice(stored.Object, "spec", "data")
		if err != nil || !found || len(data) != 1 {
			t.Fatalf("spec.data on the stored ExternalSecret = %v (found %t, err %v), want exactly one entry", data, found, err)
		}
		entry, ok := data[0].(map[string]any)
		if !ok {
			t.Fatalf("spec.data[0] on the stored ExternalSecret = %T, want an object", data[0])
		}
		for _, want := range []struct {
			path  []string
			value string
		}{
			{path: []string{"secretKey"}, value: "api-key"},
			{path: []string{"remoteRef", "key"}, value: "payments/checkout"},
			{path: []string{"remoteRef", "property"}, value: "gateway_api_key"},
		} {
			field := strings.Join(want.path, ".")
			got, found, err := unstructured.NestedString(entry, want.path...)
			if err != nil {
				t.Fatalf("read spec.data[0].%s: %v", field, err)
			}
			if !found {
				t.Fatalf("spec.data[0].%s not present on the stored ExternalSecret, want %q — the API server pruned it", field, want.value)
			}
			if got != want.value {
				t.Errorf("spec.data[0].%s on the stored ExternalSecret = %q, want %q", field, got, want.value)
			}
		}

		// The no-literals claim, stated as an absence because that is the only
		// way to state it: a template is the one field where a value written in
		// git would be shaped into the produced Secret. Nothing in this
		// repository shapes the Secret's contents; the remoteRefs above are the
		// whole of what git says about it.
		if _, found, _ := unstructured.NestedFieldNoCopy(stored.Object, "spec", "target", "template"); found {
			t.Errorf("spec.target.template is present on the stored ExternalSecret, want it absent — nothing in git shapes literal values into the Secret")
		}
	})

	// This is the case the vendoring exists for: the API server, not bosun, is
	// what enforces the third-party contract. Every absence asserted above rests
	// on this one, since an absence proves nothing against a schema that was
	// registered but not enforced.
	t.Run("a SecretStore naming two providers is rejected", func(t *testing.T) {
		store := newThirdPartyObject(esoSecretStoreGVK, esoNamespace, "bosun-vault-two-providers", map[string]any{
			"provider": map[string]any{
				"vault": map[string]any{"server": "http://vault.vault.svc.cluster.local:8200"},
				"fake":  map[string]any{"data": []any{map[string]any{"key": "k", "value": "v"}}},
			},
		})

		err := c.Create(ctx, store)
		if err == nil {
			t.Fatal("create SecretStore error = nil, want the provider maxProperties: 1 constraint to reject two providers")
		}
		// Invalid specifically, not merely non-nil: a NotFound here would mean
		// the vendored CRD never installed and this whole file proves nothing.
		if !apierrors.IsInvalid(err) {
			t.Errorf("create SecretStore error = %v, want an Invalid from the CRD's maxProperties validation", err)
		}
	})
}
