// The one test in this package's cluster-facing half that needs no cluster.
//
// Everything else in paymentstack_controller.go talks to an API server and is
// tested against a real one in paymentstack_envtest_test.go. ownsIfServed is the
// exception: its interesting branch is a *shape* of cluster — one where a CRD is
// absent — and an envtest control plane has all five vendored CRDs installed, so
// the branch is unreachable there. A hand-seeded RESTMapper is the only way to
// state that case, and it is also the whole reason the helper takes a mapper
// rather than the manager it came from.
package controller

import (
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// A cluster with bosun's own CRDs and neither vendored operator — `make dev-up
// && make dev-install` exactly. The watch is skipped and the manager still
// starts, which is what the nil builder proves: registering an Owns() on it would
// dereference nil and panic rather than quietly return.
func TestOwnsIfServedSkipsAKindTheClusterDoesNotServe(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{platformv1alpha1.SchemeGroupVersion})
	for _, kind := range []string{"PaymentStack", "ManagedApp"} {
		mapper.Add(platformv1alpha1.SchemeGroupVersion.WithKind(kind), meta.RESTScopeNamespace)
	}

	b, err := ownsIfServed(nil, mapper, logr.Discard(), cnpgClusterGVK)
	if err != nil {
		t.Fatalf("ownsIfServed for an unserved %s: %v, want no error: a cluster without CloudNativePG "+
			"is a supported configuration, not a failed boot", cnpgClusterGVK.Kind, err)
	}
	if b != nil {
		t.Errorf("ownsIfServed returned a builder for an unserved %s, want the one it was given back untouched",
			cnpgClusterGVK.Kind)
	}
}
