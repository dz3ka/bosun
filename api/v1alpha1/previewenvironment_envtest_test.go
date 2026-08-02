// These tests exercise the PreviewEnvironment API through the same real API
// server as the ManagedApp and PaymentStack cases next door, and for the same
// reason: the behaviour under test — defaulting and validation from the
// kubebuilder markers — lives in the CRD schema the API server enforces, not in
// Go code. The control plane, the client and the skip-without-assets helper all
// come from the package's single TestMain in managedapp_envtest_test.go.
package v1alpha1_test

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

func newPreviewEnvironment(spec platformv1alpha1.PreviewEnvironmentSpec) *platformv1alpha1.PreviewEnvironment {
	return &platformv1alpha1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "bosun-test-",
			Namespace:    testNamespace,
		},
		Spec: spec,
	}
}

// The template is an inlined PaymentStackSpec, so a preview environment that
// sets no optional field anywhere must come back fully populated: its own
// ttlMinutes from this CRD's marker, and every template default from the
// PaymentStack markers copied into this CRD's schema by controller-gen. The
// second half is the one worth measuring — the defaults on the PaymentStack CRD
// do nothing for an object of this kind, so this asserts the inlined copy, not
// the original. Whoever templates the child stack dereferences these without a
// nil check, and that is only safe because the API server fills them in on write.
func TestPreviewEnvironmentDefaultsEveryOptionalField(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)

	created := newPreviewEnvironment(platformv1alpha1.PreviewEnvironmentSpec{Template: minimalStackSpec()})
	if err := c.Create(ctx, created); err != nil {
		t.Fatalf("create PreviewEnvironment: %v", err)
	}

	var stored platformv1alpha1.PreviewEnvironment
	if err := c.Get(ctx, client.ObjectKeyFromObject(created), &stored); err != nil {
		t.Fatalf("get PreviewEnvironment %s: %v", created.Name, err)
	}

	if stored.Spec.TTLMinutes == nil {
		t.Error("stored ttlMinutes = nil, want the API server to have defaulted it to 60")
	} else if *stored.Spec.TTLMinutes != 60 {
		t.Errorf("stored ttlMinutes = %d, want 60", *stored.Spec.TTLMinutes)
	}

	app := stored.Spec.Template.Apps[0]
	if app.Replicas == nil {
		t.Error("stored template.apps[0].replicas = nil, want the API server to have defaulted it to 1")
	} else if *app.Replicas != 1 {
		t.Errorf("stored template.apps[0].replicas = %d, want 1", *app.Replicas)
	}
	if app.Port == nil {
		t.Error("stored template.apps[0].port = nil, want the API server to have defaulted it to 8080")
	} else if *app.Port != 8080 {
		t.Errorf("stored template.apps[0].port = %d, want 8080", *app.Port)
	}

	if stored.Spec.Template.Database.Instances == nil {
		t.Error("stored template.database.instances = nil, want the API server to have defaulted it to 1")
	} else if *stored.Spec.Template.Database.Instances != 1 {
		t.Errorf("stored template.database.instances = %d, want 1", *stored.Spec.Template.Database.Instances)
	}
	if stored.Spec.Template.Database.StorageSize == nil {
		t.Error(`stored template.database.storageSize = nil, want the API server to have defaulted it to "1Gi"`)
	} else if *stored.Spec.Template.Database.StorageSize != "1Gi" {
		t.Errorf("stored template.database.storageSize = %q, want %q", *stored.Spec.Template.Database.StorageSize, "1Gi")
	}

	topic := stored.Spec.Template.Messaging.Topics[0]
	if topic.Partitions == nil {
		t.Error("stored template.messaging.topics[0].partitions = nil, want the API server to have defaulted it to 1")
	} else if *topic.Partitions != 1 {
		t.Errorf("stored template.messaging.topics[0].partitions = %d, want 1", *topic.Partitions)
	}
	if topic.ReplicationFactor == nil {
		t.Error("stored template.messaging.topics[0].replicationFactor = nil, want the API server to have defaulted it to 1")
	} else if *topic.ReplicationFactor != 1 {
		t.Errorf("stored template.messaging.topics[0].replicationFactor = %d, want 1", *topic.ReplicationFactor)
	}
}

// The negative control the defaults assertion above rests on. A CRD schema
// PRUNES fields it does not define rather than rejecting them, so "the server
// stored what we expect" is vacuous unless something proves the schema is
// present and enforced. A zero TTL is also the case the pointer exists for: an
// explicit 0 is a distinct value from an omitted field, so it reaches Minimum=1
// and is rejected instead of being silently replaced by the default 60 — which
// is what a plain int32 would have done, admitting an environment that expires
// the moment it is created.
func TestPreviewEnvironmentRejectsZeroTTL(t *testing.T) {
	c := envtestClient(t)

	ttl := int32(0)
	err := c.Create(t.Context(), newPreviewEnvironment(platformv1alpha1.PreviewEnvironmentSpec{
		TTLMinutes: &ttl,
		Template:   minimalStackSpec(),
	}))
	if err == nil {
		t.Fatal("create succeeded, want the API server to reject ttlMinutes: 0")
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("create error = %v, want an Invalid (schema validation) error", err)
	}
}
