// This test exercises no bosun code either. It proves that the three Argo CD
// Application manifests under config/gitops/argocd/ are valid against Argo CD's
// own schema, on a machine where no Argo CD is installed and no cluster is
// reachable: the CRD is vendored into config/crd/vendor (ADR-0023) and envtest's
// API server admits the manifests or does not.
//
// It reads the files with os.ReadFile and decodes the plain bytes. It renders
// nothing — no kustomize, no kubectl, no subprocess at all — because those bytes
// are exactly what Argo CD's repo-server reads for these three objects, so
// anything interposed between the file and the API server would be testing the
// interposer.
//
// The limit of the proof is worth stating, because it is not obvious: a
// CustomResourceDefinition *prunes* fields its schema does not define rather than
// rejecting them. So this catches a missing or misspelled field Argo knows about
// — the round-trip below loses it — and does not catch a typo in a field Argo has
// never heard of. That is accepted; it is the difference between "Argo will parse
// this" and "Argo will do what the comment says".
//
// All three files are covered on purpose, root-app.yaml included. The render gate
// in hack/gitops-render.sh discovers roots by finding kustomization.yaml files, so
// it never sees root-app.yaml — the one object a human applies by hand. This is
// that file's only coverage.
package controller_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// The GroupVersionKind bosun's GitOps tree writes without a typed Go import,
// spelled out as the literals it is for the same reason the third-party GVKs in
// vendored_crds_envtest_test.go are: these three strings are what identifies the
// resource to the API server, and the vendored CRD is the only thing that makes
// them resolvable here at all.
var argoApplicationGVK = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"}

// argoApplicationNamespace is the namespace all three manifests declare. It is
// fixed, not generated like newNamespace's: Applications live beside the Argo CD
// control plane, and overriding it here would mean testing an object the repo
// does not contain.
const argoApplicationNamespace = "argocd"

func TestGitOpsApplicationManifestsAreValid(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)

	// Created once for the whole test rather than per subtest, since the three
	// manifests name the same namespace. An existing namespace is not a failure:
	// the name is fixed rather than generated, so a second run against the same
	// control plane — `go test -count=2` — finds the one the first run created.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: argoApplicationNamespace}}
	if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create namespace %s: %v", argoApplicationNamespace, err)
	}

	// The expectations are restated here rather than read back out of the file:
	// a test that derived them from the same bytes it is checking would pass
	// against any path at all, including a promotion pointed at the wrong overlay.
	for _, tc := range []struct {
		name                 string
		path                 string
		wantName             string
		wantSourcePath       string
		wantDestinationSpace string
		// nil means spec.syncPolicy.automated must be absent after the
		// round-trip, which is a different object to Argo than an automated
		// block whose flags are false: absent means nothing syncs without a
		// human, false means Argo syncs and then neither prunes nor heals.
		wantAutomated *automatedSync
	}{
		{
			// The root syncs its children, but it declares no `automated` block:
			// it is applied by hand and synced by hand, so nothing about it is
			// automatic either.
			name:                 "the hand-applied root Application",
			path:                 filepath.Join("..", "..", "config", "gitops", "argocd", "root-app.yaml"),
			wantName:             "bosun-root",
			wantSourcePath:       "config/gitops/argocd/apps",
			wantDestinationSpace: "argocd",
			wantAutomated:        nil,
		},
		{
			// Dev is the only environment that follows main on its own, and both
			// flags are part of that: prune keeps dev a truthful preview, selfHeal
			// makes hand-editing dev impossible.
			name:                 "the dev environment Application",
			path:                 filepath.Join("..", "..", "config", "gitops", "argocd", "apps", "app-env-dev.yaml"),
			wantName:             "bosun-env-dev",
			wantSourcePath:       "config/gitops/envs/dev",
			wantDestinationSpace: "bosun-dev",
			wantAutomated:        &automatedSync{prune: true, selfHeal: true},
		},
		{
			// The absence here is the promotion gate itself. If an `automated`
			// block ever appeared in stage, stage would follow main like dev and
			// a promotion would stop meaning anything.
			name:                 "the stage environment Application",
			path:                 filepath.Join("..", "..", "config", "gitops", "argocd", "apps", "app-env-stage.yaml"),
			wantName:             "bosun-env-stage",
			wantSourcePath:       "config/gitops/envs/stage",
			wantDestinationSpace: "bosun-stage",
			wantAutomated:        nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := readApplicationManifest(t, tc.path)

			if got := app.GetName(); got != tc.wantName {
				t.Fatalf("metadata.name in %s = %q, want %q", tc.path, got, tc.wantName)
			}
			if got := app.GetNamespace(); got != argoApplicationNamespace {
				t.Fatalf("metadata.namespace in %s = %q, want %q", tc.path, got, argoApplicationNamespace)
			}
			if got := app.GroupVersionKind(); got != argoApplicationGVK {
				t.Fatalf("apiVersion/kind in %s = %s, want %s", tc.path, got, argoApplicationGVK)
			}

			if err := c.Create(ctx, app); err != nil {
				t.Fatalf("create Application from %s: %v", tc.path, err)
			}
			// Removed again so a second pass over the same control plane
			// (`go test -count=2`) creates it rather than colliding with it.
			// Deleted rather than tolerated as already-existing: the name comes
			// from the manifest, so a Create that finds one there is either a
			// re-run or two manifests claiming the same object, and only the
			// delete keeps the second of those an error. The outer ctx is used
			// on purpose — a subtest's own context is cancelled before its
			// cleanups run. Applications carry no finalizer here, so this is
			// not the deletion-blocked case ManagedApp tests deal with.
			t.Cleanup(func() {
				if err := c.Delete(ctx, app); err != nil && !apierrors.IsNotFound(err) {
					t.Errorf("delete Application %q: %v", tc.wantName, err)
				}
			})

			// The Get is the assertion, not a formality: what comes back is what
			// the API server kept after pruning everything Argo's schema does not
			// define, so a field that survives here is a field Argo would read.
			stored := getThirdPartyObject(ctx, t, c, argoApplicationGVK, argoApplicationNamespace, tc.wantName)

			assertNestedString(t, stored, tc.wantSourcePath, "spec", "source", "path")
			assertNestedString(t, stored, tc.wantDestinationSpace, "spec", "destination", "namespace")
			assertAutomatedSync(t, stored, tc.wantAutomated)
		})
	}

	// A table is a list, and a list cannot notice a file nobody wrote a row for:
	// a fourth Application under apps/ would be synced by the root and pinned by
	// nothing here. kustomization.yaml is the root's own resource list and the
	// only non-Application file this directory holds.
	appsDir := filepath.Join("..", "..", "config", "gitops", "argocd", "apps")
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		t.Fatalf("read %s: %v", appsDir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{"app-env-dev.yaml", "app-env-stage.yaml", "kustomization.yaml"}; !slices.Equal(names, want) {
		t.Errorf("%s holds %v, want exactly %v — an Application no case above pins is synced by the root and checked by nothing", appsDir, names, want)
	}
}

// readApplicationManifest decodes one manifest into the unstructured form the
// rest of this suite uses for kinds bosun has no typed import for. The bytes go
// in untouched: no field is injected, no namespace is rewritten.
func readApplicationManifest(t *testing.T, path string) *unstructured.Unstructured {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	object := map[string]any{}
	if err := yaml.Unmarshal(data, &object); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return &unstructured.Unstructured{Object: object}
}

// automatedSync is the shape of spec.syncPolicy.automated that matters here.
// It exists so a test case can say "present, with these flags" or — as nil —
// "absent", which no pair of bools can express.
type automatedSync struct {
	prune    bool
	selfHeal bool
}

// assertAutomatedSync checks the dev/stage asymmetry that is the whole
// mechanical content of a promotion in this tree: dev follows main on its own,
// stage moves only when a human syncs it. It is asserted after the round-trip
// rather than on the file, because an `automated` block Argo's schema did not
// define would be pruned away and the manifest would read as automated while
// behaving as manual.
func assertAutomatedSync(t *testing.T, obj *unstructured.Unstructured, want *automatedSync) {
	t.Helper()

	automated, found, err := unstructured.NestedMap(obj.Object, "spec", "syncPolicy", "automated")
	if err != nil {
		t.Fatalf("read spec.syncPolicy.automated: %v", err)
	}

	if want == nil {
		// Absence, not falseness: an automated block with both flags false still
		// syncs on its own, which is exactly what stage must not do.
		if found {
			t.Errorf("spec.syncPolicy.automated on the stored %s %q = %v, want it absent", obj.GetKind(), obj.GetName(), automated)
		}
		return
	}

	if !found {
		t.Fatalf("spec.syncPolicy.automated not present on the stored %s %q, want prune=%t selfHeal=%t", obj.GetKind(), obj.GetName(), want.prune, want.selfHeal)
	}
	assertNestedBool(t, obj, want.prune, "spec", "syncPolicy", "automated", "prune")
	assertNestedBool(t, obj, want.selfHeal, "spec", "syncPolicy", "automated", "selfHeal")
}

// assertNestedBool separates absent from present-and-false for the same reason
// assertAutomatedSync does: Argo defaults an unset flag to false, so a pruned
// field and a deliberate false are indistinguishable by value alone.
func assertNestedBool(t *testing.T, obj *unstructured.Unstructured, want bool, fields ...string) {
	t.Helper()

	path := strings.Join(fields, ".")
	got, found, err := unstructured.NestedBool(obj.Object, fields...)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !found {
		t.Fatalf("%s not present on the stored %s %q, want %t — the API server pruned it", path, obj.GetKind(), obj.GetName(), want)
	}
	if got != want {
		t.Errorf("%s on the stored %s %q = %t, want %t", path, obj.GetKind(), obj.GetName(), got, want)
	}
}

// assertNestedString reports the missing case separately from the wrong-value
// case, because for a pruning CRD they mean different things: a wrong value is a
// bad manifest, an absent value is a field Argo's schema never defined.
func assertNestedString(t *testing.T, obj *unstructured.Unstructured, want string, fields ...string) {
	t.Helper()

	path := strings.Join(fields, ".")
	got, found, err := unstructured.NestedString(obj.Object, fields...)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !found {
		t.Fatalf("%s not present on the stored %s %q, want %q — the API server pruned it", path, obj.GetKind(), obj.GetName(), want)
	}
	if got != want {
		t.Errorf("%s on the stored %s %q = %q, want %q", path, obj.GetKind(), obj.GetName(), got, want)
	}
}
