# ADR-0064: The demo cluster is the deliverable, so it is durable, read back from, and deleted only when unfinished

- **Status:** Accepted · diverges from `hack/preview-e2e.sh` and `hack/chaos-e2e.sh` deliberately · reads on [ADR-0042](0042-the-ttl-and-the-adoption-refusal-are-proven-on-a-live-cluster.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
The two cluster scripts that came before this one exist to prove something and then vanish: a scratch
kubeconfig under `mktemp`, an EXIT trap that deletes the cluster whether the run passed or failed.
`make demo` inverts that. Its deliverable **is** the cluster — Prometheus scraping the generated
`ServiceMonitor`s, Grafana serving the generated dashboards, something a human opens a browser
against. Three separate things follow from the inversion, and they are recorded together because each
one is only correct given the other two: where the kubeconfig lives, where the script gets the values
it asserts on, and when the trap is allowed to destroy anything.

## Decision

**1 — The cluster is a durable artifact.** `KUBECONFIG` is `${PWD}/bin/demo/kubeconfig`
(`demo.sh:236-242`): absolute, because it is printed for a human to `export` into their own shell, and
under `bin/` because that directory is already gitignored build output that `LOCALBIN` points at. The
cluster name `bosun-demo` is a `readonly` in the script and a literal in the Makefile, with no
override knob — `bosun-dev` belongs to whoever is developing, `bosun-demo` belongs to this script, and
a variable could only ever delete a cluster the script never created (`Makefile:101-108`). Deletion
is a separate verb, `make demo-down`, which removes the cluster and `bin/demo`. A second `make demo`
while one is up fails at preflight and names that verb (`demo.sh:290`), leaving the running cluster
untouched.

**2 — Every generated value is read back from the cluster, never recomputed in bash.** Grafana's
credentials come out of `kubectl get secret kps-grafana`, never a literal. A dashboard's `uid` is read
from the ConfigMap's JSON. The panel query is *lifted out of a panel* of the dashboard bosun
generated, with its template variables resolved from that same dashboard's `templating.list`
(`demo.sh:690-701`) — a query written into the script instead would prove that Prometheus answers
*this file*, which is not the claim. **Review round 1 found the one place this was broken and it is
worth naming:** the dashboard ConfigMap was located by re-deriving `"${app}-dashboard"` in bash — a
second implementation of `dashboardConfigMapName` (`managedapp_objects.go:335`), silently correct
until the suffix changes. It is now selected by the labels bosun actually writes,
`app.kubernetes.io/name=<app>,app.kubernetes.io/managed-by=bosun,grafana_dashboard=1`, requiring
**exactly one** match (`demo.sh:711-717`): zero means bosun did not write it, two means two ConfigMaps
each claim to be this app's dashboard, and a bare `[0]` would silently read whichever sorted first.

**3 — The teardown predicate is the fact, not a proxy for it.** *The trap's teardown predicate is
whether the cluster is a finished deliverable, not whether the script exited zero: once every
assertion has passed, a non-zero exit (the budget tripwire, or a Ctrl-C) leaves the cluster up; a run
that fails before that point is torn down, because a half-built cluster blocks the next `kind create`
on its name.* The mechanism is one variable: a script-scope `DEMO_COMPLETE=0` declared before the trap
is armed (`demo.sh:262`, a plain assignment and never `((DEMO_COMPLETE++))`, which evaluates to the
old value `0` and so returns non-zero under `set -e`), flipped to `1` immediately after the last
observability assertion (`demo.sh:747`). Cleanup's single branch is
`[[ "${status}" -ne 0 && "${DEMO_COMPLETE}" -eq 0 ]]` (`demo.sh:358`) and it gates the log tails and
the delete together. The manager and port-forward kills stay **unconditional**: those are leaks, not
deliverables. The budget check sits *below* the human-facing instructions, so they are true on both
paths.

## Alternatives considered
- **A scratch kubeconfig like the other two scripts.** Rejected: the cluster survives the script, so a
  kubeconfig that does not is a deliverable nobody can open.
- **A `--keep` flag, or a `BUDGET_SECONDS` environment knob.** Rejected: the razor already cut
  `--teardown`, this script takes no arguments, and a budget knob makes the milestone's own success
  metric skippable by whoever is failing it.
- **Warn on over-budget and exit 0.** Rejected: that is not an assertion. The exit status is what a CI
  job reads.
- **Special-case the budget inside the trap.** Rejected: it encodes an exception instead of correcting
  a wrong predicate, and leaves Ctrl-C-after-success still destroying a good cluster.
- **`trap - EXIT` then `exit 1` on the budget path.** Rejected: disarming the trap also disarms the
  process kills, leaving something bound to `127.0.0.1:8080` and `:8081`.
- **Move the budget check into `cleanup`.** Rejected: it breaks cleanup's invariant that it captures
  the status first and re-raises it last, and can change a status it only ever reports.
- **Drop the delete from the trap entirely.** Rejected: a run that dies during `kind create`'s image
  pull leaves a named cluster that blocks the next run — the exact fact clause 3 is conditioned on.
- **Recompute derived names in bash and skip the reads.** Rejected by finding 3 above: it is a second
  implementation of a naming rule, and it passes right up until the two implementations disagree.

## Consequences
A passing `make demo` leaves a kind cluster occupying the host until someone runs `make demo-down`,
alongside `bosun-dev` and any scratch cluster — deliberate, and the reason the port preflight and the
existing-cluster check run *before* the trap is armed. The assertions now break loudly when bosun
renames something, because they ask the cluster instead of agreeing with the script. Both clause-3
paths were proven live: over budget (temporarily 60s) exited 1 with the cluster and its kubeconfig
intact; a mid-run failure (`--timeout=1s`) dumped the manager log and deleted the cluster, byte-for-byte
as before. Ctrl-C after the flip now also keeps the cluster — a bonus of testing the fact rather than
the proxy, not a separate feature.
