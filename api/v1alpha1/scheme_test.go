package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

// The literals below are deliberately not written in terms of GroupVersion:
// the group and version are the API's public contract, so a change to them must
// break a test rather than silently follow the constant.
const (
	wantGroup   = "platform.bosun.dev"
	wantVersion = "v1alpha1"
)

func TestAddToSchemeRegistersManagedAppKinds(t *testing.T) {
	tests := []struct {
		name  string
		kind  string
		check func(t *testing.T, obj runtime.Object)
	}{
		{
			name: "ManagedApp",
			kind: "ManagedApp",
			check: func(t *testing.T, obj runtime.Object) {
				t.Helper()
				if _, ok := obj.(*ManagedApp); !ok {
					t.Fatalf("scheme.New returned %T, want *ManagedApp", obj)
				}
			},
		},
		{
			name: "ManagedAppList",
			kind: "ManagedAppList",
			check: func(t *testing.T, obj runtime.Object) {
				t.Helper()
				if _, ok := obj.(*ManagedAppList); !ok {
					t.Fatalf("scheme.New returned %T, want *ManagedAppList", obj)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := AddToScheme(scheme); err != nil {
				t.Fatalf("AddToScheme: %v", err)
			}

			obj, err := scheme.New(GroupVersion.WithKind(tc.kind))
			if err != nil {
				t.Fatalf("scheme.New(%s): %v", tc.kind, err)
			}
			tc.check(t, obj)
		})
	}
}

func TestObjectKindsReportsExpectedGroupVersionKind(t *testing.T) {
	tests := []struct {
		name     string
		obj      runtime.Object
		wantKind string
	}{
		{name: "ManagedApp", obj: &ManagedApp{}, wantKind: "ManagedApp"},
		{name: "ManagedAppList", obj: &ManagedAppList{}, wantKind: "ManagedAppList"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := AddToScheme(scheme); err != nil {
				t.Fatalf("AddToScheme: %v", err)
			}

			gvks, unversioned, err := scheme.ObjectKinds(tc.obj)
			if err != nil {
				t.Fatalf("scheme.ObjectKinds(%T): %v", tc.obj, err)
			}
			if unversioned {
				t.Errorf("%T reported as unversioned, want versioned", tc.obj)
			}
			if len(gvks) != 1 {
				t.Fatalf("%T registered under %d kinds (%v), want 1", tc.obj, len(gvks), gvks)
			}

			gvk := gvks[0]
			if gvk.Group != wantGroup {
				t.Errorf("group = %q, want %q", gvk.Group, wantGroup)
			}
			if gvk.Version != wantVersion {
				t.Errorf("version = %q, want %q", gvk.Version, wantVersion)
			}
			if gvk.Kind != tc.wantKind {
				t.Errorf("kind = %q, want %q", gvk.Kind, tc.wantKind)
			}
		})
	}
}
