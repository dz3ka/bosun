# Lesson 0012: An assertion that cannot fail, and a predicate that is not the fact

- **Milestone:** M7b — PRD §9's success metric, the one number the whole project
  is measured against: `make demo` on a machine with no cluster produces a
  working, observable `PaymentStack` with dashboards, **zero manual steps**,
  under fifteen minutes. Measured **4m22s** (4m28s, 4m30s on the other two full
  runs). New: `hack/demo.sh` (769 lines of bash), `config/demo/` (three
  declarative files), two Makefile verbs, a README chapter. Changed, and *caused
  by* the demo rather than planned alongside it: the alert-label fix, a third
  and fourth `Owns()` behind a capability probe, one new unit test, one new
  envtest regression test, and a chaos conformance table that lost two rows and
  gained a positive half.
- **Language:** Go 1.26, controller-runtime v0.24.1, apimachinery v0.36.0,
  `github.com/prometheus/common` v0.67.5 **promoted from indirect to direct** for
  exactly one function call. And bash 5 under `set -euo pipefail` — half this
  milestone's instructive material is shell, and it is not the boring half: the
  two worst defects of the milestone were a shell loop that could not fail and a
  shell predicate that tested the wrong thing.
- **Reading order:** `hack/demo.sh`'s header comment and its `cleanup` function
  first — the trap is the milestone's design argument in miniature → then the P3
  rule-group loop about two thirds down, which is the review finding → then
  `SetupWithManager` and `ownsIfServed` in `paymentstack_controller.go`, ~70
  lines carrying the operator half → then
  `paymentstack_controller_test.go`, which is 41 lines and proves a *shape of
  cluster* → then `TestPaymentStackBecomesReadyWhenItsDatabaseTurnsReadyLast`,
  which is the live defect written down as a test → then
  `unwatched_kinds_test.go`'s new positive subtest, where a conformance suite
  records that a contract it used to pin has changed.

Line numbers below are against the uncommitted M7b tree at `0c9ef7d`+dirty;
locate by symbol, because `hack/demo.sh` is new and everything it cites in
`internal/controller/` has moved at least once.

---

**Four ideas, and the second one shipped green.**

The first: **a test tier is defined by what it can falsify, not by how real it
looks.** This repository already had three tiers plus a chaos suite, 364 passing
Go tests, and a live kind cluster in CI. None of them ran a CloudNativePG or
Redpanda operator, and none of them ran an admission webhook. So two defects sat
in the tree, invisible: a `PrometheusRule` every ManagedApp generated that a real
cluster *rejects*, leaving the app permanently `Ready=False`; and a
`PaymentStack` that could sit at `Ready=False` for ever with every one of its
children genuinely ready. Both are one-line-ish fixes. Neither was findable
below this tier. §1, §2.1.

The second, and the one that shipped: **an assertion that cannot fail is a
decoration, and bash has a control structure that quietly makes one.**

```bash
for group in $(kubectl get prometheusrule "${app}" -o jsonpath='...'); do
  wait_until 300 "..." prometheus_loaded_group "${group}"
done
```

Under `set -euo pipefail`, if that `kubectl` fails — wrong name, absent object,
an apply the webhook rejected — the command substitution's exit status is
discarded by the `for` word-list expansion, the word list is empty, the body
runs **zero times**, and the loop's status is **0**. The script continues. The
step reports a pass. It *had* reported a pass, on a live green end-to-end run,
while asserting nothing. Review caught it by reading; execution never could.
§2.6, §3.1.

The third: **a cleanup predicate should test the fact, not a proxy for it.** The
demo's `EXIT` trap deletes the kind cluster it built, and used `status != 0` as
a stand-in for "the run left a half-built cluster behind". Those two coincide
until they don't: the fifteen-minute budget gate fails a run whose cluster is
complete and correct, so a sixteen-minute run in which every assertion passed
deleted its own deliverable and left the operator with nothing. The fix adds no
branch — it replaces the proxy with the fact (`DEMO_COMPLETE`), and as a free
side effect a Ctrl-C after the last assertion now keeps the cluster too. §2.2,
§3.3.

The fourth: **two namespaces that share a spelling.** A `PrometheusRule` alert's
own `labels` map is *Prometheus* label names — `[a-zA-Z_][a-zA-Z0-9_]*` — and
the identical string `app.kubernetes.io/name` is a perfectly legal *Kubernetes*
label key on the object's `metadata` two levels up in the same document. The
validating webhook rejects the first and accepts the second. envtest has the
schema and no webhook, so it stored the illegal document happily for an entire
milestone. §2.4, §3.5.

---

## 1. What we built

`make demo` takes a machine with no cluster and, in about four and a half
minutes and with no human in the loop, produces: a kind cluster; Helm installs
of kube-prometheus-stack, CloudNativePG and the Redpanda operator, each at an
exact pinned version; a single-broker Redpanda cluster for the stack's topics to
point at; bosun's own CRDs; the manager running out-of-cluster against that
cluster; and a `PaymentStack` — two apps, one Postgres cluster, two topics — that
reports `Ready=True` because every child of it says so about itself. Then it
asserts that Prometheus is scraping both apps, that it has *loaded* the burn-rate
rule groups off the generated `PrometheusRule`s, that Grafana serves each
generated dashboard by the uid the controller computed, and that a PromQL
expression lifted out of one of those dashboards' own panels returns series
through Grafana's datasource proxy. On success it leaves the cluster running,
prints the `KUBECONFIG` and the Grafana password command, and stops only the
manager and the two port-forwards.

The three earlier cluster scripts in `hack/` exist to prove something and vanish:
scratch kubeconfig, `EXIT` trap that deletes the cluster whether the run passed
or failed. This one's *deliverable is the cluster* — the thing a human opens
Grafana against — which changes almost every lifecycle decision downstream: the
kubeconfig is durable under `bin/demo/`, the preflight has to run *before* the
trap is armed, the cluster name is owned by the script rather than
developer-overridable, and the teardown predicate becomes an interesting
question rather than an obvious one.

The Go changes in this milestone were not planned. They are what the demo found.
`PaymentStackReconciler` had watched its `ManagedApp` children alone, on a
recorded argument that the two third-party kinds never acquire a status because
no operator for them runs anywhere in this repository. The demo installs those
operators, so the argument evaporated on first contact: every child converged,
the CNPG `Cluster` turned Ready **33 seconds after the last ManagedApp status
event**, that event was the last thing to wake the loop, and the stack sat at
`Ready=False`/`ChildNotReady` with a frozen `lastTransitionTime` until
`kubectl wait` gave up at 600 s. Nothing about the condition derivation was
wrong. The reading was simply never taken again. Separately, prometheus-operator's
validating webhook rejected every generated `PrometheusRule` — `invalid label
name` — which left each `ManagedApp` permanently `Ready=False`/`ReconcileFailed`
because one of its six owned objects could not be applied at all.

That is the milestone's real product: not a script, but the two defects the
script's existence made findable, plus the discipline the script had to be
written with so that its own assertions are worth the same as the operator's.

---

## 2. The design decision

### 2.1 A demo that asserts, not one that demonstrates

**The problem.** PRD §9 promises "a working, observable PaymentStack with
dashboards, in under 15 minutes, zero manual steps". Every word of that is
falsifiable, and none of it was being checked.

Three shapes were available.

**A runbook.** A README chapter with the commands in order, which a human runs.
Cheapest, and it is what most projects ship. Rejected on one property: a runbook
rots silently, and it rots in the direction of "worked on the author's machine
in the week it was written". More decisively, a runbook cannot fail — there is no
exit status, so "zero manual steps" is unfalsifiable by construction, and the
15-minute claim is a sentence in a document rather than a tripwire.

**A recording.** An asciinema cast or a screenshot set. Strictly worse: it
demonstrates that it worked once, in the past, and it is the one artifact that
*never* fails even when the code is broken.

**A script that installs, waits for `Ready`, and stops.** Middle option, and the
one that looks sufficient until you write down what it proves. `Ready=True` on
the `PaymentStack` is a strong claim — `deriveStackConditions` flips it only when
both `ManagedApp`s, the `Cluster` and both `Topic`s each report readiness about
themselves — but it is entirely a claim about *bosun's* half. Three of the four
observability assertions this script makes fail on a cluster whose `PaymentStack`
is perfectly `Ready` and whose monitoring stack has never heard of it. That gap
is not hypothetical: the generated `ServiceMonitor` and `PrometheusRule` carry
`app.kubernetes.io/name` and `app.kubernetes.io/managed-by` and nothing else,
while kube-prometheus-stack's default selectors mean "objects labelled with my
own Helm release". Left at the default, Prometheus comes up healthy, Grafana
comes up healthy, every dashboard panel is empty, and **nothing anywhere logs an
error**. The demo's job is to make that condition loud.

**Chosen:** an asserting demo — `hack/demo.sh` behind `make demo`, one verb, zero
arguments, every claim in PRD §9 turned into an exit status, with each failure
message naming the setting or object that would cause it. The `--teardown` flag
that an earlier draft carried was cut: `make demo-down` is a second verb, and a
verb that takes no arguments cannot be invoked wrongly.

**The cost, stated plainly:** ~770 lines of bash that nothing type-checks, whose
failure modes are the subject of half of §3. The trade was accepted because the
alternative tiers cannot reach this claim at all — and it was immediately
vindicated, twice, in ways no amount of Go would have been.

### 2.2 The cluster is the deliverable, and what that does to the trap

Every other cluster script here ends with `trap cleanup EXIT` deleting the
cluster unconditionally. That is right for an acceptance run whose product is an
exit status. It is wrong here, because the product is a running cluster with
dashboards in it.

So the trap gained a condition. The first version was the obvious one:

```bash
if [[ "${status}" -ne 0 ]]; then
  ...
  kind delete cluster --name "${CLUSTER}"
fi
```

with a written justification: *a half-built cluster is worse than none, because
the next run's `kind create` fails on the name and the kubeconfig left behind
points at something that no longer works.* That justification is correct. The
predicate is not equivalent to it.

**The finding.** The last thing the script does is assert its own 15-minute
budget. A run that takes sixteen minutes calls `fail`, which exits 1, which
fires the trap, which — under `status != 0` — **deletes a cluster on which every
single assertion passed**. Sixteen minutes of work, and the operator is left
with nothing and told they were over budget. `status != 0` is a *proxy* for "the
cluster is half-built", and the budget gate is precisely the case where the
proxy is false.

**The fix is not a special case; it is a corrected predicate.**

```bash
DEMO_COMPLETE=0        # declared before the trap, beside MANAGER_PID
...
DEMO_COMPLETE=1        # immediately after the last observability assertion
...
if [[ "${status}" -ne 0 && "${DEMO_COMPLETE}" -eq 0 ]]; then
```

No new branch, no new statement in `cleanup`. The predicate now tests the fact
its own comment always claimed to test. Two consequences fall out for free:
Ctrl-C after the last assertion also keeps the cluster (it used to destroy it),
and the budget check could be moved *below* the human-facing instructions, so the
"here is your `KUBECONFIG`, here is the Grafana password" block is true on both
paths — a run that blew the budget still built the thing and should still be told
how to open it.

**Rejected, and recorded so they are not re-proposed:**

- **A `--keep` flag, or a `BUDGET_SECONDS` environment knob.** The razor already
  cut `--teardown`; more decisively, a knob makes the budget assertion skippable,
  and an assertion you can turn off from the environment is not one.
- **Warn and exit 0 on over-budget.** Then the fifteen minutes are a comment
  again. The exit status is what a CI job reads.
- **Special-case the budget inside the trap** (e.g. a `BUDGET_TRIPPED` flag that
  the delete skips). This encodes the exception instead of correcting the
  predicate, and it leaves Ctrl-C-after-success still destroying a good cluster.
  The general form is strictly cheaper than the special case here.
- **`trap - EXIT` then `exit 1` on the budget path.** Disarming the trap also
  disarms the *unconditional* half — the manager and port-forward kills — leaving
  processes bound to `127.0.0.1:8080`, `:8081`, `:9090` and `:3000`, which the
  next run's own port preflight then refuses to start against.
- **Move the budget check into `cleanup`.** Breaks cleanup's invariant: it
  captures `$?` first and re-raises it last, and nothing in it may change the
  status either way.
- **Drop the delete from the trap entirely.** A run that dies during `kind
  create`'s image pull leaves a named cluster that blocks the next run — the
  original justification, still valid.

The same reasoning produced one more ordering rule, from a second review finding
in the same area: **the entire preflight runs above the trap.** A second
`make demo` while the first cluster is up is a *deliberate* success state (the
cluster is the deliverable), so `kind create` exits 1, `set -e` fires, and — with
the trap already armed — the trap deleted the operator's live Grafana cluster,
the one this run never touched. Moving the preflight above `trap cleanup EXIT`
fixes that, and closes the same bug through three other doors: a busy port and a
low-memory refusal no longer destroy a pre-existing cluster either. The general
rule: **a trap must not be armed until the script owns something worth cleaning
up.**

### 2.3 A watch surface is a convergence contract

`Owns()` in controller-runtime is not documentation. It is the subscription that
decides which events re-enqueue your object — and, level-triggered reconciliation
being what it is, *the set of facts your controller will ever re-read*. Lesson
0010 made the read-budget half of that argument. M7b made the convergence half.

The old comment gave two reasons for watching `ManagedApp` alone. Reason one:
a watch on the CNPG `Cluster` and the Redpanda `Topic` could not change any
output, because no operator for either kind runs anywhere in this repository, so
they never acquire a status. Reason two: registering the watch costs the
manager's ability to boot, because `Owns()` on an unstructured kind resolves the
GVK through the RESTMapper at start-up, and `make dev-up && make dev-install`
installs bosun's own CRDs and nothing else.

The demo installs the operators. Reason one died on the first full run, in the
most specific way possible: `Cluster payments--db` reported `Ready` 33 seconds
after the last `ManagedApp` status event, nothing re-triggered the loop, and the
stack held `Ready=False` for ten minutes until `kubectl wait` timed out. Reason
two survived intact — a bare cluster is still a supported configuration, and it
is the one `make dev-run` and `hack/preview-e2e.sh` use.

**Chosen: register each third-party watch if and only if the cluster serves that
kind at start-up** — a capability probe against the manager's RESTMapper, in a
helper (`ownsIfServed`) that takes the mapper and a logger rather than the
manager they came from. A kind the cluster does not serve logs one Info line and
is skipped; any *other* RESTMapper error is returned and fails the boot, because
"the API server is unreachable" must not be silently read as "the CRD is absent".

**Rejected:**

- **Watch unconditionally.** One line, correct on the demo cluster, and it turns
  `make dev-run` on a bare kind cluster from a working development loop into a
  fatal `mgr.Start` error. The dev loop is used far more often than the demo.
- **Vendor the third-party CRDs into `make dev-install`.** Makes the watch safe
  by making every cluster serve every kind — and directly contradicts ADR-0023,
  whose whole point is that the vendored schemas are for envtest and stay out of
  the kustomize overlay a developer applies. It also makes the *bare* cluster
  unreachable as a test configuration, which is the configuration the probe's
  skip branch exists for.
- **Poll: return `RequeueAfter` while any child is not ready.** Closes the gap
  without a watch, and it is the change ADR-0061 names as its own re-open trigger:
  a periodic requeue makes the chaos suite's negative assertions ("an unwatched
  object stays deleted indefinitely") unprovable, because everything gets
  re-applied on a timer. It would trade one milestone's bug for the falsifiability
  of another milestone's whole suite. **No resync was introduced anywhere in
  M7b** — that is a load-bearing property, not an omission.
- **Watch dynamically: start an informer when the CRD appears.** Correct, and it
  is what a mature operator does (a CRD watch that reconciles the watch surface
  itself). It is also a whole subsystem — an informer started after `mgr.Start`,
  a cache that must be synced without blocking a reconcile, and a shutdown path.
  Priced and deferred, with the limitation stated in the code: **a CRD installed
  after bosun starts is not watched until bosun restarts.**
- **Document it and move on.** This is what the previous milestone did, in good
  faith, and a live cluster falsified the reasoning inside a week.

The accepted limitation is stated where it can be read — in `SetupWithManager`'s
doc comment, in the skip branch's log line, and in the chaos suite's failure
message, which names the probe as one of the two things that could make its new
positive assertion fail. A stack on such a cluster behaves exactly as it did
before this change: correct at every reading, and dependent on some other child
to trigger the next one.

### 2.4 Prometheus label names are not Kubernetes label names

A `PrometheusRule` is a Kubernetes object whose `spec` is a Prometheus
configuration document. Those are two different namespaces with two different
grammars, and they meet inside one YAML file:

```yaml
metadata:
  labels:
    app.kubernetes.io/name: checkout          # a Kubernetes label key — legal
spec:
  groups:
    - rules:
        - alert: BosunManagedAppErrorBudgetFastBurn
          labels:
            severity: page                    # a Prometheus label name
            app.kubernetes.io/name: checkout  # ILLEGAL — rejected by the webhook
```

An alert rule's `labels` are merged into the label set of the time series the
alert fires with, so their keys must satisfy Prometheus's label-name grammar,
`[a-zA-Z_][a-zA-Z0-9_]*` — no dots, no slashes. Kubernetes label keys, by
contrast, are an optional DNS-subdomain prefix, a `/`, and a name segment. The
same string is legal in one place and not in the other, twenty lines apart.

M6 wrote the two Kubernetes keys into the alert labels for a defensible-sounding
reason (identify the alert's source), and every test passed. On the demo cluster
prometheus-operator's `prometheusrulevalidate.monitoring.coreos.com` validating
webhook rejected the whole object with `invalid label name`, `applyChild`
returned the error, and every `ManagedApp` went permanently
`Ready=False`/`ReconcileFailed` — because one of six owned objects could not be
applied, which is the correct behaviour of a reconciler and a total outage of the
feature.

**Why no existing test could see it.** envtest is an API server and etcd. The
vendored CRD under `config/crd/vendor/` carries the *schema* — which says
`labels` is a `map[string]string` and nothing more — and no webhook. The illegal
document stores cleanly. A golden-file test comparing the whole generated object
byte-for-byte passed, because it was comparing against a golden that encoded the
same misunderstanding.

**Where the check now lives, and why there:**

1. **The fix:** only `severity` in the alert `labels`. Nothing is lost — alert
   identity comes from `alertname` plus the series' own `namespace` and `service`
   labels, which the expression already pins.
2. **A unit test that validates every rule label key against
   `model.LegacyValidation`**, the same grammar the deployed webhook applies.
   Fast, hermetic, and it fails on a *third* alert added later by someone who
   never read this lesson.
3. **The existing verbatim test widened from three fields to
   `reflect.DeepEqual` on the whole label map**, so a key re-added alongside
   `severity` fails rather than riding along unnoticed.
4. **The demo itself**, which is the only tier where the webhook exists.

Rejected: a CEL validation rule on bosun's own CRD (the illegal value is not in
bosun's CRD — it is generated), and running prometheus-operator's webhook in
envtest (possible, and it means running a third-party operator's admission
machinery in unit tests; the demo already covers it at the tier where it is
real).

### 2.5 Read the generated value back; never recompute it in bash

Every value the demo compares against is read *back* from the cluster rather
than recomputed in the script. The dashboard uid is the clearest case: a
`sha256sum | cut -c1-24` in `hack/demo.sh` would be a second implementation of
`dashboardUID`, and a second implementation agrees with a wrong controller
exactly as happily as with a right one. So the uid is read out of the generated
`ConfigMap`'s JSON; the app names come off the API server (not derived from the
`PaymentStack` spec, because `childName`'s doubled-dash rule would be
reimplemented); the rule-group names come off the `PrometheusRule`; and G3's
PromQL is lifted out of a panel of the generated dashboard, with its template
variables resolved from that same dashboard's `templating.list` — which is what
Grafana does when it renders the panel.

The review found the one place this had been broken: the dashboard `ConfigMap`
was fetched as `"${app}-dashboard"`, a hand-spelled copy of
`dashboardConfigMapName`. It is now selected by the labels the controller writes:

```bash
mapfile -t dashboard_configmaps < <(kubectl get configmap --namespace "${DEMO_NS}" \
  --selector "app.kubernetes.io/name=${app},app.kubernetes.io/managed-by=bosun,grafana_dashboard=1" \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
if [[ "${#dashboard_configmaps[@]}" -ne 1 ]]; then
  fail "expected exactly one dashboard ConfigMap labelled for ${app} in ${DEMO_NS}, found ..."
fi
```

**Exactly one**, because a selector is a query: zero matches is bosun not having
written it, and two matches is two ConfigMaps each claiming to be this app's
dashboard, of which a naive read takes whichever sorted first.

**The one deliberate exception is P1**, and it is exceptional for a reason worth
internalising. The `up{namespace=..., service=...}` selector is written out by
hand in the script rather than read from anywhere, because there *the literal
query is the specification under test*: `upSeriesQuery` had carried a comment
marking its `(namespace, service)` label pair **unverified** — nothing in this
repository had ever run a real Prometheus to find out whether prometheus-operator's
relabeling actually produces those labels. Reading the query back off the
controller would have proved that the controller agrees with itself. The live run
settled it: the series carries `namespace="bosun-demo"`,
`service="payments--payment-rail-api"`, plus `job` and `endpoint`. The rule
generalises: **read the value back when you are testing agreement; write it out
by hand when the literal is the thing being claimed.**

### 2.6 What the demo does not claim

- **A negative control run on a warm cluster can lie for about five minutes.**
  The way you prove an assertion is worth having is to break the thing it
  watches and confirm it goes red. Break
  `serviceMonitorSelectorNilUsesHelmValues` and re-run P1 against a cluster
  that has already been scraping for two minutes, and P1 **passes**: a PromQL
  instant query returns the most recent sample within its lookback window
  (5 minutes by default), so a target that stopped being scraped ninety seconds
  ago still answers `up == 1`. The negative control has to be run somewhere it
  can actually be negative — from no cluster. Both discovery-label negative
  controls were re-run that way; the first, warm-cluster attempt was a false
  green that read exactly like a real one.
- **The over-budget path was proven at a 60-second budget**, not by a genuine
  16-minute run. The code path is identical (`SECONDS > BUDGET_SECONDS`), and
  that is a real if small gap between "proven" and "exercised".
- **The probe's skip branch has only been exercised against a hand-seeded
  `DefaultRESTMapper`.** The claim that a *bare* cluster still boots rests on
  reading: `meta.IsNoMatchError` uses `errors.Is`, not a type assertion, so
  controller-runtime's lazy dynamic RESTMapper wrapping the `*NoKindMatchError`
  still takes the skip branch. One `make dev-up && make dev-install && make
  dev-run` would close it empirically. It is a disclosed question, not a
  finding.
- **`REQUIRED_INOTIFY_INSTANCES=80` is a threshold, not a measurement**, derived
  from a demo cluster. A bare chaos cluster likely needs fewer, so the check may
  refuse a run that would have worked — a false positive chosen deliberately over
  a four-minute unattributable failure.
- **One host.** All timings are from a 28-core / 26 GiB machine with a warm image
  cache. A cold first run pulls ~1 GB of Redpanda and roughly doubles the
  operator layer.

---

## 3. Deep-dive

Half of this diff is bash and half is Go, and the bash half is where the
milestone's two worst bugs lived. Both halves are here, and §3.1 and §3.5 are
deliberately adjacent: they are the *same bug class* in two languages.

### 3.1 The loop that cannot fail

Here is the shipped-and-reviewed version, comment included, because the comment
is the lesson:

```bash
for app in "${DEMO_APPS[@]}"; do
  # Assigned first, and the result required to be non-empty, for the same reason
  # the app count is checked above — with one extra twist. `for group in
  # $(kubectl ...)` would swallow the failure entirely: under `set -e` a command
  # substitution in a `for` word list neither aborts the script nor produces an
  # iteration, so a PrometheusRule that bosun never wrote — precisely the
  # webhook-rejection defect this milestone fixed — would print one line to
  # stderr and leave this loop reporting a pass while asserting nothing. A plain
  # assignment puts the exit status back where `set -e` can see it, and the
  # emptiness check covers the case where the object exists with no groups.
  rule_group_names="$(kubectl get prometheusrule "${app}" --namespace "${DEMO_NS}" \
    -o jsonpath='{range .spec.groups[*]}{.name}{"\n"}{end}')"
  if [[ -z "${rule_group_names}" ]]; then
    fail "the PrometheusRule ${app} declares no rule groups — desiredPrometheusRule ... writes two, so either the object is not the one bosun generated or the apply was rejected (see ${MANAGER_LOG})"
  fi
  mapfile -t rule_groups <<<"${rule_group_names}"

  for group in "${rule_groups[@]}"; do
    wait_until 300 "Prometheus to load the rule group ${group} ..." \
      prometheus_loaded_group "${group}"
    echo "rule group ${group}: loaded"
  done
done
```

**Why the original form is silent.** `set -e` (errexit) inspects the exit status
of *simple commands* and a few compound forms. In `for name in WORDS; do`, the
`WORDS` are subject to expansion — parameter expansion, command substitution,
word splitting, globbing — and the result of that expansion is a *word list*, not
a command. There is no status to inspect. `$(kubectl ...)` failing contributes
its stderr and an empty string. The word list is empty. The `for` body executes
zero times, and a `for` whose body never runs has exit status **0**. So:

```bash
$ set -euo pipefail
$ for g in $(false); do echo "never printed"; done; echo "rc=$?"
rc=0
```

Every assertion inside that body is skipped, and the script marches on. This is
the same family as "a loop over an empty list passes every assertion in it",
which is why the app list two steps earlier is also count-checked against the
`PaymentStack`'s declared apps.

**Why the assignment form is not silent.** `rule_group_names="$(kubectl ...)"` is
a simple command whose exit status *is* the command substitution's status. Under
errexit a non-zero status aborts the script. That single change moves the failure
from invisible to fatal.

**Why `-z` is still needed.** Errexit only covers `kubectl` failing. `kubectl
get` succeeds and prints nothing when the object exists with no `spec.groups` —
a real state, and precisely the state a partially-applied or foreign object would
be in. The emptiness check turns "there is nothing to assert" into a failure with
a diagnosis.

**Why `mapfile ... <<<` and not `mapfile ... < <(...)`.** Both appear in this
script and the difference matters:

- `mapfile -t DEMO_APPS < <(kubectl ...)` — **process substitution**. The command
  runs in a subshell attached to a file descriptor; on empty output the array is
  **empty** (`${#DEMO_APPS[@]}` is 0), which is why that site checks the count.
  Note the exit status of the command inside `<(...)` is *not* available — which
  is why that site also compares the count against an independently-read number
  rather than trusting the read.
- `mapfile -t rule_groups <<<"${rule_group_names}"` — **here-string**, over a
  variable already checked non-empty. A here-string always appends a trailing
  newline, so `<<<""` yields an array of **one empty element**, not an empty
  array. That is exactly why the `-z` guard comes first: without it, the inner
  loop would iterate once with `group=""` and wait 300 seconds for Prometheus to
  load a rule group named "".

**The same masking class, two more sites in this file.** First:

```bash
grafana_user="$(grafana_credential admin-user)"
grafana_password="$(grafana_credential admin-password)"
grafana_auth="${grafana_user}:${grafana_password}"
```

Written as `grafana_auth="$(grafana_credential admin-user):$(grafana_credential admin-password)"`,
the assignment's exit status is that of the *last* command substitution only, so
a failed read of the user is masked by a successful read of the password.
Benign here — both read the same Secret — but the identical mechanism.

Second, and subtler, inside a predicate:

```bash
app_target_is_up() {
  local count
  count="$(promql "up{namespace=\"${DEMO_NS}\", service=\"$1\"} == 1" |
    jq '.data.result | length')"
  [[ "${count}" -ge 1 ]]
}
```

`local count=$(...)` on one line would make the command's exit status that of the
`local` **builtin**, which is 0 whenever the assignment itself is well-formed —
the single most common `set -e` hole in production shell. Splitting the
declaration from the assignment restores the substitution's status.

**And here is the twist that makes the split *look* pointless and is worth
understanding properly:** this function is only ever called as the condition of
an `until` loop, via

```bash
wait_until() {
  local timeout="$1" what="$2"
  shift 2
  local deadline=$((SECONDS + timeout))
  until "$@"; do
    if ((SECONDS >= deadline)); then
      fail "timed out after ${timeout}s waiting for ${what}"
    fi
    sleep 5
  done
}
```

Bash documents that when a compound command's condition — or any command in an
`&&`/`||` list other than the last — is executing, errexit is ignored, **and that
suspension applies to the entire dynamic extent, including the bodies of shell
functions called from there**. So inside `app_target_is_up`, `set -e` is off
regardless. A failing `promql` yields an empty `count`, `[[ "" -ge 1 ]]` evaluates
the empty string as arithmetic 0, and the predicate returns false — a "not yet",
which is exactly what a poll wants. The split assignment costs nothing and is
correct if the helper is ever called outside a condition; the *design* choice is
that predicates return false and let `wait_until` own the deadline and the
message.

Which raises the obvious question: if errexit is off in there, how does a
liveness failure ever stop the run? Explicitly:

```bash
manager_is_ready() {
  kill -0 "${MANAGER_PID}" 2>/dev/null || fail "the manager exited before it became ready (see ${MANAGER_LOG})"
  curl --silent --fail --max-time 2 'http://127.0.0.1:8081/readyz' >/dev/null
}
```

`fail` ends in `exit 1`. `exit` is not `return` — it terminates the shell from
any nesting depth, condition context or not, and fires the `EXIT` trap on the way
out. That is the mechanism by which "the process I am polling is dead" becomes a
one-line diagnosis instead of a 60-second timeout blaming the wrong thing.

One last shell-status detail, from the sibling script, because it is the same
lesson from the other side:

```bash
inotify_used="$(find /proc/*/fd -lname 'anon_inode:inotify' 2>/dev/null | wc -l || true)"
```

`find` exits 1 when *any* path was unreadable, which here is the normal case —
other users' processes. Under `pipefail` that status would propagate out of the
pipeline and, at script scope, abort the run with no message at all. `|| true` is
the deliberate, commented opt-out. The rule is not "always let errors abort" or
"always suppress"; it is **know which of your statements can fail, and decide
each one on purpose**.

### 3.2 `ownsIfServed`: a capability probe, and a function that takes what it needs

```go
func (r *PaymentStackReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.PaymentStack{}).
		Owns(&platformv1alpha1.ManagedApp{})

	b, err := ownsIfServed(b, mgr.GetRESTMapper(), mgr.GetLogger(), cnpgClusterGVK)
	if err != nil {
		return err
	}
	b, err = ownsIfServed(b, mgr.GetRESTMapper(), mgr.GetLogger(), redpandaTopicGVK)
	if err != nil {
		return err
	}

	return b.Complete(r)
}
```

Four things to notice before the helper itself.

**The fluent builder is mutable, not persistent.** `builder.Builder` is a type
alias for `TypedBuilder[reconcile.Request]`, and `Owns` is:

```go
func (blder *TypedBuilder[request]) Owns(object client.Object, opts ...OwnsOption) *TypedBuilder[request] {
	input := OwnsInput{object: object}
	for _, opt := range opts {
		opt.ApplyToOwns(&input)
	}
	blder.ownsInput = append(blder.ownsInput, input)
	return blder
}
```

It appends to the receiver's field and returns *the same pointer*. So
`b = b.Owns(x)` and `b.Owns(x)` are equivalent at runtime — this is a Java-style
mutable builder, not a Scala/immutable one. The reassignment in the code above is
therefore about *expressing the skip*: `ownsIfServed` returns the builder it was
given, untouched, when the kind is absent, and the caller cannot tell (or care)
which happened. That is what lets the two call sites be identical lines.

**`b, err := ...` then `b, err = ...`.** The first is a short variable
declaration that declares `err` and *re-assigns* `b` — legal because `:=`
requires at least one new variable on the left, and reuses any that are already
declared **in the same scope**. The second must be `=`, since neither is new. Get
this wrong in the other direction (`:=` inside an `if` or a `for` body) and you
shadow the outer variable, which is Go's most reliable source of "my error
disappeared".

**`mgr.GetRESTMapper()` and `mgr.GetLogger()` are pulled out at the call site.**
The helper does not take `mgr`:

```go
// ownsIfServed adds an Owns() watch on gvk to b, or reports why it could not and
// leaves b untouched.
//
// It takes the RESTMapper and the logger rather than the manager they came from
// so that the skip decision — the branch with a cluster shape behind it — can be
// exercised against a hand-seeded mapper, with no API server and no manager.
func ownsIfServed(
	b *builder.Builder,
	mapper meta.RESTMapper,
	log logr.Logger,
	gvk schema.GroupVersionKind,
) (*builder.Builder, error) {
	if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			log.Info("kind is not served by this cluster: skipping the watch on it, "+
				"so a change to one of these children will not trigger a reconcile until bosun is restarted "+
				"with the CRD installed", "gvk", gvk.String())
			return b, nil
		}
		return nil, fmt.Errorf("resolve %s through the RESTMapper: %w", gvk, err)
	}

	child := &unstructured.Unstructured{}
	child.SetGroupVersionKind(gvk)
	return b.Owns(child), nil
}
```

This is **"accept interfaces, return structs"** doing real work rather than
decorating a signature. `ctrl.Manager` is a large interface — cache, client,
scheme, leader election, health probes, a whole lifecycle. Depending on it means
your only test double is a real manager, which means a real `rest.Config`, which
means envtest, which means an API server, which serves **all five vendored CRDs**
— and therefore never the branch you are trying to test. `meta.RESTMapper` is
four methods with a stdlib-provided in-memory implementation
(`meta.NewDefaultRESTMapper`). Narrowing the parameter from "the thing I have" to
"the thing I use" converted an untestable branch into a 41-line unit test with no
cluster.

`logr.Logger` is worth a note: it is a **struct**, not an interface (the
interface is `logr.LogSink`, one level down), passed by value, and its zero value
is *not* usable — you want `logr.Discard()` in tests, which is what the test uses.

**The two failure outcomes are deliberately not the same:**

- `meta.IsNoMatchError(err)` → the cluster does not serve this kind. That is a
  permanent, expected configuration for a bare kind cluster, so it is **Info,
  not Warn or Error**: a line an operator reads once at boot to know which
  children will not wake the loop. Same tolerance philosophy as ADR-0048.
- Anything else → the mapper could not answer at all, most likely an unreachable
  API server. Wrapped with `%w` and returned, which fails `SetupWithManager`,
  which fails `main`. **Silently reading "I could not ask" as "the answer is no"
  is how a watch silently disappears in production.**

`meta.IsNoMatchError` deserves its own paragraph, because it is the reason this
works through controller-runtime's real mapper:

```go
func (*NoKindMatchError) Is(target error) bool {
	_, ok := target.(*NoKindMatchError)
	return ok
}
// ...
func IsNoMatchError(err error) bool {
	return errors.Is(err, &NoResourceMatchError{}) || errors.Is(err, &NoKindMatchError{})
}
```

It is `errors.Is` with a **custom `Is` method**, not a type assertion. `errors.Is`
unwraps the chain, and at each link asks the error itself whether it considers
itself equal to the target; `*NoKindMatchError` answers "yes, if the target is
also a `*NoKindMatchError`" without comparing fields. The practical consequence:
controller-runtime does not hand you a bare `*NoKindMatchError` — the manager's
mapper is a lazy dynamic mapper that may wrap it — and the detection still works
through the wrapper, whereas `err.(*meta.NoKindMatchError)` would silently fail
and take the *fatal* branch on a bare cluster. (Lesson 0005 hit the same API from
the apply side.)

### 3.3 The 41-line test that proves a shape of cluster, and the nil-pointer tripwire

```go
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
```

**The mapper is the fixture.** `meta.NewDefaultRESTMapper` plus two `Add` calls
*is* a cluster shape — "serves bosun's kinds, serves nothing else" — expressed in
four lines with no process to start. Anything not added produces
`*NoKindMatchError` from `RESTMapping`. This is the payoff for §3.2's parameter
choice, and it is the pattern to reach for whenever a branch depends on the
environment rather than on the input: **find the narrowest interface that carries
the environmental fact, and take that.**

**`nil` as the builder is the clever part, and it is a Go-specific trick.** In
Go, calling a method with a pointer receiver on a `nil` pointer is *not* an
immediate panic — the receiver is simply `nil` inside the method, and a method
that never dereferences it works fine (lesson 0004 used exactly that with
`(*metav1.Time).IsZero`). `Builder.Owns` does dereference: `blder.ownsInput =
append(blder.ownsInput, input)` reads and writes a field through the nil pointer,
so it panics with `invalid memory address or nil pointer dereference`.

So passing `nil` turns "did the code take the skip branch?" from a claim about a
return value into a **structural tripwire**: if a future edit ever makes the
skipped path call `Owns` — say by moving the `b.Owns(child)` above the probe — the
test does not fail with a diff, it *panics*, and it panics inside the function
under test with a stack trace pointing at the exact line. And the assertion
`b != nil` is not redundant with it: it pins the documented contract that the
builder comes back untouched (returning a *fresh* builder would compile, pass a
naive test, and silently drop the `For()` registration the caller already made).

**What this test does not do:** run a manager, or prove that
controller-runtime's real lazy mapper reaches the same branch. §2.6 lists that as
a disclosed question with the reasoning that closes it by reading.

### 3.4 The trap, line by line

```bash
cleanup() {
  local status=$?
  # Read before the teardown below spends any of it: deleting a cluster is not
  # work the demo's budget should be charged for, and on the failure path that
  # delete is tens of seconds.
  local elapsed=${SECONDS}

  if [[ -n "${MANAGER_PID}" ]] && kill -0 "${MANAGER_PID}" 2>/dev/null; then
    kill "${MANAGER_PID}" 2>/dev/null || true
    wait "${MANAGER_PID}" 2>/dev/null || true
  fi

  for pid in "${PORT_FORWARD_PIDS[@]:-}"; do
    if [[ -n "${pid}" ]] && kill -0 "${pid}" 2>/dev/null; then
      kill "${pid}" 2>/dev/null || true
      wait "${pid}" 2>/dev/null || true
    fi
  done

  if [[ "${status}" -ne 0 && "${DEMO_COMPLETE}" -eq 0 ]]; then
    ... log tails ...
    kind delete cluster --name "${CLUSTER}"
    rm -rf "${DEMO_DIR}"
  fi

  echo
  echo "demo: elapsed $(clock "${elapsed}") (budget $(clock "${BUDGET_SECONDS}"))"

  exit "${status}"
}
trap cleanup EXIT
```

**`local status=$?` must be the first statement.** `$?` is the status of the most
recently completed command; any command in the handler — even `echo` — overwrites
it. Capturing first and `exit "${status}"` last is what makes the handler
*status-preserving*: a cleanup command's own exit code cannot turn a failed run
green, or a green one red.

Note the interaction with §3.1's `local` trap: here `local status=$?` on one line
is correct *because* the value being captured is `$?` itself, not a command
substitution — there is no status to mask.

**`local elapsed=${SECONDS}` before the teardown.** `SECONDS` is a bash builtin
that counts seconds since the shell started; it keeps counting inside the
handler. Deleting a kind cluster takes tens of seconds, and charging that to the
demo's reported elapsed time would make the budget line lie on exactly the runs
where people read it.

**The kills are unconditional; the delete is not.** This is the milestone's whole
lifecycle argument in six lines. The manager and the port-forwards are *leaks* —
local processes holding `127.0.0.1:8080`, `:8081`, `:9090`, `:3000`, which the
next run's own preflight refuses to start against. The cluster is the
*deliverable*. Leaks always die; deliverables die only when they are half-built.

**`"${PORT_FORWARD_PIDS[@]:-}"`.** Under `set -u`, expanding an empty array with
`[@]` was an unbound-variable error in bash before 4.4, and the trap can fire
before any port-forward exists. The `:-` guard makes it expand to a single empty
word instead, which is why the loop body then tests `[[ -n "${pid}" ]]`. Two
defensive constructs that look like noise until you see the run where the
preflight fails.

**`kill ... || true` and `wait ... || true`.** Between `kill -0` and `kill`, the
process may have exited on its own. Under errexit, the resulting failure inside
the trap would abort the handler *before the delete and before the elapsed line*.
Cleanup handlers should be written on the assumption that everything they touch
may already be gone.

**`DEMO_COMPLETE`, and the increment that would have broken it.** The declaration
carries its own warning:

```bash
# A plain assignment rather than `((DEMO_COMPLETE++))`,
# which evaluates to the *old* value 0 and so returns non-zero under `set -e`.
DEMO_COMPLETE=0
```

The arithmetic command `((expr))` returns exit status **0 if the expression
evaluates to non-zero, and 1 if it evaluates to zero** — the inverse of C's truth
convention, because it is reporting a shell status rather than a value.
`DEMO_COMPLETE++` is a *post*-increment: it stores 1 and evaluates to 0. So
`((DEMO_COMPLETE++))` sets the variable correctly *and returns 1*, and under
errexit that aborts the script — at the very last successful moment of a fully
green run. The trap would then fire with `status=1` and `DEMO_COMPLETE=1`, so the
cluster would survive, but the run would print no instructions and exit 1: a
perfect demo reported as a failure. `((++DEMO_COMPLETE))` would be fine, and
`DEMO_COMPLETE=1` is fine and obvious, which is the reason to write it.

**The flip's placement.** `DEMO_COMPLETE=1` sits after the final `close_step` and
before the instructions block, with nothing between the last assertion and the
flip that can fail. Then:

```bash
if ((SECONDS > BUDGET_SECONDS)); then
  fail "the demo took $(clock "${SECONDS}"), over its ${BUDGET_SECONDS}s budget — every assertion passed and the cluster above is up and left running, so this is the drift tripwire rather than a broken demo: ..."
fi
```

The budget check is *below* the instructions, which is only safe because the
cluster is kept on this path. The failure message says so, because a message that
says "over budget" and nothing else, on a run whose cluster is fine, sends
somebody looking for a broken demo.

### 3.5 Turning a live defect into a unit test whose grammar is not the default

The label fix needed a test that would fail on the *next* alert somebody adds.
Here is the interesting half:

```go
// LegacyValidation is named explicitly and is the whole point of the test.
// prometheus/common's package default is NameValidationScheme = UTF8Validation
// (model/metric.go), under which `app.kubernetes.io/name` is a *valid* label
// name and model.LabelName(k).IsValid() — the obvious call — would pass
// everything and assert nothing. LegacyValidation is the [a-zA-Z_][a-zA-Z0-9_]*
// rule the deployed webhook applies. The global scheme is deliberately not
// mutated: that would change validation for every other test in the package.
func TestDesiredPrometheusRuleLabelNamesArePrometheusLegal(t *testing.T) {
	rule := desiredPrometheusRule(sampleAppWithUID())

	groups, found, err := unstructured.NestedSlice(rule.Object, "spec", "groups")
	if !found || err != nil || len(groups) == 0 {
		t.Fatalf("spec.groups = %v (found=%v, err=%v), want at least one group", groups, found, err)
	}

	checked := 0
	for g, rawGroup := range groups {
		group, ok := rawGroup.(map[string]any)
		if !ok {
			t.Fatalf("spec.groups[%d] is a %T, want an object", g, rawGroup)
		}
		// ... same comma-ok descent into rules and labels ...
		for key := range labels {
			checked++
			if !model.LegacyValidation.IsValidLabelName(key) {
				t.Errorf("spec.groups[%d].rules[%d].labels has key %q, want a legal Prometheus label name ([a-zA-Z_][a-zA-Z0-9_]*): the admission webhook rejects the whole PrometheusRule",
					g, r, key)
			}
		}
	}

	// Without this the test would pass on a builder that emitted no labels at
	// all — an empty walk reports success just as loudly as a clean one.
	if checked == 0 {
		t.Error("no rule labels were checked, want at least one: the walk found nothing to validate")
	}
}
```

**`checked == 0` is §3.1 in Go.** The bash loop that iterated zero times and
reported a pass is the same defect as a Go range loop over an empty slice with
all its assertions inside. Neither language will tell you. The fix in both is a
**cardinality assertion**: bash checks `-z`/`-ne 1`, Go counts and requires the
count to be non-zero. Whenever the thing under test is "everything in this
collection satisfies P", you are making two claims — *all of them satisfy P* and
*there is at least one of them* — and only the first one is written down by
default.

**Why `model.LegacyValidation.IsValidLabelName(key)` and not
`model.LabelName(key).IsValid()`.** In prometheus/common v0.67.5:

```go
NameValidationScheme = UTF8Validation      // package-level var, the default

func (ln LabelName) IsValid() bool {
	return NameValidationScheme.IsValidLabelName(string(ln))
}

func (s ValidationScheme) IsValidLabelName(labelName string) bool {
	switch s {
	case LegacyValidation:  // [a-zA-Z_][a-zA-Z0-9_]*
	case UTF8Validation:    // any non-empty valid UTF-8
	}
}
```

`LabelName.IsValid` reads a **mutable package-level variable** that defaults to
UTF-8 validation, under which `app.kubernetes.io/name` is *valid*. The obvious
call would have passed against the exact string that broke production. The
library's own doc comment on that variable is unusually candid — "Historically we
opted for a global variable... That could have been a mistake" — and both
`IsValid` and the global are marked deprecated in favour of the scheme-value
method. The lesson for a Go newcomer: **when a library's behaviour depends on a
package-level variable, a test that does not name the mode is testing whatever
mode happens to be set.**

**Why the test does not just set the global.** `NameValidationScheme =
LegacyValidation` in a `TestMain` or at the top of the test would work, and it
would also change validation for every other test in the package, permanently and
invisibly — and if any test ever runs with `t.Parallel()`, mutating a package
global is a data race that `-race` will (correctly) report. `ValidationScheme` is
an `int` enum with methods, and calling the method on the constant is free,
explicit and local. **Prefer the value-scoped API to the global escape hatch,
always, but especially in tests.**

**`unstructured.NestedSlice` and the comma-ok descent.** `rule.Object` is
`map[string]any` holding only JSON-representable types, so every level down is a
type assertion. Three details worth internalising:

- `NestedSlice` returns `(value, found, err)` — a three-valued result where
  `found=false` means "the path is absent" and `err != nil` means "the path
  exists and holds the wrong type". Conflating them is how you get a test that
  passes when the field disappears.
- `rawGroup.(map[string]any)` with the comma-ok form and a `t.Fatalf` on failure:
  the single-valued form `rawGroup.(map[string]any)` panics, which in a test
  produces a stack trace instead of a message naming the index and the actual
  type (`%T`).
- The walk is **generic** — every group, every rule, every key — rather than
  looking up the two known alerts by name. A third alert added to
  `desiredPrometheusRule` is covered without anyone remembering this file exists.
  That is the difference between a regression test and a regression *guard*.

**And the widened sibling.** The pre-existing verbatim test compared three fields
of the label map; it now compares the whole map:

```go
if !reflect.DeepEqual(labels, tc.wantLabels) {
	t.Errorf("rules[%d].labels = %v, want %v", i, labels, tc.wantLabels)
}
```

A field-by-field check answers "are the keys I thought of correct?"; a whole-map
comparison answers "is the map what I said it is?". The bug being guarded against
is an *extra* key, which the first form structurally cannot see. Same principle
as the golden-document tests elsewhere in this package: **compare the whole
value when the failure mode is an addition.**

### 3.6 Writing the live defect down: an ordering test, and a two-poll settle

The watch gap only reproduces if the children turn Ready in a specific order, so
the test imposes it:

```go
func TestPaymentStackBecomesReadyWhenItsDatabaseTurnsReadyLast(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	skipNameValidation := true
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:     testScheme,
		Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: crconfig.Controller{SkipNameValidation: &skipNameValidation},
	})
	...
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		if err := <-stopped; err != nil {
			t.Errorf("manager exited with error: %v", err)
		}
	})
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("manager cache did not sync")
	}
```

**A manager per test, scoped to one namespace.** `DefaultNamespaces` restricts
the cache — and therefore every watch — to the namespace this test created, so
this manager cannot see the objects the direct-invocation tests in the same
package create. `SkipNameValidation` is needed because controller-runtime keeps a
**process-global** registry of controller names and refuses duplicates; several
tests in this package each build a `paymentstack` controller. The pointer-to-bool
is the usual Kubernetes three-valued-field idiom (`nil` = "use the default", which
is not the same as `false`).

**The goroutine, the buffered channel, and the cleanup that receives.**
`mgr.Start(ctx)` blocks until the context is cancelled, so it runs in a
goroutine. The channel is **buffered with capacity 1** so that the send can
complete even if nobody is receiving yet — an unbuffered channel would park the
goroutine until the cleanup ran, which is a leak if the test panics before then.
`t.Context()` is cancelled by the testing package just *before* cleanups run, so
by the time the cleanup executes `<-stopped`, `Start` has been asked to stop and
the receive is a synchronisation point that also surfaces a startup error. This
is the idiomatic Go shape for "own a background worker for the lifetime of a
scope": a goroutine, a result channel, and a deferred receive that both joins and
reports.

**The settle, and why two identical resource versions:**

```go
	settledAt := ""
	waitUntil(ctx, t, "the stack settles at Ready=False naming its Cluster", func(ctx context.Context) bool {
		stored, ok := readStack(ctx, c, namespace, stack.Name)
		if !ok {
			settledAt = ""
			return false
		}
		ready := meta.FindStatusCondition(stored.Status.Conditions, platformv1alpha1.ConditionReady)
		if ready == nil || ready.Status != metav1.ConditionFalse ||
			ready.Reason != conditionReasonChildNotReady || !strings.Contains(ready.Message, clusterName) {
			settledAt = ""
			return false
		}
		settled := stored.ResourceVersion == settledAt
		settledAt = stored.ResourceVersion
		return settled
	})
```

`settledAt` is a variable in the enclosing function that the polling closure
**captures by reference** — Go closures capture variables, not values — so it
carries state across poll invocations without a struct or a package global. This
is the same primitive lesson 0011 built as `waitQuiescent`, here in its two-poll
form: the first matching poll records the resourceVersion and returns false, and
only a *second* poll seeing the identical version returns true.

Why it is required: a status write is itself a watch event on the stack, and
`For()` carries no predicate, so a reconcile that has just written status has
already enqueued another pass of itself. If the test proceeded the instant it saw
`Ready=False`/`ChildNotReady`, an in-flight pass could pick up the `Topic` and
`Cluster` status writes that follow *by accident* — and the test would pass
against the buggy operator it exists to catch. The reset of `settledAt` on every
non-matching poll matters too: two matching observations must be *consecutive*.

**`readStack` returns `(*T, bool)`, not `(*T, error)`:**

```go
// readStack is getStack for a poll: a failed read is a "not yet", not a fatal, so
// the timeout is reported by the waitUntil that is actually waiting rather than
// by whichever Get happened to be in flight when the deadline passed.
func readStack(ctx context.Context, c client.Client, namespace, name string) (*platformv1alpha1.PaymentStack, bool) {
```

In a polling predicate an error and a "not yet" are the same outcome, and
collapsing them to the comma-ok shape puts the diagnosis where the deadline is —
in `waitUntil`'s message, which names what was being waited for. Returning an
`error` here would tempt every call site into `t.Fatalf`, which reports "context
deadline exceeded" instead of "the stack never settled at Ready=False naming its
Cluster". **Match the return shape to what the caller can actually do with it.**

**Running the stack reconciler alone.** The manager registers `PaymentStackReconciler`
and nothing else. A `ManagedApp` controller in the same manager would reconcile
the child apps and overwrite the `Ready` conditions this test fabricates on them —
and those fabricated conditions are the entire setup. This is the envtest
ceiling from lesson 0001 used deliberately: no kubelet means nothing moves unless
the test moves it, which is a limitation when you want realism and a *tool* when
you want to pin an ordering.

### 3.7 A conformance table shrinks, and UID becomes the assertion

The chaos suite pinned "six owned objects nothing watches" as six positive
conformance cases. Two of them are now watched, so the suite has to change — and
how it changes is the point: it does not delete the two cases, it **inverts**
them.

```go
	// The negative half: the four statically-nameable kinds from the harness's
	// table, every one of them a ManagedApp's.
	cases := unwatchedKinds
	if len(cases) != 4 {
		t.Fatalf("the unwatched-kind table has %d entries, want 4 (S6a–S6d)", len(cases))
	}

	watched := []unwatchedKind{ /* the CNPG Cluster and the Redpanda Topic */ }

	// One batch for the steps both halves share — the precondition and the
	// deletes. Splitting those would put the two halves in different windows and
	// give up the control the file comment describes.
	all := append(append([]unwatchedKind{}, cases...), watched...)
```

**`append(append([]unwatchedKind{}, cases...), watched...)` is not verbosity.**
`cases := unwatchedKinds` copies the *slice header* — pointer, length, capacity —
so `cases` and the package-level table share a backing array. Writing `all :=
append(cases, watched...)` would append into that shared array whenever its
capacity allows, silently overwriting whatever follows the table's fourth element
in memory, and handing the caller a slice that aliases package state. Today the
table is a composite literal with `cap == len == 4`, so `append` would allocate
and the bug would not fire — which is exactly the kind of accident that breaks
the day somebody adds and removes a fifth entry. Starting from an explicit empty
literal makes the copy unconditional. **In Go, "I want a copy of this slice plus
these" is spelled with a fresh backing array, always.**

Then the identity check, which is the second review finding of the milestone in
the same shape as the first — an assertion that could pass without the thing being
true:

```go
	deletedUIDs := make([]types.UID, len(watched))
	for i, c := range watched {
		obj := unwatchedObject(c, ns, parents[c.parent])
		if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("read %s %s/%s before deleting it: %v", c.gvk.Kind, ns, obj.GetName(), err)
		}
		deletedUIDs[i] = obj.GetUID()
	}
```

```go
		case obj.GetUID() == deletedUIDs[i]:
			t.Errorf("%s %s/%s is present %s after it was deleted but carries the UID "+
				"it had before (%s); a UID is never reused, so this is the object the "+
				"delete was issued against and not one bosun applied back — most likely "+
				"a finalizer is holding it in graceful deletion, which makes the watch "+
				"look like it fired when nothing was restored", ...)
```

**Presence is not restoration.** A `Get` that succeeds answers "an object with
this name exists", and an object being held in graceful deletion by a finalizer —
`deletionTimestamp` set, finalizers non-empty — reads as present indefinitely. So
a presence-only assertion cannot distinguish "bosun re-applied it" from "the
delete never completed". `metadata.uid` can: Kubernetes assigns a fresh UID per
object and never reuses one, so a *different* UID is proof of a new object. The
comment is honest that this is hardening rather than a fix — nothing sets a
finalizer on those kinds in that cluster today — which is the right register for
a guard against a state that is currently unreachable.

The `switch` with no tag and three cases (`apierrors.IsNotFound(err)`, `err != nil`,
`obj.GetUID() == deletedUIDs[i]`) is the idiomatic Go form for "classify this
outcome": case order is semantics, `IsNotFound` must be tested before the general
`err != nil`, and a fourth implicit case — everything fine — is the empty default.

One more thing worth reading in that file: the new comment section titled *"Why
the restored Cluster and Topic cannot rescue the four"*. The positive half's
restoration **is** a `PaymentStack` reconcile inside the quiet window, which is
the exact event the negative half claims does not reach its four objects. The
containment argument is written out rather than assumed: `Owns()` maps an event
to the object's controller owner reference and enqueues *that one object*; a
`PaymentStack` reconcile writes only children it composes from its own spec and
reads only `ManagedApp`s whose controller reference carries its own UID; the four
negative objects hang off a standalone `ManagedApp` the stack never names. **When
you add a positive assertion into a window that existing negative assertions
share, you owe the file a proof that the new one cannot satisfy the old ones.**

---

## 4. What would break

### 4.1 Failure modes this design handles

- **A generated object the cluster rejects.** The webhook path is now covered at
  three tiers: a unit test on the label grammar, a whole-map equality test, and a
  demo run that would fail at P3 with a message naming the apply.
- **A child that turns Ready last.** Both third-party kinds wake the stack where
  they are served, and an envtest regression test imposes the exact ordering the
  live defect needed.
- **A bare cluster.** The capability probe skips the watch and logs one Info
  line; `make dev-run` still boots. Failing to *ask* (an unreachable API server)
  is a different, fatal outcome.
- **A demo that silently asserts nothing.** Three cardinality checks — the app
  count against the declared apps, the non-empty rule-group list, the
  exactly-one dashboard ConfigMap — plus a Go `checked == 0` guard.
- **A second `make demo` while a demo cluster is up.** Fails at preflight, names
  `make demo-down`, and leaves the running cluster untouched — because the whole
  preflight is above the trap.
- **A run that blows the budget.** Reported as a failure with a non-zero exit,
  instructions printed, and the cluster kept.
- **A stale manager or port-forward holding a port.** Four `/dev/tcp` probes
  before the cluster is created, so you learn in the first second rather than
  after four minutes.
- **A host that cannot hold the stack.** `MemAvailable` and (in the chaos
  script) inotify instances are read up front and failed on *with the number*,
  because a kind node is a container with no memory limit and no cluster config
  can fix a host property.
- **A cleanup that runs before anything exists.** Every variable the trap reads
  is declared above the trap, and every process kill is guarded by `kill -0`.

### 4.2 What it does not prove

Everything in §2.6, and one more: the demo asserts that Grafana *serves* the
dashboard and that a query from one of its panels returns series. It does not
assert that any panel *renders correctly*, or that the dashboard's other panels
have data. That is a deliberate stop — pixel assertions on Grafana are a
different project — and it means a dashboard could be served, queryable, and
visually wrong.

### 4.3 Bugs a newcomer would plausibly have written here

**In bash:**

- `for group in $(kubectl ...)` — the shipped bug. Under `set -euo pipefail`
  this looks maximally defensive and is silently vacuous.
- `local count=$(cmd)` — status masked by the `local` builtin. The most common
  `set -e` hole there is.
- `x="$(a):$(b)"` — only `b`'s status survives.
- `((FLAG++))` to set a flag — returns 1 when the old value was 0, aborting the
  script under errexit at the moment of success.
- `trap cleanup EXIT` at the top of the file, before the preflight — the second
  review finding, and the reason a run that never created anything deleted
  somebody else's cluster.
- `echo "cleaning up"` before `local status=$?` in the trap — `$?` is now
  `echo`'s status, and every run exits 0.
- Recomputing a generated value (`"${app}-dashboard"`, or a `sha256sum`
  pipeline) instead of reading it back.
- `mapfile -t arr <<<"${maybe_empty}"` and assuming an empty array — a here-string
  always yields one (empty) element.
- Expanding `"${ARRAY[@]}"` under `set -u` when the array may be empty.

**In Go:**

- `if _, ok := err.(*meta.NoKindMatchError); ok` instead of
  `meta.IsNoMatchError(err)` — compiles, passes a hand-rolled test, and takes the
  fatal branch on a real bare cluster because the real mapper wraps the error.
- Taking `mgr ctrl.Manager` in `ownsIfServed` because that is what the caller
  has — and thereby making the skip branch reachable only from a live cluster
  that, by construction, cannot exhibit it.
- `model.LabelName(k).IsValid()` — the obvious call, which validates under
  whatever the package-level `NameValidationScheme` happens to be (UTF-8 by
  default) and passes the exact string that broke production.
- Setting `model.NameValidationScheme = model.LegacyValidation` in the test
  instead of naming the scheme at the call site — global mutation, cross-test
  bleed, and a data race under `-race` the moment anything runs in parallel.
- A range loop full of assertions with no check that it ran — §3.1's bug in Go.
- `append(cases, watched...)` where `cases` aliases a package-level table.
- Asserting presence to prove restoration, rather than comparing UIDs.
- `stopped := make(chan error)` unbuffered for `mgr.Start` — leaks the goroutine
  on any path that does not receive.
- `:=` inside an `if` body when you meant to assign the outer `b` — shadowing,
  and the watch registration silently disappears.

---

## 5. Compared to what you know

- **`set -e` is not exceptions.** The instinct from Java/Python is "an error
  propagates unless I catch it". `set -e` is closer to "the shell checks the exit
  status of *some* commands in *some* positions and exits if it is non-zero", with
  a documented list of exemptions: conditions of `if`/`while`/`until`, all but the
  last command of `&&`/`||` lists, anything negated with `!`, and — the one that
  bit here — expansions in a `for` word list, which are not commands at all.
  Worse, the exemption is *dynamically scoped*: a function called from a condition
  has errexit disabled throughout its body. Treat `set -e` as a safety net with
  named holes, not as a language feature.
- **The capability probe is feature detection.** `if ('geolocation' in navigator)`
  in a browser, or `hasattr(obj, 'method')` in Python: ask the environment what it
  supports rather than assuming. What differs is the failure cost — here, guessing
  wrong does not degrade a feature, it prevents the process from starting.
- **`Owns()` is a subscription, not an annotation.** The closest mainstream
  analogy is a message-broker subscription: if you do not subscribe to the topic,
  the message is not slow, it is *absent*. The analogy breaks in the direction
  that matters: a Kubernetes controller is level-triggered, so a missed event is
  not a lost update — the state is still readable — it is a *missed trigger to
  read*. That is why the symptom was a frozen condition with correct data
  underneath rather than corrupted data.
- **`meta.RESTMapper` as a parameter is constructor injection**, exactly as you
  would inject a `Clock` or a `Repository` in Java. Go's twist is that the
  interface is declared by the *consumer*, and the implementation never mentions
  it — no `implements` keyword, no import from the interface's package required.
- **`metadata.uid` is a surrogate primary key**, and `metadata.name` is a natural
  key that can be reused. Comparing UIDs to prove "this is a different row" is the
  same move as comparing surrogate ids rather than business keys after a
  delete/insert. The `resourceVersion` used in §3.6 is the ETag: opaque, only
  meaningful for equality, and never comparable across resources.
- **`logr.Logger` is not `slf4j.Logger`.** It is a struct passed by value with an
  interface (`LogSink`) behind it, it has no severity levels — only `Info` with
  verbosity `V(n)` and `Error` — and its `Info` takes alternating key/value pairs
  rather than a format string. The "which level is this?" question becomes "is
  this an error somebody must act on, or a fact somebody may want?" — which is
  precisely the distinction the skip branch makes.
- **Go closures capture variables, not values** — like JavaScript's `let`
  closures, unlike Java's effectively-final locals. That is what makes `settledAt`
  work as poll state, and it is the same mechanism behind Go's pre-1.22 loop
  variable trap (fixed in 1.22, and this repo is on 1.26).
- **Where the shell analogy to a "script" breaks entirely:** in Java or Python
  you would express this demo as a program with a `try/finally`, real types and a
  test suite. The reason it is bash is that every operation here is an
  out-of-process CLI invocation (`kind`, `helm`, `kubectl`, `curl`, `jq`) whose
  behaviour is the interface — and a Go program that shells out to all five buys
  types for the 5% of the logic that is not process orchestration. The bill for
  that trade is §3.1.

---

## 6. Gotchas & idioms

- **`$?` is destroyed by the next command.** In a trap, capture it on the first
  line or lose it.
- **`SECONDS` keeps counting inside the trap.** Snapshot it before teardown or
  your elapsed line charges the demo for a `kind delete`.
- **`((expr))` returns 1 when the expression is zero.** Post-increment from 0
  evaluates to 0. `((x++))` under `set -e` is a landmine; `((++x))` and `x=1` are
  not.
- **`local x=$(cmd)` masks the status; `local x` + `x="$(cmd)"` does not.**
  Same for `export`, `readonly`, `declare` — every declaration builtin.
- **Two command substitutions in one assignment: only the last status survives.**
- **A here-string over an empty variable produces one empty element, not an empty
  array; process substitution over empty output produces an empty array.** Know
  which one you wrote.
- **`"${ARR[@]:-}"` under `set -u`** for arrays that may be empty when the code
  runs.
- **`kill -0` asks "may I signal this pid", not "is it healthy"** — and a zombie
  answers yes (lesson 0011 built a whole reaper around that).
- **A bare `/dev/tcp` connect is the right port check** when the service answers
  401: `curl --fail` would report a very-taken port as free.
- **Nil pointer receivers do not panic by themselves in Go** — only dereferencing
  does. That is what makes "pass `nil` and see if it explodes" a legitimate,
  precise test tripwire rather than a hack.
- **A short variable declaration reuses same-scope variables**, so `b, err := f()`
  re-assigns an existing `b`; inside a new block it would shadow it instead.
- **`unstructured` accessors are three-valued** (`value, found, err`): absent and
  wrong-typed are different answers.
- **Slice headers are copied; backing arrays are not.** `append` to a slice that
  aliases package state is a write to package state whenever capacity allows.
- **A package-level `var` that changes library behaviour is a global mode
  switch** — name the mode at the call site instead, and never mutate it from a
  test.
- **`reflect.DeepEqual` on the whole map** when the failure mode is an extra key;
  field-by-field comparisons are blind to additions.
- **Buffer a result channel of capacity 1** for a goroutine whose value may never
  be received on a failure path.
- **`t.Context()` is cancelled just before cleanups run**, which is what makes
  "goroutine + `<-stopped` in `t.Cleanup`" a join rather than a deadlock.

---

## 7. Check yourself

1. Write a five-line bash script with `set -euo pipefail` that (a) runs a command
   which fails, (b) iterates its output in a `for` loop containing `exit 1`, and
   (c) prints "done" afterwards. Predict the output and the exit status before
   running it. Then change only the loop's *source* so the script fails, without
   adding an `if`. Finally: name the two distinct reasons the shipped fix in
   `demo.sh` needs **both** a plain assignment and a `-z` check.

2. In `hack/demo.sh`, replace `DEMO_COMPLETE=1` with `((DEMO_COMPLETE++))` and
   run a demo that passes every assertion in four minutes. Describe exactly what
   the operator sees: which lines print, what the cluster's fate is, and what the
   exit status is. Then answer the design half: given `DEMO_COMPLETE`, is the
   `status -ne 0` term in the trap's condition still doing any work, and what
   would you lose by dropping it?

3. `TestOwnsIfServedSkipsAKindTheClusterDoesNotServe` passes `nil` as the
   builder. Explain why that is not an immediate panic in Go, what specific
   statement inside `builder.Owns` would make it panic, and what class of future
   edit this catches that `b != nil` alone would not. Then: what would break if
   `ownsIfServed` returned a *fresh* `builder.Builder` on the skip path instead of
   the one it was given?

4. You have a green demo cluster. You edit
   `config/demo/values-kube-prometheus-stack.yaml` to remove
   `serviceMonitorSelectorNilUsesHelmValues: false`, `helm upgrade`, and re-run
   only the P1 assertion. It passes. Give two independent reasons it might have
   passed, say which one has a five-minute clock attached, and describe the
   cheapest procedure that makes this negative control trustworthy.

5. In `unwatched_kinds_test.go`, `all := append(append([]unwatchedKind{}, cases...), watched...)`.
   Explain what `all := append(cases, watched...)` would do given that
   `cases := unwatchedKinds` and `unwatchedKinds` is a package-level composite
   literal — including whether it is a bug *today*. Then explain why the positive
   subtest compares `metadata.uid` rather than simply asserting the object exists,
   and construct the concrete cluster state in which the presence-only version
   reports a passing watch while nothing was restored.

<details>
<summary>Answers</summary>

**1.** The script prints the failing command's stderr and then `done`, exiting
**0**. The `for` body never runs, so its `exit 1` is unreachable, and the
command substitution's status is discarded by word-list expansion — errexit never
sees a non-zero simple command. To make it fail without an `if`, assign first:
`out="$(cmd)"` is a simple command whose status *is* the substitution's, so
errexit fires. The two reasons the real fix needs both parts: (i) the plain
assignment covers `kubectl` *failing* — wrong name, absent object, RBAC — by
restoring a status errexit can act on; (ii) `-z` covers `kubectl` *succeeding
with empty output*, which is a real state (the `PrometheusRule` exists but
declares no groups, e.g. a foreign object with the right name) and which errexit
cannot see, since exit status 0 is exit status 0. A third, smaller reason lives in
the next line: `mapfile <<<""` would produce one empty element, so without `-z`
the loop would wait 300 s for a rule group named "".

**2.** `DEMO_COMPLETE++` is a post-increment: it stores 1 and *evaluates* to 0, and
`((expr))` returns exit status 1 when the expression evaluates to zero. Under
`set -e` that aborts the script immediately. The operator sees: the final
`kubectl get paymentstack,managedapp` output and its step line, then **nothing** —
no `export KUBECONFIG` line, no Grafana password command, no port-forward
instructions — then the trap's output. The cluster **survives** (the trap sees
`status=1` but `DEMO_COMPLETE=1`, so the delete is skipped), the manager and both
port-forwards are killed, the elapsed line prints, and the script exits **1**. A
perfect run, reported as a failure, with the instructions suppressed. On the
design half: today the `status -ne 0` term is nearly redundant, because there is
no path that exits 0 before the flip — the flip is the last thing before the
instructions and the only `exit 0` in the file is `-h`, which happens before the
trap is armed. Dropping it would make the condition `DEMO_COMPLETE -eq 0`, which
is behaviourally identical *now*. What you lose is defensiveness against a future
early `exit 0` (a `--dry-run`, a "cluster already correct, nothing to do" path):
such a run has built nothing, `DEMO_COMPLETE` is 0, and the trap would delete a
cluster that a *successful* earlier run had left up. Keeping both terms means the
delete requires both "the run failed" and "the run did not finish building" — the
conjunction is the honest statement of "half-built".

**3.** A method with a pointer receiver called on a `nil` pointer is a normal
call in Go: the receiver is simply `nil` inside the method, and methods that never
dereference it (a `String()` that returns a constant, `(*metav1.Time).IsZero`)
work fine. `Builder.Owns` panics at `blder.ownsInput = append(blder.ownsInput,
input)`, which both reads and writes a field through the nil pointer. The class of
edit it catches: *any* future rearrangement in which the skip path reaches
`b.Owns(...)` — for example hoisting the `child` construction and the `Owns` call
above the probe, or converting the early return into a fallthrough. `b != nil`
only checks the value that comes back; the nil argument checks the *path taken*,
and fails with a stack trace pointing at the offending line rather than a value
diff. Returning a fresh builder on the skip path would compile and pass any test
that only asserts `err == nil`: at the call site, `b` would be replaced by a
builder with **no `For()` and no `Owns(ManagedApp)`**, and `Complete(r)` would then
fail with controller-runtime's "must provide a For(...)" error — or, if `For` had
been re-applied, silently drop the ManagedApp watch. That is exactly the contract
`b != nil` pins.

**4.** Reason one: **the PromQL lookback window.** An instant query returns the
most recent sample within (by default) five minutes, so a target Prometheus
stopped scraping ninety seconds ago still answers `up == 1`. That is the one with
the clock on it. Reason two: **nothing forced Prometheus to re-read its
configuration for the *right* object** — the `ServiceMonitor` still exists, the
Prometheus custom resource's selector change has to be noticed by
prometheus-operator, rendered into a new config secret and reloaded, and until
that completes the old target list is live. (A third, sloppier possibility: the
`helm upgrade` did not restart or reload the Prometheus pod at all.) The cheapest
trustworthy procedure: `make demo-down`, apply the broken values, and run
`make demo` **from no cluster**, so no series and no scrape config predate the
change. A negative control has to be run somewhere it can actually be negative.

**5.** `cases := unwatchedKinds` copies the slice header, so both refer to the
same backing array. `append(cases, watched...)` appends *into that array* when
`cap(cases) > len(cases)`, overwriting whatever follows — and returns a slice that
aliases package state. Today `unwatchedKinds` is a composite literal with
`cap == len == 4`, so `append` must allocate a new array and there is **no bug
right now**; it is a latent one that fires the day the table is built any other
way (`make([]unwatchedKind, 0, 8)`, or a table assembled with `append`). The
double-append with a fresh empty literal makes the copy unconditional and costs
one allocation in a test. On UIDs: `Get` succeeding means "an object with this
name exists", and an object in graceful deletion — `deletionTimestamp` set,
finalizer not yet removed — satisfies that indefinitely. The concrete false-green
state: something (a future CNPG or Redpanda operator, or a policy controller)
puts a finalizer on the `Cluster`; the test's `Delete` sets `deletionTimestamp`
and returns; ten seconds later `unwatchedObjectExists` reads the *same* object,
still present, and the presence-only assertion reports "the watch fired and bosun
restored it" when bosun did nothing at all. Comparing `metadata.uid` against the
value captured before the delete distinguishes them, because Kubernetes assigns a
fresh UID per object and never reuses one.

</details>

---

## 8. Further reading

- [Bash Reference Manual — The Set Builtin](https://www.gnu.org/software/bash/manual/bash.html#The-Set-Builtin)
  — read the `-e` paragraph in full, especially the exemption list and the
  sentence stating that a shell function executing in a context where `-e` is
  ignored has `-e` ignored throughout its body. That paragraph is §3.1.
- [Bash Reference Manual — Shell Arithmetic](https://www.gnu.org/software/bash/manual/bash.html#Shell-Arithmetic)
  and the `((...))` compound command: "the exit status is 0 if the value of the
  expression is non-zero" — the inversion behind the `((DEMO_COMPLETE++))` trap.
- [Prometheus — Data model](https://prometheus.io/docs/concepts/data_model/) and
  [Kubernetes — Labels and Selectors, syntax and character set](https://kubernetes.io/docs/concepts/overview/working-with-objects/labels/#syntax-and-character-set)
  — the two grammars of §2.4, side by side. Read them together once and the
  distinction becomes permanent.
- [Prometheus — Querying basics](https://prometheus.io/docs/prometheus/latest/querying/basics/)
  — instant vectors and the lookback window that makes a warm-cluster negative
  control lie.
- [`k8s.io/apimachinery/pkg/api/meta`](https://pkg.go.dev/k8s.io/apimachinery/pkg/api/meta)
  — `RESTMapper`, `NoKindMatchError` (note its `Is` method) and `IsNoMatchError`.
- [`sigs.k8s.io/controller-runtime/pkg/builder`](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/builder)
  — `Builder`/`TypedBuilder`, `For`, `Owns`, and what `Complete` does with them.
- [`github.com/prometheus/common/model`](https://pkg.go.dev/github.com/prometheus/common/model)
  — `ValidationScheme`, `LegacyValidation`, and the deprecation notes on
  `NameValidationScheme` and `LabelName.IsValid`.
- [Kubernetes — Object Names and IDs](https://kubernetes.io/docs/concepts/overview/working-with-objects/names/)
  — UIDs are unique across the whole lifetime of a cluster, which is the property
  §3.7's assertion rests on.
- [Go — Errors are values](https://go.dev/blog/errors-are-values) and
  [Working with Errors in Go 1.13](https://go.dev/blog/go1.13-errors) — `%w`,
  `errors.Is`, and custom `Is` methods.

---

## Related decisions

The M7b decisions this lesson explains are recorded in [`docs/adr/`](../adr/) as
**ADR-0062** (the demo installs the CloudNativePG and Redpanda operators rather
than relying on vendored CRDs — §2.1), **ADR-0063** (Helm as a demo-only tool
dependency), **ADR-0064** (the demo cluster is a durable artifact with its
kubeconfig under `bin/demo/` — including the clause that the teardown predicate is
whether the cluster is a *finished deliverable*, not whether the script exited
zero, §2.2, and the read-the-value-back rule, §2.5), **ADR-0065** (alert labels
carry `severity` only — §2.4) and **ADR-0066** (the third-party children are
watched if and only if their CRD is served when bosun starts — §2.3).

The standing decisions this milestone changed or leaned on:

[ADR-0055](../adr/0055-an-owned-object-is-pre-read-only-if-the-controller-already-owns-it.md)
(an owned object is pre-read only if the controller already `Owns()` it — its
*decision* is untouched, but its Consequences now name four unwatched objects
rather than six: §2.3, §3.7) ·
[ADR-0048](../adr/0048-a-missing-crd-is-success-on-both-the-apply-and-the-delete.md)
(a missing CRD is success on the apply and the delete — extended here to a new
site, because `mgr.Start` fails *fatally* where the apply path merely returns a
readable error, so a probe is the only available reading: §2.3, §3.2) ·
[ADR-0061](../adr/0061-a-negative-assertion-settles-on-quiescence-not-readiness.md)
(a negative assertion settles on quiescence — its re-open trigger was evaluated
and **has not fired**: no resync was introduced, §2.3, §3.6) ·
[ADR-0060](../adr/0060-the-chaos-suite-is-a-go-package-behind-a-build-tag.md)
(the chaos suite behind a build tag — re-scoped, not re-argued: §3.7) ·
[ADR-0023](../adr/0023-vendored-third-party-crds-outside-the-kustomize-overlay.md)
(vendored CRDs stay out of the kustomize overlay — the reason `make dev-install`
leaves a bare cluster, which is the configuration the probe's skip branch exists
for) ·
[ADR-0006](../adr/0006-out-of-cluster-run-target-no-rbac-markers.md) (the manager
runs out-of-cluster on const addresses — why the demo kills it on every path and
preflights `:8080`/`:8081`) ·
[ADR-0028](../adr/0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md)
(owner-UID-scoped lists — the containment argument in §3.7) ·
[ADR-0002](../adr/0002-stdlib-testing-no-ginkgo.md) (stdlib `testing`, which is
what makes a 41-line no-cluster unit test the natural home for a cluster-shape
branch)

The prior art these lessons build on:

[Lesson 0010](0010-m6-a-watch-is-a-read-budget.md) (a watch is a read budget —
§2.3 is the same decision re-priced once an operator existed to give the children
a status; the six kinds that lesson declined to watch are now four) ·
[Lesson 0011](0011-m7a-ready-is-not-settled.md) (`Ready` is not settled — §3.6's
two-poll settle is `waitQuiescent`'s argument in miniature, and §3.7 is that
suite absorbing a contract change rather than being deleted by it) ·
[Lesson 0007](0007-m4b-proving-an-absence.md) (proving an absence — §3.1 and §3.5
are that lesson's principle in its most embarrassing form: an assertion that ran
zero times and said so to nobody) ·
[Lesson 0001](0001-m0-api-machinery-and-what-tests-prove.md) (what a test
actually proves — the envtest ceiling that let an illegal `PrometheusRule` store
cleanly for a whole milestone, used deliberately in §3.6 to pin an ordering)
