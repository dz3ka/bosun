package v1alpha1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// int32Ptr exists because Replicas is a *int32: the pointer is what lets the
// API distinguish "unset, apply the default" from an explicit zero.
func int32Ptr(n int32) *int32 { return &n }

// sampleApp returns a ManagedApp whose every deep field (pointer, map) is
// populated, so a shallow copy of any of them is observable.
func sampleApp() ManagedApp {
	return ManagedApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "checkout",
			Namespace: "default",
			Labels:    map[string]string{"tier": "web"},
		},
		Spec: ManagedAppSpec{
			Image:    "nginx:1.27",
			Replicas: int32Ptr(3),
		},
	}
}

func TestManagedAppDeepCopyIsIndependentOfSource(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ManagedApp)
	}{
		{
			name:   "replicas pointer",
			mutate: func(app *ManagedApp) { *app.Spec.Replicas = 99 },
		},
		{
			name:   "labels map",
			mutate: func(app *ManagedApp) { app.Labels["tier"] = "cache" },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			source := sampleApp()
			copied := source.DeepCopy()

			tc.mutate(copied)

			pristine := sampleApp()
			if *source.Spec.Replicas != *pristine.Spec.Replicas {
				t.Errorf("source Replicas = %d, want %d", *source.Spec.Replicas, *pristine.Spec.Replicas)
			}
			if source.Spec.Image != pristine.Spec.Image {
				t.Errorf("source Image = %q, want %q", source.Spec.Image, pristine.Spec.Image)
			}
			if source.Labels["tier"] != pristine.Labels["tier"] {
				t.Errorf("source label tier = %q, want %q", source.Labels["tier"], pristine.Labels["tier"])
			}
			if source.Spec.Replicas == copied.Spec.Replicas {
				t.Error("source and copy share the Replicas pointer, want distinct allocations")
			}
		})
	}
}

func TestManagedAppDeepCopyPreservesNilReplicas(t *testing.T) {
	source := ManagedApp{Spec: ManagedAppSpec{Image: "nginx:1.27"}}

	copied := source.DeepCopy()

	if copied.Spec.Replicas != nil {
		t.Errorf("copied Replicas = %d, want nil", *copied.Spec.Replicas)
	}
	if copied.Spec.Image != source.Spec.Image {
		t.Errorf("copied Image = %q, want %q", copied.Spec.Image, source.Spec.Image)
	}
}

func TestManagedAppListDeepCopyIsIndependentOfSource(t *testing.T) {
	source := ManagedAppList{Items: []ManagedApp{sampleApp()}}

	copied := source.DeepCopy()
	copied.Items[0].Spec.Image = "redis:8"
	*copied.Items[0].Spec.Replicas = 99
	copied.Items = append(copied.Items, sampleApp())

	pristine := sampleApp()
	if len(source.Items) != 1 {
		t.Fatalf("source item count = %d, want 1", len(source.Items))
	}
	if got := source.Items[0].Spec.Image; got != pristine.Spec.Image {
		t.Errorf("source item Image = %q, want %q", got, pristine.Spec.Image)
	}
	if got := *source.Items[0].Spec.Replicas; got != *pristine.Spec.Replicas {
		t.Errorf("source item Replicas = %d, want %d", got, *pristine.Spec.Replicas)
	}
}

func TestDeepCopyObjectReturnsSameConcreteType(t *testing.T) {
	tests := []struct {
		name   string
		source runtime.Object
		check  func(t *testing.T, copied runtime.Object)
	}{
		{
			name:   "ManagedApp",
			source: func() runtime.Object { app := sampleApp(); return &app }(),
			check: func(t *testing.T, copied runtime.Object) {
				t.Helper()
				app, ok := copied.(*ManagedApp)
				if !ok {
					t.Fatalf("DeepCopyObject returned %T, want *ManagedApp", copied)
				}
				if app.Spec.Image != sampleApp().Spec.Image {
					t.Errorf("copied Image = %q, want %q", app.Spec.Image, sampleApp().Spec.Image)
				}
			},
		},
		{
			name:   "ManagedAppList",
			source: &ManagedAppList{Items: []ManagedApp{sampleApp()}},
			check: func(t *testing.T, copied runtime.Object) {
				t.Helper()
				list, ok := copied.(*ManagedAppList)
				if !ok {
					t.Fatalf("DeepCopyObject returned %T, want *ManagedAppList", copied)
				}
				if len(list.Items) != 1 {
					t.Fatalf("copied item count = %d, want 1", len(list.Items))
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			copied := tc.source.DeepCopyObject()
			if copied == tc.source {
				t.Fatal("DeepCopyObject returned the source object, want a new one")
			}
			tc.check(t, copied)
		})
	}
}
