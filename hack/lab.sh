#!/usr/bin/env bash
# Starts or stops a local test cluster. It needs kwokctl and kubectl, no Docker.
# Everything stays in .lab/, your own kubeconfig is not touched.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
export KWOK_WORKDIR="$root/.lab" KUBECONFIG="$root/.lab/kubeconfig" KUBECACHEDIR="$root/.lab/cache"
name=repairplan

case "${1:-}" in
up)
  mkdir -p "$KWOK_WORKDIR"
  # Only the database and the API server run. The test plays the kubelets, so
  # nothing else may write to the nodes. RBAC is on, so a missing permission
  # fails here and not in production.
  kwokctl create cluster --name "$name" --runtime binary --kube-authorization \
    --components etcd,kube-apiserver --wait 90s
  kubectl apply -f "$root/deploy/controller.yaml"
  echo "export KUBECONFIG=$KUBECONFIG"
  ;;
down)
  kwokctl delete cluster --name "$name"
  ;;
*)
  echo "usage: $0 up|down" >&2
  exit 1
  ;;
esac
