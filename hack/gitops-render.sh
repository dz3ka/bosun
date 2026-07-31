#!/usr/bin/env bash
#
# The render gate for config/gitops/. Nothing in that tree is compiled, vetted or
# unit-tested, so a typo in an overlay is invisible until ArgoCD tries to sync it
# — at which point the failure surfaces in a cluster instead of in a pull request.
# This renders every kustomize root exactly the way ArgoCD will and fails the
# build if any of them does not produce manifests.
#
# It renders with `kubectl kustomize`, not a standalone kustomize binary: kubectl
# embeds kustomize and this repo already requires kubectl (see the Makefile's
# dev-* targets), so the gate adds no new tool to install.
#
# Two things this deliberately does NOT do. It never talks to a cluster — the
# whole point is that a render is checkable with no kubeconfig at all. And it
# never skips: a missing kubectl is a failure, not a silently green "unable to
# check", because a gate that passes when it did not run is worse than no gate.
#
# Usage: hack/gitops-render.sh [dir]
#   no argument: render every kustomize root found under config/gitops
#   one argument: render that root only
# Run from the repository root; the paths below are relative to it, as they are
# in the Makefile target that wraps this script.
set -euo pipefail

# First, before anything can be mistaken for a result: without kubectl there is
# no render, and this must be an error rather than a pass.
command -v kubectl >/dev/null || { echo 'gitops-render: kubectl not found on PATH' >&2; exit 1; }

# Render one root and count the documents it produced.
#
# The document count is the actual check. `kubectl kustomize` exits 0 for a
# kustomization that lists no resources at all — an overlay whose `resources:`
# was emptied or misspelled renders zero bytes and reports success — so exit
# status alone would let a deployment that delivers nothing pass the gate.
render_root() {
  local root="$1"
  local rendered docs

  if ! rendered="$(kubectl kustomize "$root" 2>&1)"; then
    echo "gitops-render: render failed for ${root}" >&2
    echo "${rendered}" >&2
    exit 1
  fi

  # grep -c exits 1 on no match, which set -e would take as a script failure;
  # the count is what is being asked for here, so let the zero through.
  docs="$(printf '%s\n' "${rendered}" | grep -c '^kind:' || true)"
  if [[ "${docs}" -eq 0 ]]; then
    echo "gitops-render: ${root} rendered no documents (kustomization lists no resources?)" >&2
    exit 1
  fi

  echo "ok ${root} (${docs} docs)"
}

if [[ $# -gt 0 ]]; then
  render_root "$1"
  exit 0
fi

# Discovery rather than a hard-coded list: a new overlay under config/gitops is
# covered by the gate the moment it exists, without anyone remembering to edit
# this script. Sorted so the output order is stable across machines.
roots=()
while IFS= read -r root; do
  roots+=("${root}")
done < <(find config/gitops -name kustomization.yaml -printf '%h\n' | sort)

# Finding nothing means the tree moved out from under this script (renamed,
# deleted, or invoked from the wrong directory). Reporting success for zero
# roots would be the same silent pass the kubectl guard above refuses.
if [[ ${#roots[@]} -eq 0 ]]; then
  echo 'gitops-render: no kustomization.yaml found under config/gitops' >&2
  exit 1
fi

for root in "${roots[@]}"; do
  render_root "${root}"
done
