// This file is the rendering half of the package: a PaymentStack manifest goes
// in as the template, a pull request's identity goes in as flags, and a
// PreviewEnvironment document comes out ready for kubectl apply.
//
// Build is a system boundary. Everything reaching it came from a CI runner's
// command line, so it is checked here rather than trusted — a flag that is wrong
// fails the render, where the flag is still in view, instead of failing an API
// server call much later with nothing left to name the cause.
package preview

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

const (
	// previewEnvironmentKind and paymentStackKind are spelled out because this
	// package serializes objects for a client that has no scheme to infer them
	// from: kubectl reads apiVersion and kind out of the document itself.
	previewEnvironmentKind = "PreviewEnvironment"
	paymentStackKind       = "PaymentStack"

	// repositoryAnnotation and headSHAAnnotation record which commit of which
	// repository an environment was rendered from. They are annotations, not
	// labels, and neither could be a label: a label value may not contain the
	// "/" a repository is written with, and a 40-character SHA is at the edge of
	// what a label value holds while being nobody's selector. What they are for
	// is the human who finds an environment on a cluster and has to get back to
	// the pull request that made it — the name carries a digest, which is not
	// something anyone reads backwards.
	repositoryAnnotation = "platform.bosun.dev/repository"
	headSHAAnnotation    = "platform.bosun.dev/head-sha"

	// minTTLMinutes and maxTTLMinutes restate the bounds the PreviewEnvironment
	// CRD already carries as kubebuilder markers. The duplication is deliberate:
	// the CRD's schema is enforced by an API server this package never talks to,
	// so a --ttl of 20000 would otherwise travel all the way to an apply before
	// anything objected.
	minTTLMinutes = 1
	maxTTLMinutes = 10080

	// maxPullRequestNumber is the largest number Name's budget has room for.
	// Seven digits is exactly what that budget reserves — 30+1+8+4+7 = 50, which
	// leaves the child stack's "--stack" suffix inside a 63-character label
	// value — so a longer number is not a number nobody would use but a name the
	// API server rejects once the operator derives the child from it. No forge
	// issues a pull request number anywhere near this, which is the point: a
	// value above it did not come from a pull request.
	maxPullRequestNumber = 9999999
)

// repositoryPattern is the shape of an "owner/name" pair. Both segments must
// start with an alphanumeric, which is what lets Name promise a valid object
// name: a slug that begins alphanumeric survives truncation and trimming as one
// that still does. The remaining characters are what a forge allows in a
// repository path.
var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

// headSHAPattern accepts anything between an abbreviated commit and a full
// SHA-256 object name, which is the range of what a CI runner hands over
// depending on how it was asked for the head commit.
var headSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// Options is the pull request's identity and the choices CI makes about the
// environment rendered for it — one field per command-line flag.
type Options struct {
	// Repository is the "owner/name" pair the pull request belongs to. It names
	// the environment (through Name) and is recorded on it verbatim.
	Repository string

	// PullRequest is the pull request's number, which must be positive.
	PullRequest int

	// HeadSHA is the commit the environment was rendered from, 7 to 64
	// hexadecimal characters. It is recorded on the environment but deliberately
	// kept out of its name: the name has to stay the same across the pushes of
	// one pull request for the apply to be an update rather than a new
	// environment per commit.
	HeadSHA string

	// Namespace is where the environment is created.
	Namespace string

	// TTLMinutes is how long the environment should live. Zero means the caller
	// passed no TTL at all, and the field is left unset so the CRD's own default
	// applies; any other value must be inside the CRD's range.
	TTLMinutes int32

	// Images are tag overrides written as "name=tag", each matched against the
	// template's apps by image name. This is how the pull request's freshly
	// built image reaches the preview.
	Images []string
}

// LoadTemplate reads a PaymentStack manifest and returns its spec, which is the
// template a PreviewEnvironment inlines (ADR-0036).
//
// The stack sample checked into config/samples is the file callers point at, so
// a preview and a production stack are described by the same document shape and
// there is nothing preview-specific to keep in step.
//
// Decoding is strict, and the kind is checked. Both refusals exist for the same
// reason: the alternative to an error here is an empty or half-populated spec
// travelling all the way to an apply, where the API server rejects it without
// being able to say which file, or which misspelled field, was responsible.
func LoadTemplate(path string) (*platformv1alpha1.PaymentStackSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the stack template %s: %w", path, err)
	}

	codec, err := newCodec()
	if err != nil {
		return nil, err
	}

	object, gvk, err := codec.Decode(data, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("decoding the stack template %s: %w", path, err)
	}

	stack, isStack := object.(*platformv1alpha1.PaymentStack)
	if !isStack {
		return nil, fmt.Errorf("the stack template %s is a %s, want a %s", path, gvk.Kind, paymentStackKind)
	}

	return &stack.Spec, nil
}

// Build renders the PreviewEnvironment for one pull request: the template with
// this pull request's images in it, named and annotated so that both a later CI
// run and a human can find it again.
//
// The template is deep-copied before anything is written into it. CI may render
// several environments from one loaded file, and an image override applied in
// place would leak from one render into the next.
func Build(tmpl *platformv1alpha1.PaymentStackSpec, o Options) (*platformv1alpha1.PreviewEnvironment, error) {
	if tmpl == nil {
		return nil, errors.New("no stack template to build a preview environment from")
	}

	if err := o.validate(); err != nil {
		return nil, err
	}

	template := tmpl.DeepCopy()
	if err := applyImageOverrides(template, o.Images); err != nil {
		return nil, err
	}

	env := &platformv1alpha1.PreviewEnvironment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: platformv1alpha1.SchemeGroupVersion.String(),
			Kind:       previewEnvironmentKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      Name(o.Repository, o.PullRequest),
			Namespace: o.Namespace,
			Annotations: map[string]string{
				repositoryAnnotation: o.Repository,
				headSHAAnnotation:    o.HeadSHA,
			},
		},
		Spec: platformv1alpha1.PreviewEnvironmentSpec{
			Template: *template,
		},
	}

	// Left nil when no TTL was asked for: the CRD defaults the field, and a
	// pointer is the only way to tell "unset" from a value (ADR-0036).
	if o.TTLMinutes != 0 {
		ttlMinutes := o.TTLMinutes
		env.Spec.TTLMinutes = &ttlMinutes
	}

	return env, nil
}

// Encode renders an environment as the YAML document kubectl apply reads.
func Encode(env *platformv1alpha1.PreviewEnvironment) ([]byte, error) {
	codec, err := newCodec()
	if err != nil {
		return nil, err
	}

	var document bytes.Buffer
	if err := codec.Encode(env, &document); err != nil {
		return nil, fmt.Errorf("encoding the preview environment as YAML: %w", err)
	}

	return document.Bytes(), nil
}

// validate checks the flags a CI run brought. The order is the order a caller
// would fix them in, and every message quotes the value it rejected, since the
// only thing between this error and a confused pipeline is the flag it names.
func (o Options) validate() error {
	switch {
	case !repositoryPattern.MatchString(o.Repository):
		return fmt.Errorf("repository %q is not an owner/name pair", o.Repository)
	case o.PullRequest <= 0:
		return fmt.Errorf("pull request number %d is not positive", o.PullRequest)
	case o.PullRequest > maxPullRequestNumber:
		return fmt.Errorf("pull request number %d is above the %d the name budget allows",
			o.PullRequest, maxPullRequestNumber)
	case !headSHAPattern.MatchString(o.HeadSHA):
		return fmt.Errorf("head SHA %q is not 7 to 64 hexadecimal characters", o.HeadSHA)
	case o.Namespace == "":
		return errors.New("no namespace to create the preview environment in")
	case o.TTLMinutes != 0 && (o.TTLMinutes < minTTLMinutes || o.TTLMinutes > maxTTLMinutes):
		return fmt.Errorf("a TTL of %d minutes is outside the %d to %d the CRD accepts",
			o.TTLMinutes, minTTLMinutes, maxTTLMinutes)
	}

	return nil
}

// imageOverride is one parsed "name=tag" entry.
type imageOverride struct {
	name string
	tag  string
}

// applyImageOverrides rewrites the tags of the template's apps in place.
//
// Overrides match by image *name*, not by app name, which is the same rule the
// kustomize images transformer follows in this repo's GitOps tree (ADR-0031):
// one entry therefore rewrites every app running that image, and the stack
// sample's two apps sharing nginx:1.27-alpine are exactly that case.
//
// An entry that matches nothing is an error. A silent no-op would leave the
// preview running whatever tag the template named — a green pipeline reviewing
// somebody else's code — and that is worse than a render that stops.
func applyImageOverrides(template *platformv1alpha1.PaymentStackSpec, entries []string) error {
	overrides, err := parseImageOverrides(entries)
	if err != nil {
		return err
	}

	for _, override := range overrides {
		matched := 0

		for i := range template.Apps {
			if imageName(template.Apps[i].Image) != override.name {
				continue
			}

			template.Apps[i].Image = override.name + ":" + override.tag
			matched++
		}

		if matched == 0 {
			return fmt.Errorf("image override %q matches no app in the template, whose images are %s",
				override.name+"="+override.tag, strings.Join(templateImageNames(template), ", "))
		}
	}

	return nil
}

// parseImageOverrides splits the "name=tag" entries, keeping the order they were
// given in so that a failure names the first bad entry rather than an arbitrary
// one.
func parseImageOverrides(entries []string) ([]imageOverride, error) {
	overrides := make([]imageOverride, 0, len(entries))

	for _, entry := range entries {
		name, tag, separated := strings.Cut(entry, "=")
		if !separated || name == "" || tag == "" {
			return nil, fmt.Errorf("image override %q is not a name=tag pair", entry)
		}

		overrides = append(overrides, imageOverride{name: name, tag: tag})
	}

	return overrides, nil
}

// imageName is the part of a reference an override matches on: everything before
// the last colon, so a registry-qualified "ghcr.io/dz3ka/ledger:1.4.0" keeps its
// registry and loses only its tag. A reference pinned by digest, or one naming a
// registry port and no tag, is out of scope here for the same reason it is out
// of scope for the kustomize transformer this mirrors: bosun tags images, and
// the template is a file this repository owns.
func imageName(image string) string {
	if separator := strings.LastIndex(image, ":"); separator >= 0 {
		return image[:separator]
	}

	return image
}

// templateImageNames lists what the template's apps actually run, so that an
// unmatched override can say what the caller could have written instead.
func templateImageNames(template *platformv1alpha1.PaymentStackSpec) []string {
	names := make([]string, 0, len(template.Apps))

	for _, app := range template.Apps {
		names = append(names, imageName(app.Image))
	}

	return names
}

// newCodec builds the serializer both directions of this file use: strict YAML
// over a scheme holding this module's API types alone.
//
// It comes from apimachinery rather than a YAML library of its own on purpose.
// sigs.k8s.io/yaml is already in the module graph as an indirect dependency and
// importing it here would promote it to a direct one, which is a dependency
// decision this package has no reason to make (ADR-0035 made the same call about
// k8s.io/utils/clock). Going through the serializer keeps it indirect and gets
// strict decoding — unknown and duplicated fields rejected — for free.
func newCodec() (*json.Serializer, error) {
	scheme := runtime.NewScheme()
	if err := platformv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("registering the platform API types: %w", err)
	}

	return json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme, scheme, json.SerializerOptions{
		Yaml:   true,
		Pretty: false,
		Strict: true,
	}), nil
}
