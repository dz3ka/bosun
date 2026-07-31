#!/usr/bin/env bash
#
# Promote an image tag into one environment overlay.
#
# A promotion in this repo is a one-line edit to a file, reviewed and committed
# like any other change: it rewrites the `newTag` of one entry in
# config/gitops/envs/<env>/kustomization.yaml and nothing else. That is the whole
# mechanism — git holds what each environment runs, and ArgoCD is what moves the
# cluster to match it.
#
# So this script NEVER touches a cluster. No apply, no patch, no kubeconfig. A
# script that pushed the new tag straight at the API server would put the running
# state ahead of the repository, which is the one failure GitOps exists to
# prevent: the next sync would silently roll it back, or worse, not.
#
# What it does do is prove the edit before handing it back: it re-renders the
# overlay through hack/gitops-render.sh, so a tag that breaks the build fails
# here rather than in ArgoCD. That render lives in the other script and is called,
# not copied — one gate, one definition of "renders green".
#
# Usage: hack/promote-image.sh <env> <image-name> <new-tag>
#   e.g. hack/promote-image.sh stage nginx 1.29-alpine
# Run from the repository root, like hack/gitops-render.sh.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  echo 'usage: hack/promote-image.sh <env> <image-name> <new-tag>' >&2
  exit 1
fi

env="$1"
image="$2"
tag="$3"

overlay_dir="config/gitops/envs/${env}"
overlay="${overlay_dir}/kustomization.yaml"

if [[ ! -f "${overlay}" ]]; then
  echo "promote-image: unknown environment '${env}' (no ${overlay})" >&2
  exit 1
fi

# The edit is scoped by structure, not by a bare tag pattern: only the `newTag`
# that follows the requested `- name:` entry is rewritten, so an overlay that
# grows a second image cannot have the wrong one promoted. The leading whitespace
# of the existing line is reused verbatim so the rewrite is a one-line diff and
# not a re-indentation, and the tag is re-quoted because an unquoted 1.29 is a
# YAML float.
#
# An absent image is exit 10 and an entry with no newTag is exit 11, distinguished
# below: "this overlay does not run that image" and "the promotion surface is not
# the shape this script edits" are different mistakes with different fixes. The
# codes start at 10 so they cannot collide with awk's own: awk exits 1 or 2 when
# it fails itself, and an awk crash reported as "image not listed" would be a
# confident diagnosis of the wrong problem.
tmp="$(mktemp "${overlay}.XXXXXX")"
trap 'rm -f "${tmp}"' EXIT
chmod --reference="${overlay}" "${tmp}"

awk_status=0
awk -v img="${image}" -v tag="${tag}" '
  # Every list entry ends the previous one: without this, an entry that carries
  # no newTag would leak the rewrite onto the next image in the list. The entry
  # that matches is the one that opens the rewrite window.
  /^[[:space:]]*-[[:space:]]+name:[[:space:]]/ {
    # The requested name is compared as a string, never spliced into a pattern:
    # an image name is data, and a name holding a regex metacharacter — the dots
    # in a registry-qualified ghcr.io/dz3ka/bosun, say — would otherwise match a
    # neighbouring entry and silently promote the wrong image.
    name = $0
    sub(/^[[:space:]]*-[[:space:]]+name:[[:space:]]+/, "", name)
    sub(/[[:space:]]+$/, "", name)

    pending = (name == img)
    if (pending) found = 1
    print
    next
  }
  pending && /^[[:space:]]*newTag:[[:space:]]*/ {
    match($0, /^[[:space:]]*/)
    printf "%snewTag: \"%s\"\n", substr($0, 1, RLENGTH), tag
    pending = 0
    rewritten = 1
    next
  }
  { print }
  END {
    if (!found)     exit 10
    if (!rewritten) exit 11
  }
' "${overlay}" > "${tmp}" || awk_status=$?

case "${awk_status}" in
  0) ;;
  10)
    echo "promote-image: image '${image}' is not listed in ${overlay}" >&2
    exit 1
    ;;
  11)
    echo "promote-image: image '${image}' in ${overlay} has no newTag line to rewrite" >&2
    exit 1
    ;;
  *)
    echo "promote-image: failed to rewrite ${overlay}" >&2
    exit 1
    ;;
esac

# Move into place only once the rewrite succeeded, so a failure above leaves the
# overlay exactly as it was rather than half-written.
mv "${tmp}" "${overlay}"
trap - EXIT

# The gate, not a copy of it. A non-zero render exits this script non-zero.
# Rendered BEFORE the confirmation line so stdout never reads as success while
# the overlay is broken; the edit is already on disk either way, and a failed
# render is the signal to revert it.
hack/gitops-render.sh "${overlay_dir}"

echo "promote-image: ${overlay} now runs ${image}:${tag}"
