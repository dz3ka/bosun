#!/usr/bin/env bash
#
# The cluster the chaos conformance suite (PRD F11) runs against.
#
# This script is deliberately thin: it owns the things a Go test cannot own —
# a cluster, the CRDs installed into it, a race-built binary — and then hands
# over. Everything the suite asserts, including starting and killing the
# manager, lives in internal/chaos, where a failure can name the scenario that
# caused it and quote the manager's log beside it.
#
# The division of labour with hack/preview-e2e.sh, which this script's shape is
# lifted from: that one is bash all the way down because its subject is the
# workflow's own bytes. This one's subject is the operator's behaviour under
# failure, which needs a cluster and then needs Go.
#
# Usage: hack/chaos-e2e.sh
# Run from the repository root (`make chaos-e2e` does). Takes about a minute and
# a half — measured at 1m22s and 1m27s, of which the scenarios themselves are
# under 40s; the rest is a cluster start and a race build.
set -euo pipefail

# Its own cluster, named for this script. Cluster names here are never shared —
# bosun-dev is a developer's, bosun-preview-e2e is the acceptance run's — so an
# interrupted run leaves something a human can recognise and delete.
readonly CLUSTER='bosun-chaos-e2e'

# The race-built manager. internal/chaos/manager_test.go has this path as a
# constant too, relative to its own package directory: the script and the suite
# are one tool with two halves, and a knob with a single consumer is one nobody
# would ever turn (hack/preview-e2e.sh hardcodes its equivalents likewise).
readonly MANAGER_BIN='bin/manager-race'

# The manager's two addresses, consts in cmd/main.go rather than flags
# (ADR-0006). Checked for a stale process below, because a manager left over
# from an earlier run answers the suite's readiness poll while reconciling
# somebody else's cluster (Hotspot 7).
readonly PROBE_ADDR='127.0.0.1:8081'
readonly METRICS_ADDR='127.0.0.1:8080'

# The inotify instances a kind node needs, and the one host limit that turns
# this script into a four-minute mystery when it is short. kubelet, containerd
# and the control plane each open watches, and they all count against
# fs.inotify.max_user_instances for the *host* uid — a rootless podman node runs
# as the invoking user however root it looks inside. Exhaust it and
# `kind create cluster` does not say so: it waits out its own timeout and reports
# "kubelet is not healthy after 4m0s", which reads like a broken image.
#
# 80 comes off the run that hit it: a running bosun-demo control plane held ~73
# instances and this script died twice at 119 of a 128 cap. Same bargain as
# hack/demo.sh's MemAvailable check — a host property no cluster config can fix,
# so it is read up front and failed on with the number.
readonly REQUIRED_INOTIFY_INSTANCES=80

# The five third-party schemas the scenarios write objects against. Applied one
# file at a time and deliberately never through config/crd/kustomization.yaml
# (ADR-0023): that overlay is what `make dev-install` applies, and a developer
# who runs it must not silently acquire eight CRDs bosun does not own.
#
# No operator behind any of them, on purpose: nothing reconciles a Cluster or a
# Topic here, and nothing scrapes a ServiceMonitor. Installing the schemas makes
# the objects creatable, which is all a claim about what bosun writes needs.
readonly VENDORED_CRDS=(
  config/crd/vendor/monitoring.coreos.com_servicemonitors.yaml
  config/crd/vendor/monitoring.coreos.com_prometheusrules.yaml
  config/crd/vendor/opentelemetry.io_opentelemetrycollectors.yaml
  config/crd/vendor/postgresql.cnpg.io_clusters.yaml
  config/crd/vendor/cluster.redpanda.com_topics.yaml
)

usage() {
  echo 'usage: hack/chaos-e2e.sh' >&2
  echo '       creates a kind cluster, builds the manager with the race detector,' >&2
  echo '       runs the chaos conformance suite against it, and deletes the cluster' >&2
}

if [[ $# -gt 0 ]]; then
  case "$1" in
    -h|--help) usage; exit 0 ;;
    *) echo "chaos-e2e: unknown argument '$1'" >&2; usage; exit 1 ;;
  esac
fi

# Every tool before anything can be mistaken for a result: a missing tool is an
# error, never a skip. kind is the one most likely to be missing from a
# non-interactive shell's PATH even when installed, so its message names the fix.
command -v go >/dev/null      || { echo 'chaos-e2e: go not found on PATH' >&2; exit 1; }
command -v kubectl >/dev/null || { echo 'chaos-e2e: kubectl not found on PATH' >&2; exit 1; }
command -v kind >/dev/null    || {
  echo 'chaos-e2e: kind not found on PATH (run `make chaos-e2e`, which adds GOPATH/bin)' >&2
  exit 1
}

step() {
  echo
  echo "== $* =="
}

fail() {
  echo "chaos-e2e: $*" >&2
  exit 1
}

# A scratch kubeconfig, exported before kind runs so the cluster is written into
# it rather than into the developer's, and so the current context on this
# machine is exactly what it was before. The suite reads it through
# controller-runtime's config loader like any client.
WORKDIR="$(mktemp -d)"
export KUBECONFIG="${WORKDIR}/kubeconfig"

# The only teardown path, so it has to work from every state this script can be
# in — before the cluster exists, after a failed scenario, on Ctrl-C. The status
# is captured first and re-raised last: a trap that runs commands of its own
# would otherwise report *their* status and turn a failed run green.
#
# The manager is the suite's child, not this script's, and the suite kills it in
# a t.Cleanup. The pkill is for the one case that bypasses those: a `go test`
# killed outright, whose orphaned child would keep the ports and reconcile into
# the next run. Matching on the binary's path is safe in a way `pgrep go` never
# is (Hotspot 7) — this is a real exec'd binary at a name nothing else uses.
cleanup() {
  local status=$?

  pkill -f "${MANAGER_BIN}" 2>/dev/null || true

  echo
  echo '== deleting the kind cluster =='
  kind delete cluster --name "${CLUSTER}"
  rm -rf "${WORKDIR}"

  exit "${status}"
}
trap cleanup EXIT

# A bare TCP connect and not a request: the metrics endpoint answers an
# unauthenticated GET with 401, which curl --fail calls a failure, so a port
# very much taken would read as a free one. Whether anything answers is not the
# question; whether the manager the suite starts can bind is.
address_is_taken() {
  local address="$1"

  (exec 3<>"/dev/tcp/${address%:*}/${address##*:}") 2>/dev/null
}

for address in "${PROBE_ADDR}" "${METRICS_ADDR}"; do
  if address_is_taken "${address}"; then
    fail "something is already listening on ${address} — a stale manager? (see ss -ltnp)"
  fi
done

# The kernel exposes the cap but not the usage, so the instances in flight are
# counted the only way there is: every fd in /proc that points at an inotify
# anon_inode. That is a floor rather than a total — processes this user cannot
# read are missed — so the gate below is best-effort in the permissive
# direction: an undercount of what is in use overestimates what is free, and the
# check therefore refuses *less* often than a true count would. It catches the
# common case, which is this user's own leftover kind cluster holding ~73
# instances; it cannot promise that a run it let through will not hit the cap.
[[ -r /proc/sys/fs/inotify/max_user_instances ]] ||
  fail 'cannot read /proc/sys/fs/inotify/max_user_instances'
inotify_max="$(< /proc/sys/fs/inotify/max_user_instances)"
# `|| true` because find exits 1 when *any* path was unreadable, which is the
# normal case here — other users' processes — and under `set -o pipefail` that
# status would abort this script with no message at all.
inotify_used="$(find /proc/*/fd -lname 'anon_inode:inotify' 2>/dev/null | wc -l || true)"
echo "inotify instances: ${inotify_used} of ${inotify_max} in use (a kind node needs about ${REQUIRED_INOTIFY_INSTANCES} free)"
if ((inotify_max - inotify_used < REQUIRED_INOTIFY_INSTANCES)); then
  fail "only $((inotify_max - inotify_used)) inotify instances free of ${inotify_max} — kind's control plane would fail its health check without saying why. Free some (a leftover kind cluster holds ~73: kind get clusters) or raise the cap: sudo sysctl -w fs.inotify.max_user_instances=512, persisted in /etc/sysctl.d/"
fi

step "creating the kind cluster ${CLUSTER}"
# --wait turns a control plane that never comes up into a failure here rather
# than into a confusing timeout three steps later.
kind create cluster --name "${CLUSTER}" --wait 120s

step 'installing the CRDs'
kubectl apply -k config/crd
for crd in "${VENDORED_CRDS[@]}"; do
  # --server-side, unlike hack/preview-e2e.sh's plain apply, and not a matter of
  # taste: client-side apply stores the whole document in a
  # last-applied-configuration annotation, and CloudNativePG's Cluster schema
  # (465 KB) is over the API server's 262144-byte annotation limit — the apply is
  # rejected outright, not truncated. Server-side apply stores no such annotation.
  kubectl apply --server-side -f "${crd}"
done

step 'building the manager with the race detector'
# -race is the whole point of building rather than reusing bin/manager, and
# building rather than `go run` is what lets the suite kill the process it
# started: `go run` hands back a wrapper whose compiled child outlives it.
go build -race -o "${MANAGER_BIN}" ./cmd

step 'running the chaos conformance suite'
# halt_on_error=1 aborts the manager on the first data race, which is what makes
# a race attributable to the scenario that caused it; the suite sets it on the
# process it starts as well, so a hand-run `go test -tags chaos` behaves the same.
# -timeout is generous because the scenarios wait out real convergence, and it
# exists so a wedged run fails with a stack dump instead of hanging a CI job.
GORACE=halt_on_error=1 go test -tags chaos -timeout 20m ./internal/chaos/...

step 'the chaos conformance suite passed'
