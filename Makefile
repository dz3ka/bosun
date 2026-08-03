# Bosun developer Makefile. Build and codegen need only the Go toolchain (tools
# come from go.mod tool directives); the dev-* targets need kind and kubectl.

# LOCALBIN must be absolute: setup-envtest prints an asset path relative to
# --bin-dir, and `go test` runs with cwd set to each package's directory.
LOCALBIN := $(CURDIR)/bin

# Bump alongside k8s.io/api so tests run against the API server they compile for.
ENVTEST_K8S_VERSION ?= 1.36.2
KIND_CLUSTER        ?= bosun-dev

# kind on this host talks to podman; the default belongs to the recipe, not to
# something a developer has to remember to export. `?=` so a docker-only host can
# still override it from the environment.
KIND_EXPERIMENTAL_PROVIDER ?= podman
export KIND_EXPERIMENTAL_PROVIDER

# `go install` puts kind in GOPATH/bin and kubectl commonly lands in ~/.local/bin,
# but neither is on the PATH a non-interactive shell inherits — so dev-* fails with
# "kind: command not found" for anything that isn't a login shell (make invoked from
# an editor, CI, a coding agent). Append rather than prepend: a binary a developer
# deliberately put earlier on PATH still wins. `:=` so the reference to $(PATH) is
# expanded once here instead of recursing.
export PATH := $(PATH):$(shell go env GOPATH)/bin:$(HOME)/.local/bin

.PHONY: all build generate manifests test vet lint tidy gitops-render preview-e2e chaos-e2e demo demo-down dev-up dev-install dev-run dev-down clean

all: build

## build: compile the manager binary into ./bin
build:
	go build -o $(LOCALBIN)/manager ./cmd

## generate: regenerate DeepCopy methods for the API types
## (deliberately not a prerequisite of build/test: generation is explicit, and drift is a CI failure)
generate:
	go tool controller-gen object paths="./api/..."

## manifests: regenerate the CRD YAML from the API types
manifests:
	go tool controller-gen crd paths="./api/..." output:crd:artifacts:config=config/crd/bases

## test: run the full test suite with the race detector against envtest assets
## The assets land in a shell variable first: inlining the substitution into the
## environment prefix discards its exit status, so a failed fetch would leave
## KUBEBUILDER_ASSETS empty, silently skip every API-server case and still exit 0.
## -count=1 for the same reason — a cached PASS is the other way this target can
## report success without having started a control plane.
test:
	ASSETS=$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path) && \
		KUBEBUILDER_ASSETS=$$ASSETS go test -race -count=1 ./...

## vet: run go vet across all packages
vet:
	go vet ./...

## lint: run golangci-lint (see .golangci.yml)
lint:
	go tool golangci-lint run

## tidy: sync go.mod/go.sum
tidy:
	go mod tidy

## gitops-render: render every kustomize root under config/gitops (needs kubectl, not a cluster)
## The only check config/gitops gets: nothing there is compiled or tested, so an
## overlay is otherwise first validated when ArgoCD tries to sync it.
gitops-render:
	hack/gitops-render.sh

## preview-e2e: prove TTL expiry and the adoption refusal on a real cluster (needs kind, kubectl, a container engine)
## Minutes, not seconds: it creates and deletes a kind cluster of its own — never
## the dev-* one — and a TTL that expires for real has to be waited out. This is
## the only check in this Makefile that starts a cluster, which is why it is not
## part of `test`: envtest's control plane runs no controller-manager and has no
## clock but the one a test writes, so neither claim can be made there.
preview-e2e:
	hack/preview-e2e.sh

## chaos-e2e: drive the operator through failures on a real cluster, manager under the race detector (needs kind, kubectl, a container engine)
## Around a minute and a half (measured: 1m22s and 1m27s), and a second cluster
## of its own: it kills and restarts the
## manager mid-flight, so what it proves is convergence *after* a failure —
## which needs a kubelet running real pods and a kube-controller-manager moving
## real replicas, neither of which envtest has. The suite is behind a `chaos`
## build tag, so `make test` above cannot see it and it cannot silently skip.
chaos-e2e:
	hack/chaos-e2e.sh

## demo: stand up a fresh kind cluster, three operators and a live observable PaymentStack (needs kind, kubectl, helm, curl, jq, a container engine)
## About four minutes (measured: 4m9s from no cluster) and a third cluster of its
## own, `bosun-demo`. Unlike the two acceptance runs above, this one is not here
## to prove something and vanish: on success it leaves the cluster up, because
## the cluster — Prometheus scraping the stack, Grafana serving its generated
## dashboards — is the deliverable. `make demo-down` is how it goes away. The
## flags all live in the script (which takes none), so this stays a
## zero-argument verb like everything else here.
demo:
	hack/demo.sh

## demo-down: delete the demo cluster and its durable kubeconfig
## The name is written out rather than taken from a variable, unlike
## $(KIND_CLUSTER) above: hack/demo.sh hard-codes the same string, and a cluster
## name a developer could override here would only ever delete a cluster the
## script had not created. bosun-demo belongs to the script; bosun-dev belongs to
## whoever is developing.
demo-down:
	kind delete cluster --name bosun-demo && rm -rf $(LOCALBIN)/demo

## dev-up: create the local kind cluster (--wait turns a hung start into a failure)
dev-up:
	kind create cluster --name $(KIND_CLUSTER) --wait 120s

## dev-install: apply the CRDs to the cluster in the current kubectl context
dev-install:
	kubectl apply -k config/crd

## dev-run: run the manager out-of-cluster against the current kubectl context
dev-run:
	go run ./cmd

## dev-down: delete the local kind cluster
dev-down:
	kind delete cluster --name $(KIND_CLUSTER)

## clean: remove build output and downloaded envtest assets
clean:
	rm -rf $(LOCALBIN)
