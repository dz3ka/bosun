#!/usr/bin/env bash
#
# Create or update the preview environment for one pull request.
#
# This is the one entrypoint both callers use: a CI job runs it with the identity
# it already knows (repository, PR number, head SHA, the tag it just pushed), and
# a human runs it with the same flags to reproduce exactly what CI did. Two
# invocations would be two behaviours, and the one nobody runs by hand is the one
# that rots.
#
# It is the only thing in this repository that applies straight at a cluster.
# Everything under config/gitops/ is committed and delivered by ArgoCD, and
# hack/promote-image.sh goes out of its way never to apply; a preview is the
# opposite case on purpose — it belongs to a pull request, it outlives nothing,
# and committing one would put a branch's throwaway environment in the history of
# the trunk. What keeps that safe is the TTL on the object itself: the operator
# deletes an expired environment whether or not anyone remembers this script ran.
#
# The name is deliberately not computed here. `kubectl apply -o name` prints the
# name of the object it applied, so the apply this script performs anyway is the
# authority on what the environment is called — a second implementation of the
# naming rule in bash would be a second thing to keep in step with
# internal/preview.
#
# Like the other two scripts here, it never skips: a missing kubectl or go is a
# failure. A pipeline that reports success for a preview it never created is
# worse than one that reports nothing.
#
# Usage: hack/preview-up.sh --repository owner/name --pull-request N --head-sha SHA \
#          --template PATH --namespace NS [--ttl-minutes N] [--image name=tag ...]
# Run from the repository root; `go run ./cmd/preview-manifest` below is relative
# to it, as it is in the other scripts.
set -euo pipefail

# The render below must resolve this module's own dependencies, and a go.work in
# *any* ancestor directory would redirect it: `go run` walks upwards looking for
# one, so a directory nobody here named gets a say in what is built. In CI those
# ancestors hold the calling pull request's checkout, which is untrusted; on a
# developer's machine a stray workspace file is merely surprising. Either way the
# manifest this script pipes into `kubectl apply` — at a cluster — must not depend
# on what happens to sit above the repository, so the workspace is switched off
# here, once, for CI, humans and the end-to-end proof alike.
export GOWORK=off

usage() {
  echo 'usage: hack/preview-up.sh --repository owner/name --pull-request N --head-sha SHA \' >&2
  echo '         --template PATH --namespace NS [--ttl-minutes N] [--image name=tag ...]' >&2
}

# Both tools, before anything can be mistaken for a result: one renders, the other
# applies, and neither absence is a reason to pass.
command -v go >/dev/null || { echo 'preview-up: go not found on PATH' >&2; exit 1; }
command -v kubectl >/dev/null || { echo 'preview-up: kubectl not found on PATH' >&2; exit 1; }

# $1 is the flag, $2 its value if one followed. Every flag below takes one, so a
# flag arriving last is a missing value — and `shift 2` on a single remaining
# argument fails, which under set -e would exit the script with nothing printed.
need_value() {
  [[ $# -ge 2 ]] || { echo "preview-up: ${1} needs a value" >&2; exit 1; }
}

repository=''
pull_request=''
head_sha=''
template=''
namespace=''
ttl_minutes=''
images=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repository)   need_value "$@"; repository="$2";   shift 2 ;;
    --pull-request) need_value "$@"; pull_request="$2"; shift 2 ;;
    --head-sha)     need_value "$@"; head_sha="$2";     shift 2 ;;
    --template)     need_value "$@"; template="$2";     shift 2 ;;
    --namespace)    need_value "$@"; namespace="$2";    shift 2 ;;
    --ttl-minutes)  need_value "$@"; ttl_minutes="$2";  shift 2 ;;
    --image)        need_value "$@"; images+=("$2");    shift 2 ;;
    -h|--help)      usage; exit 0 ;;
    *)
      echo "preview-up: unknown argument '$1'" >&2
      usage
      exit 1
      ;;
  esac
done

# Presence is checked here, not left to the renderer, because of where the render
# happens: inside a pipeline whose right-hand side is kubectl. A missing flag
# would be reported twice — once by the renderer naming a value it rejected, and
# once by kubectl complaining about the empty document it was handed — and the
# second message is the louder and less useful of the two. What each value has to
# *look* like is still the renderer's question and is not asked again here.
missing=()
[[ -n "${repository}" ]]   || missing+=(--repository)
[[ -n "${pull_request}" ]] || missing+=(--pull-request)
[[ -n "${head_sha}" ]]     || missing+=(--head-sha)
[[ -n "${template}" ]]     || missing+=(--template)
[[ -n "${namespace}" ]]    || missing+=(--namespace)

if [[ ${#missing[@]} -gt 0 ]]; then
  echo "preview-up: missing required flag(s): ${missing[*]}" >&2
  usage
  exit 1
fi

render=(go run ./cmd/preview-manifest
  --repository "${repository}"
  --pull-request "${pull_request}"
  --head-sha "${head_sha}"
  --template "${template}"
  --namespace "${namespace}")

# Passed only when asked for, so that "no --ttl-minutes" means the renderer's own
# default rather than an empty string this script invented.
if [[ -n "${ttl_minutes}" ]]; then
  render+=(--ttl-minutes "${ttl_minutes}")
fi

for image in ${images[@]+"${images[@]}"}; do
  render+=(--image "${image}")
done

# The render's stdout is the manifest and nothing else, which is what lets it be
# piped rather than staged in a file. pipefail is what makes the pipe safe: the
# status of a pipeline is otherwise its last command's alone, so a render that
# rejected a flag would be judged by what kubectl made of the empty document it
# was then handed. With pipefail the render's failure is the pipeline's failure
# and set -e stops here, before the read-back below can be reached.
name="$("${render[@]}" | kubectl apply --namespace "${namespace}" -f - -o name)"

# What was applied is read back before it is reported. `kubectl apply` returns as
# soon as the API server has accepted the write, and this asks the server for the
# object again — the same read anyone chasing the preview will make, and the
# statement that there is something at that name to chase.
#
# Deliberately not `kubectl wait --for=condition=Ready`: readiness belongs to the
# operator and, through it, to the database and messaging operators the stack's
# children need. This script starts none of them, so a readiness wait would block
# on things it does not own and time out on a cluster where the preview was
# created perfectly well.
kubectl get --namespace "${namespace}" "${name}" -o name >/dev/null

# The name, alone, on stdout: it is what a caller captures, and `kubectl delete`
# and `kubectl get` both take it in exactly this resource/name form.
echo "${name}"
