// Package preview renders the PreviewEnvironment a CI run applies for a pull
// request: it reads a PaymentStack manifest as the template, stamps the pull
// request's identity onto it, and hands back YAML.
//
// The package is deliberately cluster-free. It imports this module's API types,
// apimachinery and the standard library, and nothing else — no client, no
// config, no reconciler — so the rendering CI performs can be run and tested
// without a Kubernetes anywhere near it. Dependency direction is inward: the
// operator never imports this package, this package never imports the operator.
//
// This file holds the naming half. The name of a preview environment is the one
// value both halves of the feature agree on — CI derives it on every push, and
// the apply that follows updates the environment the previous push created — so
// it is a pure function of the pull request's identity and nothing else.
package preview

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

const (
	// maxSlugLength is how much of the repository's slug the name keeps. It is
	// the one adjustable number in the budget below.
	maxSlugLength = 30

	// digestLength is how many hex characters of the repository's digest the
	// name carries. Eight is enough to separate the repositories one
	// organisation has while staying inside the budget; the digest is not a
	// security boundary, only a tiebreaker for slugs that truncated together.
	digestLength = 8

	// pullRequestInfix separates the repository's part of the name from the pull
	// request number. Single dashes throughout: a doubled dash is reserved as
	// the joint between a name and a derived child's suffix (ADR-0024/0037), and
	// one here would make that joint ambiguous.
	pullRequestInfix = "-pr-"
)

// Name is what a pull request's preview environment is called:
//
//	trunc(slug(repository), 30) + "-" + sha256hex(repository)[:8] + "-pr-" + N
//
// Two properties make it worth deriving rather than asking a caller for.
//
// It is injective where it matters. The slug alone is not: it folds punctuation
// and is truncated, so two repositories in one organisation can slug to the same
// thirty characters. The digest is taken over the *raw* repository string, so it
// still differs when the slug no longer does, and the -pr-N suffix separates the
// pull requests within a repository.
//
// It is stable. The same pull request always renders the same name, which is
// what makes CI's apply an update of one environment rather than a new one per
// commit — the head SHA moves every push and is deliberately not part of it.
//
// It fits the budget. A Kubernetes label value stops at 63 characters, and the
// operator writes this name into one after appending the child stack's "--stack"
// (7), leaving 56. The longest name this can produce is 30+1+8+4+7 = 50 — which
// holds because Build bounds the pull request number at seven digits, the last
// term of that sum.
//
// It is total: any input returns a string and nothing panics. Whether the input
// was sane is Build's question, not this one — and the pattern Build enforces on
// a repository is what makes the result a valid DNS-1123 subdomain, since a
// slug that starts alphanumeric cannot be truncated or trimmed into one that
// does not.
func Name(repository string, pullRequest int) string {
	slug := slugify(repository)
	if len(slug) > maxSlugLength {
		// Cutting mid-string can leave a trailing dash, which no object name may
		// end in. Only the right end needs it: slugify never leaves a leading
		// dash, so truncation cannot introduce one.
		slug = strings.TrimRight(slug[:maxSlugLength], "-")
	}

	digest := sha256.Sum256([]byte(repository))

	return slug + "-" + hex.EncodeToString(digest[:])[:digestLength] +
		pullRequestInfix + strconv.Itoa(pullRequest)
}

// slugify renders a string as the lowercase [a-z0-9-] alphabet an object name is
// written in: every other character becomes a separator, runs of separators
// collapse to a single dash, and the ends carry none.
//
// The collapsing is the part that matters. "acme/--weird__repo" has three runs
// of separators in it, and a naive one-for-one mapping would put a "--" in the
// middle of a name where that sequence is reserved.
func slugify(s string) string {
	var slug strings.Builder
	slug.Grow(len(s))

	// A separator is remembered rather than written, and only emitted once the
	// next kept character arrives. That collapses runs and drops the leading and
	// trailing ones in a single pass.
	pendingSeparator := false

	for _, r := range strings.ToLower(s) {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			pendingSeparator = true

			continue
		}

		if pendingSeparator && slug.Len() > 0 {
			slug.WriteByte('-')
		}

		pendingSeparator = false

		slug.WriteRune(r)
	}

	return slug.String()
}
