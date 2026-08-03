#!/usr/bin/env bash
#
# The live proof for preview environments: a real cluster, a real API server, a
# real clock.
#
# Everything the preview environment controller does was until now proven in
# envtest alone, and envtest cannot prove the two things this script exists for.
# It starts no controller-manager, so a child's status is whatever a test wrote
# into it; and its cases drive Reconcile by hand with an injected clock, so a TTL
# "expiring" there is a function call, not a minute passing. The two claims that
# matter most about this feature — that an environment deletes *itself* when its
# deadline arrives, and that it never writes over a stack it did not create
# (ADR-0037) — therefore had no evidence outside the test process. This script is
# that evidence.
#
# The manager runs out-of-cluster, against the kubeconfig of the cluster created
# below (ADR-0006/ADR-0030): there is no operator image to build and none to
# push, and the process under test is the same binary `make build` produces.
#
# Two things about the cluster it leaves alone. It creates its own, named
# separately from `make dev-up`'s, so a developer's dev cluster is neither reused
# nor deleted; and it points KUBECONFIG at a scratch file, so the current context
# on the machine is exactly what it was before. What it does not leave alone is
# its own cluster: the EXIT trap deletes it whether the assertions passed, failed
# or the run was interrupted.
#
# Expected on this cluster, and not a failure: the preview's stack never becomes
# Ready. Only bosun's three CRDs are installed (ADR-0023), so the stack's
# CloudNativePG Cluster and Redpanda Topics have nowhere to go and the stack
# reports ReconcileFailed. That is Hotspot 8, it is what a bare cluster is
# *supposed* to do, and the assertions below are written against it: the
# environment sits Progressing=True / Ready=False until the TTL collects it. A
# readiness wait here would be a wait on operators this repository does not
# install.
#
# The bareness is load-bearing rather than incidental, which is why scenarios (a)
# and (b) run before anything else is installed. Every ManagedApp the stack
# creates is applied *and* torn down on a cluster that serves no ServiceMonitor,
# PrometheusRule or OpenTelemetryCollector kind, so the reconciler's missing-CRD
# tolerance costs this script nothing to exercise. The teardown half it proves
# outright: a DELETE of a kind the cluster does not serve, treated as an error
# rather than as NotFound, leaves every app wedged in Terminating, and scenario
# (a)'s wait for the environment to delete itself then times out. The apply half
# is exercised but not asserted here — nothing below reads a ManagedApp's own
# Ready condition — which is why it is an envtest case and not this script's.
# Scenario (c) then installs those three CRDs — by file, still never through the
# kustomize overlay — and proves the positive half on a cluster that serves them.
#
# Usage: hack/preview-e2e.sh
# Run from the repository root; the paths below are relative to it, as they are
# in the Makefile target that wraps this script. Takes a few minutes, most of it
# the cluster start and the minutes the TTL has to actually spend elapsing.
set -euo pipefail

# Its own cluster and its own namespace, both named for this script: a run that
# is killed between `kind create` and the trap leaves something a human can
# recognise and delete without wondering whether it was their dev cluster.
readonly CLUSTER='bosun-preview-e2e'
readonly NAMESPACE='bosun-preview-e2e'

# The template is the checked-in stack sample, which is what the reusable
# workflow points its callers at. Rendering the preview from the same document a
# human would use is the point: a fixture invented here would prove the pipeline
# works on a fixture.
readonly TEMPLATE='config/samples/platform_v1alpha1_paymentstack.yaml'

# The manager's two addresses. Both are consts in cmd/main.go, not flags
# (ADR-0006), so these are copies of values that cannot be passed in — and the
# pre-flight check below is what keeps a *stale* manager holding either port from
# being mistaken for the one this script starts (Hotspot 7). The metrics port is
# checked as well as the probe port because the manager binds both, and a stale
# process holding only the metrics one still stops this script's manager coming
# up at all.
readonly PROBE_ADDR='127.0.0.1:8081'
readonly METRICS_ADDR='127.0.0.1:8080'

usage() {
  echo 'usage: hack/preview-e2e.sh' >&2
  echo '       creates a kind cluster, runs the manager out-of-cluster against it,' >&2
  echo '       proves TTL expiry, adoption refusal and the observability objects,' >&2
  echo '       and deletes the cluster' >&2
}

if [[ $# -gt 0 ]]; then
  case "$1" in
    -h|--help) usage; exit 0 ;;
    *) echo "preview-e2e: unknown argument '$1'" >&2; usage; exit 1 ;;
  esac
fi

# Every tool, before anything can be mistaken for a result, and in the same
# fail-closed spirit as the other two scripts here: a missing tool is an error,
# never a skip. kind is the one most likely to be absent from a non-interactive
# shell's PATH even when it is installed, so its message names the fix.
command -v go >/dev/null      || { echo 'preview-e2e: go not found on PATH' >&2; exit 1; }
command -v kubectl >/dev/null || { echo 'preview-e2e: kubectl not found on PATH' >&2; exit 1; }
command -v curl >/dev/null    || { echo 'preview-e2e: curl not found on PATH' >&2; exit 1; }
command -v kind >/dev/null    || {
  echo 'preview-e2e: kind not found on PATH (run `make preview-e2e`, which adds GOPATH/bin)' >&2
  exit 1
}

step() {
  echo
  echo "== $* =="
}

fail() {
  echo "preview-e2e: $*" >&2
  exit 1
}

# got, want — the same order every failure message in this repository's tests
# uses, so a failure here reads like a failure there.
assert_equals() {
  local what="$1" got="$2" want="$3"

  [[ "${got}" == "${want}" ]] || fail "${what}: got '${got}', want '${want}'"
}

# Poll a predicate until it holds. Everything asserted below is the result of a
# reconcile that has not necessarily happened yet — the API server accepted a
# write and returned, and the controller's pass is a watch event away — so a bare
# read would be racing the operator rather than testing it. The deadline is what
# turns "never happens" into a failure instead of a hang.
wait_until() {
  local timeout="$1" what="$2"
  shift 2

  local deadline=$((SECONDS + timeout))
  until "$@"; do
    if ((SECONDS >= deadline)); then
      fail "timed out after ${timeout}s waiting for ${what}"
    fi
    sleep 2
  done
}

# The two conditions, read one at a time. jsonpath's filter is what selects a
# condition by type: .status.conditions is a list, and its order is nobody's
# contract. An absent condition reads as the empty string, which no assertion
# below accepts.
ready_status() {
  kubectl get --namespace "${NAMESPACE}" "$1" \
    -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}'
}

progressing_status() {
  kubectl get --namespace "${NAMESPACE}" "$1" \
    -o 'jsonpath={.status.conditions[?(@.type=="Progressing")].status}'
}

condition_is() {
  local object="$1" condition="$2" want="$3"

  [[ "$("${condition}_status" "${object}")" == "${want}" ]]
}

# Events are asked for by reason *and* by the object they are about. A reason
# alone would let another object's event answer for this one — on this cluster
# the stack emits ReconcileFailed of its own, for the missing third-party CRDs,
# which is exactly the event scenario (b) must not be able to pass on.
event_exists() {
  local kind="$1" name="$2" reason="$3" found

  found="$(kubectl get events --namespace "${NAMESPACE}" \
    --field-selector "reason=${reason},involvedObject.kind=${kind},involvedObject.name=${name}" \
    -o 'jsonpath={.items[*].reason}')"

  [[ -n "${found}" ]]
}

object_is_gone() {
  ! kubectl get --namespace "${NAMESPACE}" "$1" >/dev/null 2>&1
}

# A scratch kubeconfig, exported before kind runs so the cluster is written into
# it rather than into the developer's. Everything below inherits it, the manager
# included: it reads KUBECONFIG through ctrl.GetConfigOrDie like any client.
WORKDIR="$(mktemp -d)"
export KUBECONFIG="${WORKDIR}/kubeconfig"
MANAGER_PID=''
MANAGER_LOG="${WORKDIR}/manager.log"

# The trap is the only teardown path, so it has to work from every state this
# script can be in — before the cluster exists, with a manager running, after a
# failed assertion, on Ctrl-C. Each step is therefore written to be harmless when
# the thing it removes was never created.
#
# The status is captured first and re-raised last: an EXIT trap that runs a
# command of its own would otherwise report *that* command's status, turning a
# failed assertion into a green run. A cleanup step that fails still fails the
# script, which is deliberate — a cluster this script could not delete is not a
# detail to swallow.
cleanup() {
  local status=$?

  if [[ -n "${MANAGER_PID}" ]] && kill -0 "${MANAGER_PID}" 2>/dev/null; then
    kill "${MANAGER_PID}" 2>/dev/null || true
    wait "${MANAGER_PID}" 2>/dev/null || true
  fi

  # The manager's log is the first thing anyone debugging a failure wants, and
  # on a CI runner the scratch directory it lives in does not outlive the job.
  if [[ "${status}" -ne 0 && -s "${MANAGER_LOG}" ]]; then
    echo
    echo '== manager log (last 40 lines) =='
    tail -n 40 "${MANAGER_LOG}"
  fi

  echo
  echo '== deleting the kind cluster =='
  kind delete cluster --name "${CLUSTER}"
  rm -rf "${WORKDIR}"

  exit "${status}"
}
trap cleanup EXIT

# A manager already holding the probe port would answer the readiness poll below
# while reconciling somebody else's cluster, and this script would then assert
# against an operator that is not the one it started. `go run` makes that easy to
# do by accident, because killing it leaves the compiled child behind (Hotspot
# 7), so the check is for the ports rather than for a process name.
#
# A bare TCP connect, deliberately, and not a request: the metrics endpoint
# answers an unauthenticated GET with 401, which `curl --fail` reports as a
# failure — a port very much taken would read as a free one. Whether anything
# *answers* is not the question here; whether the manager below can bind is.
address_is_taken() {
  local address="$1"

  (exec 3<>"/dev/tcp/${address%:*}/${address##*:}") 2>/dev/null
}

for address in "${PROBE_ADDR}" "${METRICS_ADDR}"; do
  if address_is_taken "${address}"; then
    fail "something is already listening on ${address} — a stale manager? (see ss -ltnp)"
  fi
done

step "creating the kind cluster ${CLUSTER}"
# --wait turns a control plane that never comes up into a failure here rather
# than into a confusing timeout three steps later.
kind create cluster --name "${CLUSTER}" --wait 120s

step 'installing the CRDs'
# bosun's three, and deliberately not the vendored third-party ones (ADR-0023) —
# the same apply `make dev-install` performs. Three of them stay uninstalled on
# purpose until scenario (c): the ServiceMonitor, PrometheusRule and
# OpenTelemetryCollector CRDs go in later, by file, so scenarios (a) and (b)
# below run on a cluster that has never heard of them.
kubectl apply -k config/crd

kubectl create namespace "${NAMESPACE}"

step 'building the manager'
# go build, never `go run`: the trap has to be able to kill this process, and
# `go run` would hand back the PID of a wrapper whose compiled child survives it.
go build -o bin/manager ./cmd

step 'starting the manager out-of-cluster'
./bin/manager >"${MANAGER_LOG}" 2>&1 &
MANAGER_PID=$!

# Readiness is asked of the manager itself, not slept for. The check also asks
# whether the process is still alive, because the interesting failure — a bind
# error, a kubeconfig it cannot use — makes it exit immediately, and polling a
# dead process for two minutes reports the wrong problem.
manager_is_ready() {
  kill -0 "${MANAGER_PID}" 2>/dev/null || fail 'the manager exited before it became ready'
  curl --silent --fail --max-time 2 "http://${PROBE_ADDR}/readyz" >/dev/null
}
wait_until 60 'the manager to report ready' manager_is_ready

# --------------------------------------------------------------------------
# Scenario (a): the TTL expires and the environment deletes itself.
# --------------------------------------------------------------------------

step 'scenario (a): a short-lived preview expires and collects itself'

# The apply below is the reusable workflow's, copied out of
# .github/workflows/preview-environment.yml unchanged, down to the array
# expansion that keeps `set -u` quiet on an empty image list. That is the whole
# point of driving it this way: CI and this proof run the same bytes of
# hack/preview-up.sh, with the same flags, so a change that breaks the workflow
# breaks this script too. GITHUB_WORKSPACE is the caller's checkout in CI and
# this repository here, which is where TEMPLATE_PATH is relative to.
export GITHUB_WORKSPACE="${PWD}"
REPOSITORY='dz3ka/preview-e2e'
PULL_REQUEST=1
HEAD_SHA='0123456789abcdef0123456789abcdef01234567'
TEMPLATE_PATH="${TEMPLATE}"
# Three minutes, not one. The assertions before the expiry wait carry two
# `wait_until 60` budgets of their own, and a one-minute TTL can elapse inside
# them on a cold runner: the environment would then be collected before the Ready
# assertion read it, failing with `got '', want 'False'` — a message about the
# wrong thing entirely. The TTL has to outlast the setup that precedes it.
TTL_MINUTES=3
# One override, so the render's most CI-specific step — pinning the stack's
# images to what the pull request just built — is exercised rather than assumed.
image_flags=(--image nginx=1.29-alpine)

name="$(./hack/preview-up.sh \
  --repository "${REPOSITORY}" \
  --pull-request "${PULL_REQUEST}" \
  --head-sha "${HEAD_SHA}" \
  --template "${GITHUB_WORKSPACE}/${TEMPLATE_PATH}" \
  --namespace "${NAMESPACE}" \
  --ttl-minutes "${TTL_MINUTES}" \
  ${image_flags[@]+"${image_flags[@]}"})"

# The workflow's own line for turning kubectl's resource/name into the bare name.
environment="${name##*/}"
echo "created ${name}"

# The child's name is the ADR-0037 rule, recomputed here rather than read off the
# environment: the assertion is that the operator derived *this* name, and a name
# read back from what it created could only ever agree with itself.
stack="paymentstack/${environment}--stack"

child_exists() {
  kubectl get --namespace "${NAMESPACE}" "$1" >/dev/null 2>&1
}
wait_until 60 "${stack} to be created" child_exists "${stack}"

# The whole owner reference list, one line per entry, compared against the single
# line it must be. Checking the controller entry alone would pass on a stack that
# also carried somebody else's reference; this fails on a second entry too.
owners="$(kubectl get --namespace "${NAMESPACE}" "${stack}" \
  -o 'jsonpath={range .metadata.ownerReferences[*]}{.kind}/{.name}/{.controller}{"\n"}{end}')"
assert_equals "the owner references of ${stack}" \
  "${owners}" "PreviewEnvironment/${environment}/true"

# Ready=False is as much the claim as Progressing=True: on this cluster the
# stack cannot converge, and an environment reporting Ready anyway would mean
# readiness was being derived from the child's existence rather than from what
# the child says about itself (ADR-0008).
wait_until 60 "previewenvironment/${environment} to report Progressing=True" \
  condition_is "previewenvironment/${environment}" progressing 'True'
assert_equals "the Ready condition of previewenvironment/${environment}" \
  "$(ready_status "previewenvironment/${environment}")" 'False'

# Nothing deletes the environment here. The TTL is three minutes, and the wait is
# what proves the operator collected it on its own — this is the assertion
# envtest cannot make, since its clock is a field a test writes to. The deadline
# is comfortably longer than the TTL rather than equal to it: a wait that expires
# at the same moment as the environment would be a coin toss on a loaded runner.
step 'waiting for the TTL to expire (up to 300s, nothing deletes the environment but the operator)'
kubectl wait --namespace "${NAMESPACE}" --for=delete \
  "previewenvironment/${environment}" --timeout=300s

# The environment is gone; its stack has to be gone with it. The finalizer is
# what makes this a real assertion rather than a coincidence of timing: the
# environment's own deletion could not complete until its child's had.
object_is_gone "${stack}" || fail "${stack} outlived the environment that owned it"

wait_until 60 "an Expired event for previewenvironment/${environment}" \
  event_exists PreviewEnvironment "${environment}" Expired

echo 'scenario (a): the environment expired, deleted itself and took its stack with it'

# --------------------------------------------------------------------------
# Scenario (b): a stack the environment did not create is never adopted.
# --------------------------------------------------------------------------

step 'scenario (b): a foreign stack at the derived name is refused, not adopted'

# The foreign stack has to exist *before* the environment does, so its name is
# needed before the apply that would otherwise report it. It is rendered by the
# same command the apply uses and read back with a client-side dry run — the
# naming rule stays in internal/preview, where hack/preview-up.sh deliberately
# left it, instead of being reimplemented in bash.
PULL_REQUEST=2
manifest="${WORKDIR}/preview-b.yaml"
go run ./cmd/preview-manifest \
  --repository "${REPOSITORY}" \
  --pull-request "${PULL_REQUEST}" \
  --head-sha "${HEAD_SHA}" \
  --template "${GITHUB_WORKSPACE}/${TEMPLATE_PATH}" \
  --namespace "${NAMESPACE}" \
  --ttl-minutes 10 >"${manifest}"

rendered="$(kubectl create --dry-run=client -o name -f "${manifest}")"
environment="${rendered##*/}"
stack="paymentstack/${environment}--stack"

# Somebody else's stack: applied by a different manager, carrying no owner
# reference at all, and shaped unlike anything the template renders so that an
# adoption would be unmistakable in the diff below.
kubectl apply --namespace "${NAMESPACE}" -f - <<YAML
apiVersion: platform.bosun.dev/v1alpha1
kind: PaymentStack
metadata:
  name: ${environment}--stack
spec:
  apps:
    - name: foreign
      image: nginx:1.25-alpine
  database:
    instances: 1
    storageSize: 1Gi
  messaging:
    clusterRef: foreign
    topics:
      - name: foreign.topic
YAML

# Captured before the environment exists, and compared after it has had its say.
# The spec is what an apply under ForceOwnership would rewrite; the owner
# references are what it would stamp bosun's controller reference into, which is
# what would make the next teardown collect a stranger's object.
spec_before="$(kubectl get --namespace "${NAMESPACE}" "${stack}" -o 'jsonpath={.spec}')"
owners_before="$(kubectl get --namespace "${NAMESPACE}" "${stack}" -o 'jsonpath={.metadata.ownerReferences}')"
[[ -n "${spec_before}" ]] || fail "read no spec back from the foreign ${stack}"
assert_equals "the owner references of the foreign ${stack}" "${owners_before}" ''

kubectl apply --namespace "${NAMESPACE}" -f "${manifest}" -o name

# The refusal surfaces as ADR-0037 says it does and no more: a plain error
# through the ensureErr funnel, which is a Warning event and a Ready=False, with
# no reason and no condition invented for it.
wait_until 60 "previewenvironment/${environment} to report Ready=False" \
  condition_is "previewenvironment/${environment}" ready 'False'
wait_until 60 "a ReconcileFailed event for previewenvironment/${environment}" \
  event_exists PreviewEnvironment "${environment}" ReconcileFailed

# The assertion the guard exists for. Both reads are given a few passes' worth of
# time first: an adoption would be one apply, and asserting immediately would
# risk passing on an operator that simply had not got there yet.
sleep 10
spec_after="$(kubectl get --namespace "${NAMESPACE}" "${stack}" -o 'jsonpath={.spec}')"
owners_after="$(kubectl get --namespace "${NAMESPACE}" "${stack}" -o 'jsonpath={.metadata.ownerReferences}')"
assert_equals "the spec of the foreign ${stack}" "${spec_after}" "${spec_before}"
assert_equals "the owner references of the foreign ${stack}" "${owners_after}" "${owners_before}"

echo 'scenario (b): the foreign stack was left untouched and the environment reported the failure'

# --------------------------------------------------------------------------
# Scenario (c): a ManagedApp's four observability objects are created, owned by
# the CR, and collected with it.
# --------------------------------------------------------------------------

step 'installing the three vendored observability CRDs'
# One `apply -f` per file, and deliberately never through config/crd/kustomization.yaml
# (ADR-0023): that overlay is what `make dev-install` applies, and a developer who
# runs it must not silently acquire three third-party CRDs bosun does not own.
# Installed only here, after the two scenarios above have already spent a whole
# run proving the operator converges without them.
kubectl apply -f config/crd/vendor/monitoring.coreos.com_servicemonitors.yaml
kubectl apply -f config/crd/vendor/monitoring.coreos.com_prometheusrules.yaml
kubectl apply -f config/crd/vendor/opentelemetry.io_opentelemetrycollectors.yaml

step 'scenario (c): a ManagedApp owns four observability objects and takes them with it'

# A ManagedApp applied directly rather than through a stack or a preview: these
# objects are the ManagedApp controller's, and routing the create through two
# more reconcilers would only put distance between the assertion and its subject.
readonly APP='observed'
kubectl apply --namespace "${NAMESPACE}" -f - <<YAML
apiVersion: platform.bosun.dev/v1alpha1
kind: ManagedApp
metadata:
  name: ${APP}
spec:
  image: nginx:1.29-alpine
  port: 80
YAML

# The UID, read once from the CR the apply just created. It is what the owner
# references are compared against below, because it is what the garbage collector
# resolves an owner by: a reference carrying the right name and a stale UID —
# a CR deleted and recreated at the same name — points at nothing.
app_uid="$(kubectl get --namespace "${NAMESPACE}" "managedapp/${APP}" -o 'jsonpath={.metadata.uid}')"
[[ -n "${app_uid}" ]] || fail "read no UID back from managedapp/${APP}"

# The three CRD-backed objects take the CR's own name; the dashboard ConfigMap is
# the one owned object whose name is derived, since a ConfigMap at the app's own
# name is the likeliest collision in a namespace.
observability_objects=(
  "servicemonitor/${APP}"
  "prometheusrule/${APP}"
  "opentelemetrycollector/${APP}"
  "configmap/${APP}-dashboard"
)

for object in "${observability_objects[@]}"; do
  wait_until 60 "${object} to be created" child_exists "${object}"

  # The whole owner reference list against the single line it must be, exactly as
  # scenario (a) reads the stack's, with the UID in it. A second entry fails too.
  owners="$(kubectl get --namespace "${NAMESPACE}" "${object}" \
    -o 'jsonpath={range .metadata.ownerReferences[*]}{.kind}/{.name}/{.uid}/{.controller}{"\n"}{end}')"
  assert_equals "the owner references of ${object}" \
    "${owners}" "ManagedApp/${APP}/${app_uid}/true"
done

# What is *not* asserted is as deliberate as what is. No Prometheus, no Grafana
# and no OpenTelemetry Operator is installed on this cluster, so nothing scrapes
# the ServiceMonitor, evaluates the PrometheusRule or injects the collector. The
# claim under test is that the four objects are created, owned and collected —
# never that telemetry flowed.
step 'scenario (c): deleting the ManagedApp, whose finalizer holds the delete open until all four are gone'
# --wait=false so the wait below is the assertion rather than kubectl's own: the
# finalizer keeps the CR in Terminating until bosun has deleted every owned
# object itself, so the CR outliving its objects is the property being read here.
kubectl delete --namespace "${NAMESPACE}" "managedapp/${APP}" --wait=false

kubectl wait --namespace "${NAMESPACE}" --for=delete \
  "managedapp/${APP}" "${observability_objects[@]}" --timeout=120s

echo 'scenario (c): all four observability objects were created, owned by the CR, and collected with it'

step 'all three scenarios passed'
