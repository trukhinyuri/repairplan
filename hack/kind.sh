#!/usr/bin/env bash
# Runs hack/e2e.sh in a new kind cluster, with an image built from this source.
# It needs kind, kubectl and Docker or rootless Podman
# (KIND_EXPERIMENTAL_PROVIDER=podman).
#   hack/kind.sh kindest/node:v1.37.0@sha256:...
set -euo pipefail
cd "$(dirname "$0")/.."
node=${1:?usage: hack/kind.sh NODE_IMAGE}
image=localhost/repairplan-controller:e2e
tmp="$(mktemp -d)"
export KUBECONFIG="$tmp/kubeconfig"
trap 'kind delete cluster --name repairplan; rm -rf "$tmp"' EXIT

kind create cluster --name repairplan --config hack/kind.yaml --image "$node" --wait 3m
KO_DOCKER_REPO="${image%:*}" go run github.com/google/ko@v0.19.2 build ./cmd/repairplan-controller \
  --bare --tags "${image##*:}" --push=false --platform="linux/$(go env GOARCH)" --tarball "$tmp/image.tar"
kind load image-archive "$tmp/image.tar" --name repairplan
hack/e2e.sh "$image"
