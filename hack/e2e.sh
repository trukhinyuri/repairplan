#!/usr/bin/env bash
# Breaks both workers of a test cluster and checks what the controller does.
#   kind create cluster --config hack/kind.yaml
#   hack/e2e.sh "$(KO_DOCKER_REPO=kind.local ko build ./cmd/repairplan-controller)"
set -euo pipefail
cd "$(dirname "$0")/.."
image=${1:?usage: hack/e2e.sh IMAGE}
read -r first second < <(kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{.items[*].metadata.name}{"\n"}')

k() { kubectl -n repairplan "$@"; }
logs() { k logs -l app=repairplan --tail=-1 --prefix; }
trap 'k get pods -o wide; logs' ERR

cordoned() { kubectl get node "$1" -o jsonpath='{.spec.unschedulable}'; }
gpu_lost() { # NODE True|False
  kubectl patch node "$1" --subresource=status -p \
    '{"status":{"conditions":[{"type":"GpuXid79","status":"'"$2"'","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}'
}
wait_log() { # MESSAGE NODE
  for _ in {1..30}; do
    if logs | grep -F "\"msg\":\"$1\",\"node\":\"$2\"" >/dev/null; then return; fi
    sleep 2
  done
  echo "the log does not say: $1 $2" >&2
  return 1
}

echo "--- install, with a policy for a very small cluster: one node at a time"
sed "s|ghcr.io/trukhinyuri/repairplan-controller:latest|$image|" deploy/controller.yaml | kubectl apply -f -
k create configmap repairplan-policy --dry-run=client -o yaml --from-literal=policy.yaml='
name: e2e
rules:
  - {name: gpu-lost, check: GpuXid79, for: 1s, repair: 1h}
limits:
  - {max: 1}
breaker: {max: 5, window: 1h}
' | kubectl apply -f -
k rollout restart deployment/repairplan
k rollout status deployment/repairplan --timeout=2m

echo "--- without -apply it only logs"
gpu_lost "$first" True
gpu_lost "$second" True
wait_log "would cordon" "$first"
wait_log held "$second"
test -z "$(cordoned "$first")$(cordoned "$second")"

echo "--- with -apply it removes one node and holds the other"
k patch deployment repairplan --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"-apply"}]'
k rollout status deployment/repairplan --timeout=2m
kubectl wait "node/$first" --for=jsonpath='{.spec.unschedulable}'=true --timeout=1m
wait_log cordoned "$first"
wait_log held "$second"
test -z "$(cordoned "$second")"

echo "--- the metrics say the same"
metric() { # NAME: the highest value of all replicas
  k get pods -l app=repairplan -o name | while read -r pod; do
    kubectl get --raw "/api/v1/namespaces/repairplan/pods/${pod#pod/}:8080/proxy/metrics"
  done | awk -v name="$1" '$1 == name { if ($2 > max) max = $2 } END { print max + 0 }'
}
test "$(metric repairplan_nodes_in_repair)" = 1
test "$(metric 'repairplan_removals_total{rule="gpu-lost"}')" = 1

echo "--- the first node is repaired, so the second one may go"
gpu_lost "$first" False
kubectl uncordon "$first"
kubectl wait "node/$second" --for=jsonpath='{.spec.unschedulable}'=true --timeout=1m
test -z "$(cordoned "$first")"
echo PASS
