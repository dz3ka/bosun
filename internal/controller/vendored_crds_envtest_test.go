// These tests exercise no bosun code. They prove the test environment itself:
// that the third-party CRDs vendored into config/crd/vendor are installed in
// envtest's API server, and that the API server is enforcing their schemas rather
// than storing whatever it is sent.
//
// That distinction is the whole reason the schemas are vendored. Bosun writes
// CloudNativePG Clusters and Redpanda Topics as *unstructured.Unstructured and
// takes no typed Go import on either project, so nothing in this repo would catch
// a malformed write. Without the vendored CRDs the API server would reject those
// writes with a NotFound for an unregistered kind — an error, and therefore
// indistinguishable from real validation to any test that only asserts "create
// failed". The rejection case below asserts an Invalid specifically, so it cannot
// pass against an API server that has never heard of a Topic.
package controller_test

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The two GroupVersionKinds bosun writes without a typed Go import, spelled out
// as the literals they are for the same reason the event reasons in
// managedapp_envtest_test.go are restated there: what identifies a resource to the
// API server is these three strings, and the vendored CRDs are the only thing that
// makes them resolvable at all.
var (
	cnpgClusterGVK   = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	redpandaTopicGVK = schema.GroupVersionKind{Group: "cluster.redpanda.com", Version: "v1alpha2", Kind: "Topic"}
)

func TestVendoredThirdPartyCRDsAreInstalled(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	t.Run("a minimal CloudNativePG Cluster round-trips", func(t *testing.T) {
		// spec.instances is the CRD's only required field, so this is the smallest
		// Cluster the API server will accept.
		cluster := newThirdPartyObject(cnpgClusterGVK, namespace, "vendored-cnpg-cluster", map[string]any{
			"instances": int64(1),
		})
		if err := c.Create(ctx, cluster); err != nil {
			t.Fatalf("create CNPG Cluster: %v", err)
		}

		stored := getThirdPartyObject(ctx, t, c, cnpgClusterGVK, namespace, "vendored-cnpg-cluster")
		instances, found, err := unstructured.NestedInt64(stored.Object, "spec", "instances")
		if err != nil {
			t.Fatalf("read spec.instances: %v", err)
		}
		if !found {
			t.Fatal("spec.instances not present on the stored Cluster, want 1")
		}
		if instances != 1 {
			t.Errorf("spec.instances = %d, want 1", instances)
		}
	})

	t.Run("a Redpanda Topic naming a cluster round-trips", func(t *testing.T) {
		// The topic's name is metadata.name. spec.partitions and
		// spec.replicationFactor are optional; spec.cluster.clusterRef.name is not
		// really optional — two CEL rules together require it, one on spec (cluster
		// or kafkaApiSpec) and one on spec.cluster (clusterRef or
		// staticConfiguration).
		topic := newThirdPartyObject(redpandaTopicGVK, namespace, "vendored-redpanda-topic", map[string]any{
			"cluster": map[string]any{
				"clusterRef": map[string]any{"name": "payments"},
			},
		})
		if err := c.Create(ctx, topic); err != nil {
			t.Fatalf("create Redpanda Topic: %v", err)
		}

		stored := getThirdPartyObject(ctx, t, c, redpandaTopicGVK, namespace, "vendored-redpanda-topic")
		name, found, err := unstructured.NestedString(stored.Object, "spec", "cluster", "clusterRef", "name")
		if err != nil {
			t.Fatalf("read spec.cluster.clusterRef.name: %v", err)
		}
		if !found {
			t.Fatal("spec.cluster.clusterRef.name not present on the stored Topic, want \"payments\"")
		}
		if name != "payments" {
			t.Errorf("spec.cluster.clusterRef.name = %q, want %q", name, "payments")
		}
	})

	// This is the case the vendoring exists for: the API server, not bosun, is what
	// enforces the third-party contract. spec is sent as an explicit empty object
	// because the CRD does not require spec at all, and a CEL rule on an absent
	// field never runs.
	t.Run("a Redpanda Topic naming no cluster is rejected", func(t *testing.T) {
		topic := newThirdPartyObject(redpandaTopicGVK, namespace, "vendored-redpanda-topic-no-cluster", map[string]any{})

		err := c.Create(ctx, topic)
		if err == nil {
			t.Fatal("create Redpanda Topic error = nil, want the CEL rule requiring cluster or kafkaApiSpec to reject it")
		}
		// Invalid specifically, not merely non-nil: a NotFound here would mean the
		// vendored CRD never installed and the test is proving nothing.
		if !apierrors.IsInvalid(err) {
			t.Errorf("create Redpanda Topic error = %v, want an Invalid from the CRD's CEL validation", err)
		}
	})
}

// newThirdPartyObject builds the unstructured form bosun itself uses for kinds it
// writes but does not own: a GVK, a name, and a spec map, with no typed Go
// dependency on the project that defines the kind.
func newThirdPartyObject(gvk schema.GroupVersionKind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func getThirdPartyObject(ctx context.Context, t *testing.T, c client.Client, gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	t.Helper()

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		t.Fatalf("get %s %s/%s: %v", gvk.Kind, namespace, name, err)
	}
	return obj
}
