package preview

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// sampleStackPath is the file CI actually points at: the checked-in PaymentStack
// sample doubles as the preview template, so a change to its shape breaks this
// test before it breaks a pipeline.
var sampleStackPath = filepath.Join("..", "..", "config", "samples", "platform_v1alpha1_paymentstack.yaml")

// samplePreviewPath is a manifest of the wrong kind, used to check that
// LoadTemplate refuses one rather than returning an empty spec.
var samplePreviewPath = filepath.Join("..", "..", "config", "samples", "platform_v1alpha1_previewenvironment.yaml")

func int32Ptr(v int32) *int32 { return &v }

func stringPtr(v string) *string { return &v }

// sampleTemplate is the spec the sample manifest decodes to. Two of its apps
// deliberately share one image name, which is the case a single --image flag has
// to rewrite in both places.
func sampleTemplate() *platformv1alpha1.PaymentStackSpec {
	return &platformv1alpha1.PaymentStackSpec{
		Apps: []platformv1alpha1.PaymentStackApp{
			{Name: "checkout", Image: "nginx:1.27-alpine", Replicas: int32Ptr(2), Port: int32Ptr(80)},
			{Name: "ledger", Image: "nginx:1.27-alpine"},
		},
		Database: platformv1alpha1.PaymentStackDatabase{
			Instances:   int32Ptr(2),
			StorageSize: stringPtr("2Gi"),
		},
		Messaging: platformv1alpha1.PaymentStackMessaging{
			ClusterRef: "payments",
			Topics: []platformv1alpha1.PaymentStackTopic{
				{Name: "payment.authorized", Partitions: int32Ptr(3)},
				{Name: "payment.settled"},
			},
		},
	}
}

// sampleOptions is a set of flags a CI run would produce, with every field
// populated so that a case below can spoil exactly one of them.
func sampleOptions() Options {
	return Options{
		Repository:  "dz3ka/bosun",
		PullRequest: 42,
		HeadSHA:     "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567",
		Namespace:   "previews",
		TTLMinutes:  30,
		Images:      nil,
	}
}

// The sample is decoded as written, not as the API server would complete it:
// omitted optional fields stay nil here, because nothing has defaulted them yet.
// The environment carries the template to the cluster, and the API server fills
// them in on write.
func TestLoadTemplateReadsThePaymentStackSample(t *testing.T) {
	got, err := LoadTemplate(sampleStackPath)
	if err != nil {
		t.Fatalf("LoadTemplate(%q) returned error: %v", sampleStackPath, err)
	}

	if want := sampleTemplate(); !reflect.DeepEqual(got, want) {
		t.Errorf("LoadTemplate(%q) = %+v, want %+v", sampleStackPath, got, want)
	}
}

// A template that cannot be read, is the wrong kind, or carries a field the
// stack spec does not define is an error rather than an empty spec: an empty
// spec would render a preview environment the API server rejects much later,
// with the file that caused it no longer in the message.
func TestLoadTemplateRejectsAnythingThatIsNotAPaymentStack(t *testing.T) {
	unknownFieldPath := filepath.Join(t.TempDir(), "stack.yaml")
	writeFile(t, unknownFieldPath, `apiVersion: platform.bosun.dev/v1alpha1
kind: PaymentStack
metadata:
  name: typo
spec:
  apps:
    - name: checkout
      image: nginx:1.27-alpine
      replicaCount: 2
  database:
    instances: 1
  messaging:
    clusterRef: payments
    topics:
      - name: payment.authorized
`)

	notAKubernetesObjectPath := filepath.Join(t.TempDir(), "notes.yaml")
	writeFile(t, notAKubernetesObjectPath, "just: a mapping\n")

	tests := []struct {
		name string
		path string
	}{
		{name: "a path that does not exist", path: filepath.Join(t.TempDir(), "absent.yaml")},
		{name: "a manifest of another kind", path: samplePreviewPath},
		{name: "a manifest that is not a Kubernetes object at all", path: notAKubernetesObjectPath},
		{name: "a stack carrying a field the spec does not define", path: unknownFieldPath},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadTemplate(tc.path)
			if err == nil {
				t.Fatalf("LoadTemplate(%q) = %+v, want an error", tc.path, got)
			}
			if !strings.Contains(err.Error(), tc.path) {
				t.Errorf("LoadTemplate(%q) error %q does not name the path", tc.path, err)
			}
		})
	}
}

// The environment's identity is all in its metadata: the derived name, the
// namespace CI was told to use, and two annotations. They are annotations and
// not labels because a repository contains a "/", which a label value may not,
// and because the digest inside the name is not something a human can read back.
// There is deliberately no pull-request label: nothing reads one yet.
func TestBuildSetsTheEnvironmentIdentity(t *testing.T) {
	env, err := Build(sampleTemplate(), sampleOptions())
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}

	if want := Name("dz3ka/bosun", 42); env.Name != want {
		t.Errorf("name = %q, want %q", env.Name, want)
	}
	if env.Namespace != "previews" {
		t.Errorf("namespace = %q, want %q", env.Namespace, "previews")
	}

	wantAnnotations := map[string]string{
		"platform.bosun.dev/repository": "dz3ka/bosun",
		"platform.bosun.dev/head-sha":   "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567",
	}
	if !maps.Equal(env.Annotations, wantAnnotations) {
		t.Errorf("annotations = %v, want %v", env.Annotations, wantAnnotations)
	}
	if len(env.Labels) != 0 {
		t.Errorf("labels = %v, want none", env.Labels)
	}

	// The object is piped straight to kubectl apply, which has no scheme to
	// infer these from.
	if env.APIVersion != "platform.bosun.dev/v1alpha1" || env.Kind != "PreviewEnvironment" {
		t.Errorf("apiVersion/kind = %q/%q, want %q/%q",
			env.APIVersion, env.Kind, "platform.bosun.dev/v1alpha1", "PreviewEnvironment")
	}
}

// The template belongs to the caller: CI may render several environments from
// one loaded file, so nothing Build returns may share memory with what it was
// given. Mutating the result here stands in for the second render.
func TestBuildDeepCopiesTheTemplate(t *testing.T) {
	template := sampleTemplate()

	env, err := Build(template, sampleOptions())
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}

	env.Spec.Template.Apps[0].Image = "mutated:0"
	env.Spec.Template.Apps[0].Replicas = int32Ptr(99)
	env.Spec.Template.Apps = append(env.Spec.Template.Apps, platformv1alpha1.PaymentStackApp{Name: "extra", Image: "x:1"})
	env.Spec.Template.Messaging.Topics[0].Name = "mutated"
	*env.Spec.Template.Database.StorageSize = "99Gi"

	if want := sampleTemplate(); !reflect.DeepEqual(template, want) {
		t.Errorf("the caller's template was modified: %+v, want %+v", template, want)
	}
}

// ttlMinutes is a pointer in the CRD so that "unset" and "zero" are different
// answers. Zero here means the caller passed no --ttl, and the field must stay
// nil so the CRD's own default applies; anything outside the CRD's range is
// rejected here rather than by the API server, where the flag that caused it is
// no longer in view.
func TestBuildCarriesTheTTLThrough(t *testing.T) {
	tests := []struct {
		name       string
		ttlMinutes int32
		want       *int32
		wantErr    bool
	}{
		{name: "unset leaves the CRD default to apply", ttlMinutes: 0, want: nil},
		{name: "the schema minimum", ttlMinutes: 1, want: int32Ptr(1)},
		{name: "an ordinary preview", ttlMinutes: 30, want: int32Ptr(30)},
		{name: "the schema maximum, a week", ttlMinutes: 10080, want: int32Ptr(10080)},
		{name: "past the schema maximum", ttlMinutes: 10081, wantErr: true},
		{name: "a negative TTL", ttlMinutes: -1, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options := sampleOptions()
			options.TTLMinutes = tc.ttlMinutes

			env, err := Build(sampleTemplate(), options)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Build with ttlMinutes %d = %+v, want an error", tc.ttlMinutes, env)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build with ttlMinutes %d returned error: %v", tc.ttlMinutes, err)
			}
			if !reflect.DeepEqual(env.Spec.TTLMinutes, tc.want) {
				t.Errorf("spec.ttlMinutes = %v, want %v", env.Spec.TTLMinutes, tc.want)
			}
		})
	}
}

// An override names an image, not an app, exactly as the kustomize images
// transformer this repo already promotes with does (ADR-0031) — so one flag
// rewrites every app running that image, which is what the sample's two apps
// sharing nginx:1.27-alpine are here to prove.
func TestBuildAppliesImageOverridesByImageName(t *testing.T) {
	tests := []struct {
		name   string
		images []string
		want   []string
	}{
		{
			name:   "no overrides leaves the template's images alone",
			images: nil,
			want:   []string{"nginx:1.27-alpine", "nginx:1.27-alpine"},
		},
		{
			name:   "one override rewrites every app sharing the image name",
			images: []string{"nginx=pr-42-abc1234"},
			want:   []string{"nginx:pr-42-abc1234", "nginx:pr-42-abc1234"},
		},
		{
			name:   "a tag containing separators survives intact",
			images: []string{"nginx=v1.2.3-rc.1_build"},
			want:   []string{"nginx:v1.2.3-rc.1_build", "nginx:v1.2.3-rc.1_build"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options := sampleOptions()
			options.Images = tc.images

			env, err := Build(sampleTemplate(), options)
			if err != nil {
				t.Fatalf("Build with images %v returned error: %v", tc.images, err)
			}

			got := make([]string, 0, len(env.Spec.Template.Apps))
			for _, app := range env.Spec.Template.Apps {
				got = append(got, app.Image)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("images = %v, want %v", got, tc.want)
			}
		})
	}
}

// A registry-qualified image keeps its registry: the name is everything before
// the last colon, so only the tag is replaced.
func TestBuildRewritesOnlyTheTagOfAQualifiedImage(t *testing.T) {
	template := sampleTemplate()
	template.Apps[1].Image = "ghcr.io/dz3ka/ledger:1.4.0"

	options := sampleOptions()
	options.Images = []string{"ghcr.io/dz3ka/ledger=pr-42-abc1234"}

	env, err := Build(template, options)
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}

	if want := "ghcr.io/dz3ka/ledger:pr-42-abc1234"; env.Spec.Template.Apps[1].Image != want {
		t.Errorf("image = %q, want %q", env.Spec.Template.Apps[1].Image, want)
	}
	if want := "nginx:1.27-alpine"; env.Spec.Template.Apps[0].Image != want {
		t.Errorf("the unmatched app's image = %q, want %q", env.Spec.Template.Apps[0].Image, want)
	}
}

// An override that matches nothing is a failed render, never a silent no-op: a
// preview that quietly ships the branch's manifest with mainline's image is
// worse than a pipeline that stops and says so.
func TestBuildRejectsMalformedOrUnmatchedImageOverrides(t *testing.T) {
	tests := []struct {
		name   string
		images []string
	}{
		{name: "an image name no app runs", images: []string{"checkout=pr-42-abc1234"}},
		{name: "an app name rather than an image name", images: []string{"ledger=pr-42-abc1234"}},
		{name: "one good override beside one that matches nothing", images: []string{"nginx=a", "redis=b"}},
		{name: "no separator", images: []string{"nginx"}},
		{name: "an empty tag", images: []string{"nginx="}},
		{name: "an empty image name", images: []string{"=pr-42-abc1234"}},
		{name: "an empty entry", images: []string{""}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options := sampleOptions()
			options.Images = tc.images

			env, err := Build(sampleTemplate(), options)
			if err == nil {
				t.Fatalf("Build with images %v = %+v, want an error", tc.images, env)
			}
		})
	}
}

// Build is where CI's flags enter the operator's world, so it is where they are
// checked. Every case here would otherwise reach a cluster as a name nobody can
// trace back, or as an object the API server rejects with the flag long gone.
func TestBuildRejectsMalformedOptions(t *testing.T) {
	tests := []struct {
		name  string
		spoil func(*Options)
	}{
		{name: "an empty repository", spoil: func(o *Options) { o.Repository = "" }},
		{name: "a repository with no owner", spoil: func(o *Options) { o.Repository = "bosun" }},
		{name: "a repository with an empty owner", spoil: func(o *Options) { o.Repository = "/bosun" }},
		{name: "a repository with an empty name", spoil: func(o *Options) { o.Repository = "dz3ka/" }},
		{name: "a repository with three segments", spoil: func(o *Options) { o.Repository = "ghcr.io/dz3ka/bosun" }},
		{name: "a repository with a space in it", spoil: func(o *Options) { o.Repository = "dz3ka/bo sun" }},
		{name: "a pull request number of zero", spoil: func(o *Options) { o.PullRequest = 0 }},
		{name: "a negative pull request number", spoil: func(o *Options) { o.PullRequest = -1 }},
		{name: "a pull request number too large for the name budget", spoil: func(o *Options) { o.PullRequest = 12345678 }},
		{name: "an empty head SHA", spoil: func(o *Options) { o.HeadSHA = "" }},
		{name: "a head SHA shorter than an abbreviation", spoil: func(o *Options) { o.HeadSHA = "0a1b2c" }},
		{name: "a head SHA longer than a full digest", spoil: func(o *Options) { o.HeadSHA = strings.Repeat("a", 65) }},
		{name: "a head SHA that is not hexadecimal", spoil: func(o *Options) { o.HeadSHA = "0a1b2c3z" }},
		{name: "an empty namespace", spoil: func(o *Options) { o.Namespace = "" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options := sampleOptions()
			tc.spoil(&options)

			env, err := Build(sampleTemplate(), options)
			if err == nil {
				t.Fatalf("Build(%+v) = %+v, want an error", options, env)
			}
		})
	}
}

// A seven-character abbreviation and a full digest are both what a CI runner
// hands over, depending on how it was asked for the head commit.
func TestBuildAcceptsBothAbbreviatedAndFullHeadSHAs(t *testing.T) {
	tests := []struct {
		name    string
		headSHA string
	}{
		{name: "an abbreviated SHA", headSHA: "abc1234"},
		{name: "a full SHA-1", headSHA: "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567"},
		{name: "a full SHA-256, as git's newer object format writes it", headSHA: strings.Repeat("ab", 32)},
		{name: "an upper-case SHA", headSHA: "ABC1234"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options := sampleOptions()
			options.HeadSHA = tc.headSHA

			env, err := Build(sampleTemplate(), options)
			if err != nil {
				t.Fatalf("Build with head SHA %q returned error: %v", tc.headSHA, err)
			}
			if got := env.Annotations["platform.bosun.dev/head-sha"]; got != tc.headSHA {
				t.Errorf("head-sha annotation = %q, want %q", got, tc.headSHA)
			}
		})
	}
}

// The bytes Encode returns are what kubectl apply reads, so the only thing worth
// asserting about them is that they parse back into the object they came from.
func TestEncodeRoundTripsThroughYAML(t *testing.T) {
	options := sampleOptions()
	options.Images = []string{"nginx=pr-42-abc1234"}

	want, err := Build(sampleTemplate(), options)
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}

	encoded, err := Encode(want)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	var got platformv1alpha1.PreviewEnvironment
	if err := yaml.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("the encoded document does not parse: %v\n%s", err, encoded)
	}

	if !reflect.DeepEqual(&got, want) {
		t.Errorf("the encoded document parses back as %+v, want %+v", &got, want)
	}
}

// writeFile drops a manifest into a temporary directory for the cases that need
// a file the repository does not contain.
func writeFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}
