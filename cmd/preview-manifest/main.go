// Command preview-manifest renders the PreviewEnvironment for one pull request
// and writes it to standard output.
//
// It is the command half of internal/preview: flags in, one YAML document out,
// and nothing else. It opens no kubeconfig and never talks to a cluster — the
// apply belongs to whoever is piping this into kubectl (hack/preview-up.sh is
// what CI and a human both run), which is what makes a render checkable in a
// pipeline that has no cluster yet, or none at all.
//
// Everything it prints on stdout is that document, because stdout is a pipe into
// `kubectl apply -f -`. Diagnostics go to stderr and take the exit status with
// them: a message on stdout would be handed to the API server as part of the
// manifest.
//
// This is a second package main beside the manager's. `make build` builds ./cmd
// alone and does not pick it up; nothing here belongs in the operator's binary,
// which never renders anything.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/dz3ka/bosun/internal/preview"
)

// defaultTTLMinutes restates the CRD's own default so that --help answers "how
// long will this live" without sending anyone to read the schema. Both routes
// arrive at the same number: passing 0 leaves the field unset and the API server
// fills in the same 60.
const defaultTTLMinutes = 60

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "preview-manifest: %v\n", err)
		os.Exit(1)
	}
}

// run is the whole command. Every failure below is returned rather than exited
// on, so there is one place that decides what a failure looks like, and stdout
// is written exactly once, at the end, when there is a complete document to
// write.
func run() error {
	var (
		repository = flag.String("repository", "",
			"the pull request's repository, as owner/name")
		pullRequest = flag.Int("pull-request", 0,
			"the pull request's number")
		headSHA = flag.String("head-sha", "",
			"the commit the environment is rendered from, 7 to 64 hex characters")
		template = flag.String("template", "",
			"path to the PaymentStack manifest to use as the stack template")
		namespace = flag.String("namespace", "",
			"the namespace to create the environment in")
		ttlMinutes = flag.Int("ttl-minutes", defaultTTLMinutes,
			"how long the environment lives, in minutes")
	)

	// flag has no repeatable kind of its own: every built-in one overwrites, so
	// --image a --image b would keep b alone and quietly render a preview running
	// one of the two images the pipeline just built.
	var images imageList
	flag.Var(&images, "image",
		"an image tag override written as name=tag; repeat the flag for more than one")

	flag.Parse()

	// flag.Parse stops at the first non-flag argument and silently leaves the rest
	// unparsed, so a stray word in the middle of a CI invocation would drop every
	// flag after it and fail much later as "pull request number 0 is not positive".
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: preview-manifest takes flags only", flag.Arg(0))
	}

	// The one thing internal/preview cannot check on our behalf: it takes the TTL
	// as an int32, and a value beyond that wraps on the way in — 4294967296 would
	// arrive as 0, which the package reads as "no TTL given". The range that is
	// actually about TTLs, the CRD's 1 to 10080, stays where it belongs, in Build.
	if int(int32(*ttlMinutes)) != *ttlMinutes {
		return fmt.Errorf("a TTL of %d minutes is not a whole number of minutes this can carry", *ttlMinutes)
	}

	stack, err := preview.LoadTemplate(*template)
	if err != nil {
		return err
	}

	// Every other flag reaches Build unexamined. It validates the lot — the
	// repository's shape, the head SHA, the pull request number, the namespace, the
	// TTL's range and each override — and a second opinion here would be a second
	// place for those rules to disagree with the CRD.
	env, err := preview.Build(stack, preview.Options{
		Repository:  *repository,
		PullRequest: *pullRequest,
		HeadSHA:     *headSHA,
		Namespace:   *namespace,
		TTLMinutes:  int32(*ttlMinutes),
		Images:      images,
	})
	if err != nil {
		return err
	}

	document, err := preview.Encode(env)
	if err != nil {
		return err
	}

	if _, err := os.Stdout.Write(document); err != nil {
		return fmt.Errorf("writing the preview environment to stdout: %w", err)
	}

	return nil
}

// imageList collects a flag that may be given more than once, in the order it was
// given: internal/preview applies the overrides in that order and names the first
// bad one, so keeping it is what makes an error point at the flag the caller
// wrote.
type imageList []string

// String is what --help prints as the current value. Comma-separated because that
// is how the entries would be written on one line, not because the flag accepts
// that form — each override is its own --image.
func (l *imageList) String() string { return strings.Join(*l, ",") }

// Set is called once per occurrence of the flag. It rejects nothing: what a
// well-formed override looks like, and which of them the template can satisfy, is
// one question with one answer, and it lives in internal/preview.
func (l *imageList) Set(value string) error {
	*l = append(*l, value)

	return nil
}
