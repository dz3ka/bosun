#!/usr/bin/env bash
#
# The demo: one kind node, three real operators, a Redpanda broker for bosun's
# stack to point its topics at, and then bosun itself reconciling a PaymentStack
# on top of all of it until the stack reports Ready (PRD F9).
#
# What separates this from the other two cluster scripts here is what it leaves
# behind. hack/preview-e2e.sh and hack/chaos-e2e.sh exist to prove something and
# then vanish — scratch kubeconfig, EXIT trap that deletes the cluster whether
# the run passed or failed. This script's entire deliverable *is* the cluster:
# something a human opens Grafana against. So the kubeconfig is a durable
# artifact under bin/ (already gitignored build output), and the trap deletes
# the cluster only when the run left a half-built one behind. A run whose
# assertions all passed leaves the cluster up on purpose — including one that
# then trips the budget gate below and exits non-zero.
#
# Why real operators rather than the vendored CRDs under config/crd/vendor/.
# Those schemas make objects *creatable*, which is all bosun's own tests need
# (ADR-0023), and nothing reconciles them. A PaymentStack's readiness is derived
# from what its children say about themselves — deriveStackConditions reads
# status.conditions[Ready] off the API server — so on a cluster with schemas and
# no operators the stack never becomes Ready and there is nothing to demo. The
# operators installed below are what make readiness a claim instead of a wish.
#
# Order is load-bearing, and was checked rather than assumed: applyChild
# (internal/controller/paymentstack_controller.go:414-423) has no
# meta.IsNoMatchError tolerance, unlike ensureOwnedObjects. Every CRD the stack
# writes against, and the Redpanda cluster its topics reference, must exist
# before the stack is applied.
#
# Chart pins, resolved with `helm search repo <chart> --versions` on 2026-08-03
# and hard-coded rather than ranged, because a demo whose dependencies float is
# a demo that breaks on a day nobody changed anything:
#   kube-prometheus-stack 88.1.3  (app v0.93.0)
#   cloudnative-pg        0.29.0  (app 1.30.0 — deliberately the same operator
#                                  version as config/crd/vendor/postgresql.cnpg.io_clusters.yaml,
#                                  so the demo runs the schema bosun's tests use)
#   redpanda/operator     26.2.1  (app v26.2.1)
#
# Usage: hack/demo.sh
# Run from the repository root; the paths below are relative to it. The operator
# layer measured 2m52s from no cluster on a 28-core / 26 GiB host with the images
# already in the node's cache: 35s for the cluster, 72s for kube-prometheus-stack,
# 18s + 25s for the two operators, 22s for the broker to report Ready. A first run
# on a cold machine pulls ~1 GB of Redpanda and roughly doubles that.
#
# The stack layer is now measured too, on the same host and from no cluster:
# 35s for the cluster, 77s for kube-prometheus-stack, 14s + 25s for the two
# operators, 22s for the broker, then 5s for the manager to report ready — the
# PaymentStack is applied at t+2m58s. Its children converge fast: both Topics
# Ready 8s after the apply, both ManagedApps at 14s and 15s, the CloudNativePG
# cluster at 48s. Every child is therefore Ready by roughly t+3m46s, comfortably
# inside the 15 minutes the milestone is measured against.
#
# And the end-to-end figure, on the same host and from no cluster: 4m22s to
# 4m30s across three full runs, from `kind create` to Grafana answering a query
# lifted out of a generated dashboard. The per-phase breakdown above is from the
# fastest of them and drifts by a few seconds run to run; the end-to-end range
# is the number to trust. That is what BUDGET_SECONDS below is a gate on, and the elapsed
# total is printed on every path this script can leave by, including the ones
# that fail — a run that dies at fourteen minutes and one that dies at forty
# seconds are different problems.
#
# The run reaching its end at all is the operator's doing rather than this
# script's, and it is worth reading before the last wait below is trusted.
# PaymentStackReconciler used to watch its ManagedApps alone. On the first full
# run every child of the stack converged and the stack still sat at Ready=False,
# because the CloudNativePG Cluster reported Ready 33 seconds after the last
# ManagedApp status event and that event was the last thing to wake the loop —
# a correct derivation from a reading nothing repeated, until `kubectl wait`
# gave up at 600s. SetupWithManager now Owns() the Cluster and the Topic too,
# each registered only where the cluster serves the kind. This script is what
# found that, which is the argument for a demo that asserts rather than one that
# demonstrates.
set -euo pipefail

# Its own cluster, named for this script and shared with nobody: bosun-dev is a
# developer's, bosun-preview-e2e and bosun-chaos-e2e belong to the two
# acceptance runs. An interrupted run leaves something a human recognises.
readonly CLUSTER='bosun-demo'
readonly DEMO_NS='bosun-demo'

# Pinned, and by tag rather than by digest. The constraint being served is a
# Kubernetes *version floor* — CloudNativePG 1.30 wants >= 1.29, the Redpanda
# operator >= 1.25 — which a tag satisfies exactly as well as a digest; nothing
# else in this repository pins by digest, and a digest would go stale on every
# kind bump for a tag re-push that has never happened.
readonly NODE_IMAGE='kindest/node:v1.34.0'

# The three operator installs, each pinned exactly. `--repo` rather than
# `helm repo add`: an install that names its chart repository inline leaves a
# developer's helm configuration exactly as it found it, which matters because
# this script is run on the machine a human is already working on.
readonly KPS_REPO='https://prometheus-community.github.io/helm-charts'
readonly KPS_VERSION='88.1.3'
readonly CNPG_REPO='https://cloudnative-pg.github.io/charts'
readonly CNPG_VERSION='0.29.0'
readonly REDPANDA_REPO='https://charts.redpanda.com'
readonly REDPANDA_VERSION='26.2.1'

# The four addresses this demo needs free. 8080 and 8081 are the manager's
# metrics and probe addresses, consts in cmd/main.go rather than flags
# (ADR-0006), so a stale manager holding either stops the one this demo starts
# from binding at all (Hotspot 7). 9090 and 3000 are the Prometheus and Grafana
# port-forwards. All four are checked here, before a cluster exists, because
# discovering a taken port after a four-minute setup is the most annoying way to
# learn it.
readonly PROMETHEUS_ADDRESS='127.0.0.1:9090'
readonly GRAFANA_ADDRESS='127.0.0.1:3000'
readonly REQUIRED_PORTS=(
  '127.0.0.1:8080'
  '127.0.0.1:8081'
  "${PROMETHEUS_ADDRESS}"
  "${GRAFANA_ADDRESS}"
)

# Where the observability assertions send their requests, and what they are
# forwarded from. kube-prometheus-stack names its Prometheus Service after the
# release *and* the chart; the names are read back from a live install rather
# than guessed, because a wrong one is a port-forward that exits instantly.
readonly MONITORING_NS='monitoring'
readonly PROMETHEUS_SERVICE='svc/kps-kube-prometheus-stack-prometheus'
readonly GRAFANA_SERVICE='svc/kps-grafana'
readonly PROMETHEUS_URL="http://${PROMETHEUS_ADDRESS}"
readonly GRAFANA_URL="http://${GRAFANA_ADDRESS}"

# 6 GiB, and a host property rather than a cluster one. A kind "node" is a
# container with no memory limit under either podman or docker, so no kind
# config can reserve or cap what this stack needs — Prometheus, Grafana, a
# Postgres cluster, a Redpanda broker and two apps come to roughly 3 GB, and the
# failure mode when the host cannot spare it is pods stuck Pending or OOMKilled
# ten minutes in. Measuring MemAvailable up front turns that into one line now.
readonly REQUIRED_MEM_KIB=$((6 * 1024 * 1024))

# Fifteen minutes, the number PRD F9 states the demo in, asserted here rather
# than left as a claim in a document. The gate is deliberately loose against the
# ~4.5 minutes measured above — it is not a performance test, it is the tripwire for the
# day an image pull, a chart or an operator turns four minutes into twenty
# without anybody noticing which. A run that trips it is a failed run — the
# milestone's promise is the cluster *and* the time it took to get one — but a
# failed run that nonetheless built the whole cluster, so the gate is checked
# last, below the instructions, and its cluster is kept.
readonly BUDGET_SECONDS=900

usage() {
  echo 'usage: hack/demo.sh' >&2
  echo '       creates a kind cluster, installs kube-prometheus-stack, CloudNativePG' >&2
  echo '       and the Redpanda operator into it, brings up a Redpanda broker, then' >&2
  echo '       runs bosun against it, waits for a PaymentStack to report Ready and' >&2
  echo '       then asserts that Prometheus scrapes it and Grafana serves its' >&2
  echo '       generated dashboards; leaves the cluster running once every' >&2
  echo '       assertion has passed — including on a run that then exceeds its' >&2
  echo '       time budget — with the manager and both port-forwards stopped' >&2
}

if [[ $# -gt 0 ]]; then
  case "$1" in
    -h|--help) usage; exit 0 ;;
    *) echo "demo: unknown argument '$1'" >&2; usage; exit 1 ;;
  esac
fi

# Every tool before anything can be mistaken for a result, in the same
# fail-closed spirit as the other scripts here: a missing tool is an error,
# never a skip. curl, jq and go are checked although the steps that need them
# come later — the point of a preflight is that it runs before the four minutes, not
# after them. helm is new to this repository and demo-only; kind and helm are
# the two most likely to be missing from a non-interactive shell's PATH even
# when installed, so their messages name the fix.
command -v go >/dev/null      || { echo 'demo: go not found on PATH' >&2; exit 1; }
command -v kubectl >/dev/null || { echo 'demo: kubectl not found on PATH' >&2; exit 1; }
command -v curl >/dev/null    || { echo 'demo: curl not found on PATH' >&2; exit 1; }
command -v jq >/dev/null      || { echo 'demo: jq not found on PATH' >&2; exit 1; }
command -v kind >/dev/null    || {
  echo 'demo: kind not found on PATH (run `make demo`, which adds GOPATH/bin)' >&2
  exit 1
}
command -v helm >/dev/null    || {
  echo 'demo: helm not found on PATH (see https://helm.sh/docs/intro/install/)' >&2
  exit 1
}

# The clock. Both numbers below are the reason this script prints anything at
# all about time: the milestone's claim is "in under fifteen minutes", and
# before this was measured nobody knew which of the three installs spends it. A
# step announces itself with the cumulative clock and closes the one before it
# with its own duration, so a run that gets slower says where.
STEP_NAME=''
STEP_STARTED_AT=0

clock() {
  printf '%dm%02ds' "$(($1 / 60))" "$(($1 % 60))"
}

close_step() {
  [[ -n "${STEP_NAME}" ]] || return 0

  echo "-- ${STEP_NAME}: $((SECONDS - STEP_STARTED_AT))s (cumulative $(clock "${SECONDS}")) --"
  STEP_NAME=''
}

step() {
  close_step
  echo
  echo "== $* [t+$(clock "${SECONDS}")] =="
  STEP_NAME="$*"
  STEP_STARTED_AT=${SECONDS}
}

fail() {
  echo "demo: $*" >&2
  exit 1
}

# Poll a predicate until it holds. Everything waited on below is the result of a
# reconcile that has not necessarily happened yet, so a bare read would be
# racing an operator rather than waiting for it. The deadline is what turns
# "never happens" into a failure instead of a hang.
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

# kind talks to podman on the machines this repository is developed on. The
# Makefile exports the same default with the same `?=` semantics (Makefile:15-16);
# it is repeated here because this script is also run directly, and a demo that
# only works through one entrypoint is a demo with a manual step.
export KIND_EXPERIMENTAL_PROVIDER="${KIND_EXPERIMENTAL_PROVIDER:-podman}"

# The durable kubeconfig, and the deliberate divergence from the other two
# scripts. Absolute, because it is printed for a human to export into their own
# shell, and under bin/ because that directory is already gitignored build
# output the Makefile's LOCALBIN points at.
readonly DEMO_DIR="${PWD}/bin/demo"
mkdir -p "${DEMO_DIR}"
export KUBECONFIG="${DEMO_DIR}/kubeconfig"

# The manager this script starts, and its log. Both are declared before the trap
# is installed so that cleanup can refer to them from any point in the run,
# including before the manager exists.
MANAGER_PID=''
MANAGER_LOG="${DEMO_DIR}/manager.log"

# The port-forwards the observability assertions make their requests through,
# and their shared log. Same reasoning as the manager's: declared before the
# trap so cleanup can refer to them from any point, including before any of
# them exists. An array because there are two and they die together.
PORT_FORWARD_PIDS=()
PORT_FORWARD_LOG="${DEMO_DIR}/port-forward.log"

# Whether the cluster is a finished deliverable. Flipped to 1 once the last
# observability assertion has passed, and declared here for the same reason as
# the two above: cleanup reads it from any point in the run, including before
# anything has been built. A plain assignment rather than `((DEMO_COMPLETE++))`,
# which evaluates to the *old* value 0 and so returns non-zero under `set -e`.
DEMO_COMPLETE=0

# A bare TCP connect and not a request: the manager's metrics endpoint answers
# an unauthenticated GET with 401, which `curl --fail` reports as a failure, so
# a port very much taken would read as a free one. Whether anything answers is
# not the question; whether this demo's processes can bind is.
address_is_taken() {
  local address="$1"

  (exec 3<>"/dev/tcp/${address%:*}/${address##*:}") 2>/dev/null
}

# Every preflight runs *before* the trap below is installed, which is a
# correctness requirement and not a matter of taste. The trap deletes the
# cluster named ${CLUSTER} on any non-zero exit, and a previous successful run
# deliberately left exactly that cluster up — so a preflight that failed with
# the trap armed would delete a working demo cluster on its way out of a run
# that never touched it. Nothing above this point can leave a half-built
# cluster behind, so nothing above this point needs a teardown.
step 'preflight: an existing cluster, ports and memory'

# The cluster this script is about to create, and the one the last successful
# run left running on purpose. `kind create` exits non-zero on a name that
# already exists, and that failure is not something to recover from here: which
# of the two clusters the operator wants is theirs to say, and `make demo-down`
# is how they say it. kind reads KIND_EXPERIMENTAL_PROVIDER, exported above, so
# this asks the same container engine the create will use.
if kind get clusters 2>/dev/null | grep --quiet --line-regexp "${CLUSTER}"; then
  fail "the kind cluster ${CLUSTER} already exists — a previous run left it up on purpose (that is this script's deliverable); run \`make demo-down\` to delete it and its kubeconfig, then run this again"
fi

for address in "${REQUIRED_PORTS[@]}"; do
  if address_is_taken "${address}"; then
    fail "something is already listening on ${address} — a stale manager or port-forward? (see ss -ltnp)"
  fi
done

# Read rather than assumed, and the measured number is printed either way: a
# preflight that fails without saying what it saw sends the reader to look it up
# themselves. /proc/meminfo is Linux-only, which is the same GNU-only bargain
# every other script in hack/ already makes.
[[ -r /proc/meminfo ]] || fail 'cannot read /proc/meminfo to check available memory'
mem_available_kib="$(awk '/^MemAvailable:/ { print $2 }' /proc/meminfo)"
[[ -n "${mem_available_kib}" ]] || fail '/proc/meminfo has no MemAvailable line'
echo "MemAvailable: $((mem_available_kib / 1024)) MiB (need $((REQUIRED_MEM_KIB / 1024)) MiB)"
if ((mem_available_kib < REQUIRED_MEM_KIB)); then
  fail "not enough free memory: $((mem_available_kib / 1024)) MiB available, $((REQUIRED_MEM_KIB / 1024)) MiB needed for Prometheus, Grafana, Postgres, Redpanda and the apps"
fi

# The trap always stops the manager, and deletes the cluster only when the run
# left a half-built one — which is the whole difference between this script and
# the other two. A demo whose deliverable is "a cluster with dashboards in it"
# must not delete that cluster the moment it finishes building it.
#
# The manager is the exception to that, and deliberately so: it runs
# out-of-cluster (ADR-0006 — there is no image and no config/manager here), so
# leaving it running would leave a process bound to 127.0.0.1:8080 and :8081 on
# the developer's own machine, which the next run's port preflight would then
# refuse to start against. The cluster outliving the script is the deliverable;
# a background process outliving it is a leak.
#
# A half-built cluster does get deleted: it is worse than none, because the next
# run's `kind create` would fail on the name and the kubeconfig left behind would
# point at something that no longer works. What the delete is conditioned on is
# that fact — DEMO_COMPLETE — and not on the exit status, which is only a proxy
# for it and the wrong one: the budget gate at the bottom of this script fails a
# run whose cluster is complete and correct, and deleting *that* leaves the
# operator with nothing after fifteen minutes. The log tails are conditioned the
# same way and deliberately so; forty lines of manager log diagnose a mid-run
# failure, and a run that only ran long had none to diagnose. The status is
# captured first and re-raised last, so a cleanup command's own exit code cannot
# turn a failed run green — and nothing here can change a status either way, it
# only decides what to destroy.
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

  # The port-forwards go the same way and for the same reason: they are local
  # processes holding 127.0.0.1:9090 and :3000, which the next run's own
  # preflight refuses to start against. The cluster is the deliverable, not the
  # two kubectl processes pointed at it.
  for pid in "${PORT_FORWARD_PIDS[@]:-}"; do
    if [[ -n "${pid}" ]] && kill -0 "${pid}" 2>/dev/null; then
      kill "${pid}" 2>/dev/null || true
      wait "${pid}" 2>/dev/null || true
    fi
  done

  if [[ "${status}" -ne 0 && "${DEMO_COMPLETE}" -eq 0 ]]; then
    # Before the directory holding it is removed: on a failed run the manager's
    # log is the first thing anyone wants, and it is about to be deleted.
    if [[ -s "${MANAGER_LOG}" ]]; then
      echo
      echo '== manager log (last 40 lines) =='
      tail -n 40 "${MANAGER_LOG}"
    fi

    # And the port-forwards', for the same reason: a refused connection or a
    # service name that does not resolve says so here and nowhere else.
    if [[ -s "${PORT_FORWARD_LOG}" ]]; then
      echo
      echo '== port-forward log (last 20 lines) =='
      tail -n 20 "${PORT_FORWARD_LOG}"
    fi

    echo
    echo '== the demo failed; deleting the kind cluster =='
    kind delete cluster --name "${CLUSTER}"
    rm -rf "${DEMO_DIR}"
  fi

  # The last line of every run that got as far as arming this trap, passing or
  # failing, and here rather than beside the budget check because a failure
  # exits from wherever it happened — a timed-out wait, a broken chart, Ctrl-C —
  # and "how long did that take" is asked of exactly those runs. The checks
  # above the trap (the tools, `-h`, the preflight) exit without this line and
  # lose nothing by it: they fail in the first second, on a run that never
  # started spending the budget the line reports against.
  echo
  echo "demo: elapsed $(clock "${elapsed}") (budget $(clock "${BUDGET_SECONDS}"))"

  exit "${status}"
}
trap cleanup EXIT

step "creating the kind cluster ${CLUSTER}"
# --wait turns a control plane that never comes up into a failure here rather
# than into a confusing timeout three steps later.
kind create cluster --name "${CLUSTER}" --image "${NODE_IMAGE}" --wait 120s

# The three operators, each into its own conventional namespace, each with
# --wait so a chart that never converges fails at its own step rather than at
# something downstream of it.
#
# Deliberately absent: the OpenTelemetry Operator. bosun generates an
# OpenTelemetryCollector per app, and ensureOwnedObjects already treats a
# missing CRD as a logged no-op (ADR-0048), so its absence costs nothing —
# while installing it would cost cert-manager, a fourth chart and the memory
# for both, in service of a signal this demo neither asserts nor renders.

step 'installing kube-prometheus-stack (Prometheus + Grafana)'
# The values file is where the interesting part is: the two selector settings
# without which Prometheus silently ignores everything bosun generates.
helm install kps kube-prometheus-stack \
  --repo "${KPS_REPO}" \
  --version "${KPS_VERSION}" \
  --namespace monitoring --create-namespace \
  --values config/demo/values-kube-prometheus-stack.yaml \
  --wait --timeout 10m

step 'installing the CloudNativePG operator'
helm install cnpg cloudnative-pg \
  --repo "${CNPG_REPO}" \
  --version "${CNPG_VERSION}" \
  --namespace cnpg-system --create-namespace \
  --wait --timeout 5m

step 'installing the Redpanda operator'
# crds.enabled is false by default in this chart, and the CRDs are what bosun
# writes against — without it the operator runs and serves no Topic kind at all.
helm install redpanda-operator operator \
  --repo "${REDPANDA_REPO}" \
  --version "${REDPANDA_VERSION}" \
  --namespace redpanda-system --create-namespace \
  --set crds.enabled=true \
  --wait --timeout 5m

step "creating the ${DEMO_NS} namespace and the Redpanda cluster"
kubectl create namespace "${DEMO_NS}"
kubectl apply -f config/demo/redpanda-cluster.yaml

# Minutes, not seconds, and by design: the operator renders the Redpanda Helm
# chart, pulls a ~1 GB broker image and waits for a StatefulSet to pass its own
# readiness probes. `kubectl wait` is used rather than a poll because the
# Redpanda CR reports a real Ready condition, and waiting on the condition the
# operator publishes is what makes this an assertion about the broker rather
# than about a pod count.
step 'waiting for the Redpanda cluster to become Ready'
kubectl wait --namespace "${DEMO_NS}" --for=condition=Ready \
  redpanda/payments-broker --timeout=600s

step 'three operators and the Redpanda cluster are Ready'
kubectl get deployments --all-namespaces \
  --selector 'app.kubernetes.io/instance in (kps,cnpg,redpanda-operator)'
kubectl get redpanda --namespace "${DEMO_NS}"

step "installing bosun's CRDs"
# bosun's three, and deliberately not the vendored third-party schemas under
# config/crd/vendor/ — the same apply `make dev-install` performs. Those exist so
# bosun's own tests can create Clusters and Topics against a cluster with no
# operators (ADR-0023); here the real operators own those schemas, and applying
# the vendored copies over them would replace a live CRD with a snapshot.
kubectl apply -k config/crd

step 'building the manager'
# The same build `make build` performs, and go build rather than `go run`: the
# trap has to be able to kill this process, and `go run` hands back the PID of a
# wrapper whose compiled child survives it (Hotspot 7).
go build -o bin/manager ./cmd

step 'starting the manager out-of-cluster'
# Out-of-cluster, as hack/preview-e2e.sh and hack/chaos-e2e.sh also run it, and
# not as a Deployment: this repository has no Dockerfile and no
# config/{manager,rbac,default}, absent by decision (ADR-0006). It reads the demo
# KUBECONFIG exported above through ctrl.GetConfigOrDie like any other client, so
# it reconciles this cluster and no other.
./bin/manager >"${MANAGER_LOG}" 2>&1 &
MANAGER_PID=$!

# Readiness is asked of the manager itself rather than slept for. The check also
# asks whether the process is still alive, because the interesting failures — a
# port it cannot bind, a kubeconfig it cannot use — make it exit immediately, and
# polling a dead process for a minute reports the wrong problem.
manager_is_ready() {
  kill -0 "${MANAGER_PID}" 2>/dev/null || fail "the manager exited before it became ready (see ${MANAGER_LOG})"
  curl --silent --fail --max-time 2 'http://127.0.0.1:8081/readyz' >/dev/null
}
wait_until 60 'the manager to report ready' manager_is_ready

step 'applying the demo PaymentStack'
kubectl apply -f config/demo/paymentstack.yaml

# The one assertion this half of the demo makes, and it is not a narrow one:
# deriveStackConditions (internal/controller/paymentstack_objects.go:403-430)
# flips Ready to True only once every ManagedApp, the CloudNativePG Cluster and
# every Topic reports Ready about itself, each read off the API server. So a
# separate wait per child would assert nothing this does not — which is why
# there isn't one. Nothing in this script writes a status subresource; the
# condition below is the operators' claim, not the demo's.
step 'waiting for the PaymentStack to become Ready'
if ! kubectl wait --namespace "${DEMO_NS}" --for=condition=Ready \
  paymentstack/payments --timeout=600s; then
  # The message is the diagnosis: deriveStackConditions puts the first child
  # that is not ready, by kind and name, into it. `kubectl wait` prints only its
  # own timeout, so without this a stuck database and a stuck topic look alike.
  ready_message="$(kubectl get paymentstack payments --namespace "${DEMO_NS}" \
    -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}' 2>/dev/null || true)"
  fail "the PaymentStack never became Ready: ${ready_message:-no Ready condition was ever written; see ${MANAGER_LOG}}"
fi

# Ready is a claim about the stack. The rest of this script is a claim about
# what a human opening Grafana will actually see, which is a different question
# and the one this milestone is measured on: three of the four assertions below
# fail on a cluster whose PaymentStack is perfectly Ready and whose monitoring
# stack has never heard of it.
#
# Every generated value they compare against is *read back* rather than
# recomputed here. The dashboard uid is the clearest case — a `sha256sum |
# cut -c1-24` in this file would be a second implementation of dashboardUID
# (internal/controller/managedapp_objects.go:349) that agrees with a wrong
# controller as happily as with a right one — but the same rule is why the app
# names come off the API server, the rule group names off the PrometheusRule,
# and G3's PromQL out of a panel of the generated dashboard.
#
# The one deliberate exception is P1. upSeriesQuery
# (managedapp_objects.go:396) carries a comment marking its (namespace,
# service) label pair *unverified*: nothing in this repository had ever run a
# real Prometheus to find out whether those labels exist on the series
# prometheus-operator's relabeling produces. So P1 writes the selector out by
# hand, because there the literal query is the specification under test.
step 'port-forwarding Prometheus and Grafana'

# Truncated rather than appended to: a successful run leaves bin/demo/ behind
# (that is the point of this script), so without this the next run's failure
# report would be the previous run's log with today's line at the bottom.
: >"${PORT_FORWARD_LOG}"

# Both port-forwards through one helper, and the address is polled rather than
# slept on: `kubectl port-forward` prints "Forwarding from ..." before the
# listener is necessarily accepting, and everything after this is an HTTP
# request that would fail on the wrong side of that race. The liveness check is
# the manager's (see manager_is_ready above) for the same reason — a
# port-forward against a Service that does not exist exits immediately, and
# polling a dead process for a minute reports the wrong problem.
port_forward_is_up() {
  local pid="$1" address="$2"

  kill -0 "${pid}" 2>/dev/null ||
    fail "the port-forward to ${address} exited before it answered (see ${PORT_FORWARD_LOG})"
  address_is_taken "${address}"
}

port_forward() {
  local service="$1" address="$2" remote_port="$3"

  kubectl port-forward --namespace "${MONITORING_NS}" "${service}" \
    "${address##*:}:${remote_port}" >>"${PORT_FORWARD_LOG}" 2>&1 &
  local pid=$!
  PORT_FORWARD_PIDS+=("${pid}")

  wait_until 60 "the ${service} port-forward on ${address}" \
    port_forward_is_up "${pid}" "${address}"
}

port_forward "${PROMETHEUS_SERVICE}" "${PROMETHEUS_ADDRESS}" 9090
port_forward "${GRAFANA_SERVICE}" "${GRAFANA_ADDRESS}" 80

# The apps are read off the cluster, not derived from the PaymentStack's spec:
# childName (internal/controller/paymentstack_objects.go) is what turns
# `payment-rail-api` into `payments--payment-rail-api`, and a second copy of
# that rule here would assert against itself. The count is checked because a
# loop over an empty list passes every assertion in it.
mapfile -t DEMO_APPS < <(kubectl get managedapp --namespace "${DEMO_NS}" \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
declared_apps="$(kubectl get paymentstack payments --namespace "${DEMO_NS}" \
  -o jsonpath='{.spec.apps[*].name}' | wc -w)"
if [[ "${#DEMO_APPS[@]}" -ne "${declared_apps}" ]]; then
  fail "the PaymentStack declares ${declared_apps} apps but ${#DEMO_APPS[@]} ManagedApps exist"
fi

step 'asserting Prometheus scrapes both apps and loaded their alert rules'

# --get with --data-urlencode rather than a hand-built query string: every
# selector below contains braces, quotes and an `=`, and one of them is a
# PromQL comparison operator.
promql() {
  curl --silent --show-error --fail --max-time 10 --get \
    "${PROMETHEUS_URL}/api/v1/query" --data-urlencode "query=$1"
}

# P1. Waited on rather than read once: Prometheus reloads its configuration on
# its own schedule after the operator notices a new ServiceMonitor, and then
# has to complete a scrape, so a bare read here would be racing prometheus-
# operator exactly as the reads earlier in this script would race bosun.
app_target_is_up() {
  local count
  count="$(promql "up{namespace=\"${DEMO_NS}\", service=\"$1\"} == 1" |
    jq '.data.result | length')"
  [[ "${count}" -ge 1 ]]
}

for app in "${DEMO_APPS[@]}"; do
  wait_until 300 "Prometheus to report up == 1 for ${app} — is serviceMonitorSelectorNilUsesHelmValues still false in config/demo/values-kube-prometheus-stack.yaml, and does the ServiceMonitor's targetPort match the app's containerPort?" \
    app_target_is_up "${app}"
  echo "up{namespace=\"${DEMO_NS}\", service=\"${app}\"} == 1: scraped"
done

# P3. The group names come off the PrometheusRule bosun wrote, so this asks
# what it means to ask — did Prometheus *load* the object that exists — rather
# than whether two copies of the same format string agree.
prometheus_loaded_group() {
  curl --silent --show-error --fail --max-time 10 "${PROMETHEUS_URL}/api/v1/rules" |
    jq --exit-status --arg group "$1" \
      'any(.data.groups[]; .name == $group)' >/dev/null
}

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
    fail "the PrometheusRule ${app} declares no rule groups — desiredPrometheusRule (internal/controller/managedapp_objects.go) writes two, so either the object is not the one bosun generated or the apply was rejected (see ${MANAGER_LOG})"
  fi
  mapfile -t rule_groups <<<"${rule_group_names}"

  for group in "${rule_groups[@]}"; do
    wait_until 300 "Prometheus to load the rule group ${group} — is ruleSelectorNilUsesHelmValues still false in config/demo/values-kube-prometheus-stack.yaml?" \
      prometheus_loaded_group "${group}"
    echo "rule group ${group}: loaded"
  done
done

step 'asserting Grafana serves both generated dashboards'

# Read, never hard-coded: kube-prometheus-stack generates the admin password
# unless it is told one, and a script carrying the chart's historical default
# is a script that passes on the version that stops using it.
grafana_credential() {
  kubectl get secret kps-grafana --namespace "${MONITORING_NS}" \
    -o "jsonpath={.data.$1}" | base64 --decode
}
# Two assignments rather than one, because two command substitutions in a single
# assignment leave only the last one's exit status behind: a failed read of the
# user would be masked by a successful read of the password, and `set -e` would
# never see it. Benign here — both read the same Secret — but the same masking
# class as the vacuous `for group in $(...)` loop the P3 comment below describes.
grafana_user="$(grafana_credential admin-user)"
grafana_password="$(grafana_credential admin-password)"
grafana_auth="${grafana_user}:${grafana_password}"

grafana_api() {
  local path="$1"
  shift

  curl --silent --show-error --fail --max-time 10 --user "${grafana_auth}" \
    "$@" "${GRAFANA_URL}${path}"
}

# The datasource the dashboards resolve against. renderDashboard leaves every
# panel's datasource unset, which means Grafana's default — so asking Grafana
# which datasource is default and querying through that is the same path a
# panel takes, and it fails if the chart ever stops defaulting to Prometheus.
#
# Read once rather than polled, unlike everything else here: the kps install
# above ran `helm --wait`, so Grafana's Deployment was Available two steps ago
# and its datasource is provisioned from the chart's own ConfigMap rather than
# by anything this script is waiting on.
grafana_datasource_uid() {
  grafana_api /api/datasources | jq --exit-status --raw-output \
    'first(.[] | select(.isDefault) | .uid)'
}
datasource_uid="$(grafana_datasource_uid)" ||
  fail 'Grafana reports no default datasource — the generated panels carry no datasource of their own and resolve to it'
echo "Grafana's default datasource: ${datasource_uid}"

# G2, and the reason the uid is read rather than recomputed is at the top of
# this section.
grafana_has_dashboard() {
  grafana_api "/api/dashboards/uid/$1" >/dev/null
}

# G3. The expression is lifted out of a panel of the dashboard bosun generated
# and its template variables resolved from that same dashboard's own
# `templating.list` — which is what Grafana does when it renders the panel. A
# query written out here instead would prove that Prometheus answers *this
# file*, which is not the claim.
dashboard_panel_query() {
  jq --exit-status --raw-output --arg panel "$1" '
    (first(.panels[] | select(.title == $panel) | .targets[0].expr)) as $expr
    | reduce .templating.list[] as $variable
        ($expr; gsub("\\$" + $variable.name + "\\b"; $variable.current.value))
  '
}

for app in "${DEMO_APPS[@]}"; do
  # Selected by the labels desiredDashboardConfigMap writes
  # (managedapp_objects.go: selectorLabels plus the Grafana sidecar's
  # grafana_dashboard: "1"), never by "${app}-dashboard" — a name spelled out
  # here would be a second implementation of dashboardConfigMapName, the same
  # mistake the dashboard uid is read back to avoid. Exactly one match is
  # required, because a selector is a query: zero matches is bosun not having
  # written it, and two is two ConfigMaps claiming to be this app's dashboard,
  # of which this loop would silently read whichever sorted first.
  mapfile -t dashboard_configmaps < <(kubectl get configmap --namespace "${DEMO_NS}" \
    --selector "app.kubernetes.io/name=${app},app.kubernetes.io/managed-by=bosun,grafana_dashboard=1" \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
  if [[ "${#dashboard_configmaps[@]}" -ne 1 ]]; then
    fail "expected exactly one dashboard ConfigMap labelled for ${app} in ${DEMO_NS}, found ${#dashboard_configmaps[@]}: ${dashboard_configmaps[*]:-none}"
  fi

  # One data key, named "<app>.json" — a name with dots and dashes in it, which
  # `.data.*` sidesteps without an escaped jsonpath nobody can read.
  dashboard="$(kubectl get configmap "${dashboard_configmaps[0]}" --namespace "${DEMO_NS}" \
    -o jsonpath='{.data.*}')"
  dashboard_uid="$(jq --exit-status --raw-output .uid <<<"${dashboard}")"

  wait_until 300 "Grafana to import ${app}'s dashboard ${dashboard_uid} — is grafana.sidecar.dashboards.searchNamespace still ALL in config/demo/values-kube-prometheus-stack.yaml?" \
    grafana_has_dashboard "${dashboard_uid}"
  echo "dashboard ${dashboard_uid} (${app}): served by Grafana"

  # Through Grafana's datasource proxy rather than straight at Prometheus: the
  # two ports answer independently, and it is Grafana's connection to its
  # datasource that makes a panel render rather than error.
  panel_query="$(dashboard_panel_query 'Up' <<<"${dashboard}")"
  series="$(grafana_api "/api/datasources/proxy/uid/${datasource_uid}/api/v1/query" \
    --get --data-urlencode "query=${panel_query}" | jq '.data.result | length')"
  if [[ "${series}" -lt 1 ]]; then
    fail "Grafana's datasource proxy returned no series for ${app}'s Up panel (${panel_query}) — Prometheus answers the same query directly, so this is Grafana's datasource, not the scrape"
  fi
  echo "${app}'s Up panel (${panel_query}): ${series} series through Grafana"
done

step 'the PaymentStack is Ready and observable'
kubectl get paymentstack,managedapp --namespace "${DEMO_NS}"
close_step

# The deliverable exists. Every assertion has passed, so nothing below this line
# can make the cluster half-built, and the trap must stop treating a non-zero
# exit as a reason to delete it — see cleanup above.
DEMO_COMPLETE=1

echo
echo "the demo cluster ${CLUSTER} is up and left running; the manager is stopped."
echo "  export KUBECONFIG=${KUBECONFIG}"
echo "  ./bin/manager                            # to keep reconciling the stack"
echo "  kubectl port-forward -n ${MONITORING_NS} ${GRAFANA_SERVICE} ${GRAFANA_ADDRESS##*:}:80"
echo "    then http://${GRAFANA_ADDRESS} as ${grafana_auth%%:*}, password:"
echo "    kubectl get secret kps-grafana -n ${MONITORING_NS} -o jsonpath='{.data.admin-password}' | base64 -d"
echo "  kind delete cluster --name ${CLUSTER}   # when you are done with it"

# The last assertion, and it is about this script rather than about bosun: every
# claim above can be true of a run that took an hour, and PRD F9 promises a
# working observable stack *in under fifteen minutes*. Checked here, below the
# instructions rather than above them, because the cluster this run built is kept
# either way — so the instructions are true on both paths, and a run that blows
# the budget should still be told how to open the Grafana it spent the time
# building. It is still a failed run, by the same `fail` as every other: the exit
# status is what a CI job reads, and the budget is a tripwire for drift, not a
# suggestion.
if ((SECONDS > BUDGET_SECONDS)); then
  fail "the demo took $(clock "${SECONDS}"), over its ${BUDGET_SECONDS}s budget — every assertion passed and the cluster above is up and left running, so this is the drift tripwire rather than a broken demo: what is slow is the setup, so compare the per-step durations above against the header's measured breakdown"
fi
