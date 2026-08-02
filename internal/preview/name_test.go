package preview

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

// nameBudget is the number of characters a preview environment's name may spend.
// A Kubernetes label value stops at 63, and the child PaymentStack the operator
// derives from the environment appends "--stack" (7) to this name before it is
// written into one — so the name itself has 56, and every case below is checked
// against that rather than against 63.
const nameBudget = 63 - len("--stack")

// The name is a pure function of the repository and the pull request number, and
// the golden strings here spell out every part of it: the slug, the digest of
// the *raw* repository string, and the -pr-N suffix. The middle rows are the
// slug's whole contract — case is folded, every character outside [a-z0-9]
// becomes a dash, runs of dashes collapse to one, and the ends are trimmed.
func TestNameIsDerivedFromTheRepositoryAndPullRequest(t *testing.T) {
	tests := []struct {
		name        string
		repository  string
		pullRequest int
		want        string
	}{
		{
			name:        "an ordinary repository",
			repository:  "dz3ka/bosun",
			pullRequest: 42,
			want:        "dz3ka-bosun-e16935fd-pr-42",
		},
		{
			name:        "case is folded and punctuation becomes a dash",
			repository:  "Dz3ka/Bosun_Payments",
			pullRequest: 7,
			want:        "dz3ka-bosun-payments-e35cb5f9-pr-7",
		},
		{
			// Runs of separators collapse and the ends are trimmed, so no "--"
			// survives into the name: a doubled dash is the reserved joint
			// between a stack's name and its app's name in derived child names
			// (ADR-0024/0037), and one here would make that joint ambiguous.
			name:        "runs of separators collapse and the ends are trimmed",
			repository:  "acme/--Weird__repo--",
			pullRequest: 1,
			want:        "acme-weird-repo-f22439c0-pr-1",
		},
		{
			name:        "a long slug is truncated to thirty characters",
			repository:  "acme/payments-platform-service-alpha",
			pullRequest: 3,
			want:        "acme-payments-platform-service-8f0f0af2-pr-3",
		},
		{
			// Truncation lands on the dash before "alpha", so the cut slug ends
			// in one and has to be trimmed again afterwards.
			name:        "truncation that lands on a dash is trimmed again",
			repository:  "acme/payments-platform-servic-alpha",
			pullRequest: 3,
			want:        "acme-payments-platform-servic-7fed58e1-pr-3",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Name(tc.repository, tc.pullRequest); got != tc.want {
				t.Errorf("Name(%q, %d) = %q, want %q", tc.repository, tc.pullRequest, got, tc.want)
			}
		})
	}
}

// Whatever a caller brings, the name has to be something Kubernetes will accept
// as an object name and the operator can put inside a label value — the longest
// repository anyone can write must still leave room for the child stack's
// "--stack" suffix.
func TestNameFitsTheLabelBudgetAndIsAValidObjectName(t *testing.T) {
	tests := []struct {
		name        string
		repository  string
		pullRequest int
	}{
		{name: "an ordinary repository", repository: "dz3ka/bosun", pullRequest: 1},
		{
			name:        "a repository far longer than the slug budget",
			repository:  "an-organisation-with-a-very-long-name/a-service-with-an-even-longer-name",
			pullRequest: 999999,
		},
		{name: "punctuation throughout", repository: "ACME.Corp/Payments_API.v2", pullRequest: 12345},
		{name: "the maximum pull request number this repo will ever see", repository: "a/b", pullRequest: 1000000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Name(tc.repository, tc.pullRequest)

			if len(got) > nameBudget {
				t.Errorf("Name(%q, %d) = %q, %d characters, want at most %d",
					tc.repository, tc.pullRequest, got, len(got), nameBudget)
			}
			if problems := validation.IsDNS1123Subdomain(got); len(problems) > 0 {
				t.Errorf("Name(%q, %d) = %q, not a DNS-1123 subdomain: %s",
					tc.repository, tc.pullRequest, got, strings.Join(problems, "; "))
			}
			if strings.Contains(got, "--") {
				t.Errorf("Name(%q, %d) = %q, contains the reserved \"--\" separator",
					tc.repository, tc.pullRequest, got)
			}
		})
	}
}

// The same pull request must always render the same name: that is what makes the
// apply CI performs on every push an update of one object rather than a new
// environment per commit.
func TestNameIsStableForTheSameInput(t *testing.T) {
	first := Name("dz3ka/bosun", 42)
	second := Name("dz3ka/bosun", 42)

	if first != second {
		t.Errorf("Name is not stable: got %q then %q", first, second)
	}
}

// Two different pull requests must never collide. The slug alone cannot promise
// that — it is truncated, and it folds punctuation — so the digest of the raw
// repository string carries the difference the slug threw away. The first pair
// below is exactly that case: both slugs truncate to "acme-payments-platform-
// service", and only the digest tells the two repositories apart.
func TestNameSeparatesRepositoriesAndPullRequests(t *testing.T) {
	tests := []struct {
		name string
		a, b string
	}{
		{
			name: "repositories whose slugs truncate identically",
			a:    Name("acme/payments-platform-service-alpha", 3),
			b:    Name("acme/payments-platform-service-beta", 3),
		},
		{
			name: "repositories whose slugs differ only in punctuation",
			a:    Name("acme/payments_api", 3),
			b:    Name("acme/payments-api", 3),
		},
		{
			name: "the same repository at two pull requests",
			a:    Name("dz3ka/bosun", 42),
			b:    Name("dz3ka/bosun", 43),
		},
		{
			name: "pull request numbers that share a prefix",
			a:    Name("dz3ka/bosun", 4),
			b:    Name("dz3ka/bosun", 42),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.a == tc.b {
				t.Errorf("both inputs produced the name %q, want distinct names", tc.a)
			}
		})
	}
}
