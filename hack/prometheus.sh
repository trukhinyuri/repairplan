#!/usr/bin/env bash
# Checks "repairplan history" against a real Prometheus. It needs Docker, Go and
# GNU date. The data is the known cluster of the Go tests.
set -euo pipefail

cd "$(dirname "$0")/.."
image=prom/prometheus:v3.17.0
tmp="$(mktemp -d)"
trap 'docker rm -f repairplan-prometheus >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT

# The tests use the year 2000, which no server keeps. Move the data to yesterday.
day="$(date -u -d yesterday +%F)"
move="$(($(date -u -d "$day" +%s) - $(date -u -d 2000-01-01 +%s)))"
go test -count=1 ./internal/prometheus -run '^TestKnownCluster$' -args -openmetrics "$tmp/data-2000.txt"
awk -v move="$move" '/^#/ {print; next} {printf "%s %s %d\n", $1, $2, $3 + move}' "$tmp/data-2000.txt" >"$tmp/data.txt"
sed "s/2000-01-01/$day/" internal/prometheus/testdata/known.jsonl >"$tmp/want.jsonl"

run=(--user "$(id -u):$(id -g)" -v "$tmp:/work")
docker run --rm "${run[@]}" --entrypoint promtool "$image" \
  tsdb create-blocks-from openmetrics /work/data.txt /work/data
echo '{}' >"$tmp/prometheus.yml"
docker run -d --name repairplan-prometheus "${run[@]}" -p 127.0.0.1::9090 "$image" \
  --config.file=/work/prometheus.yml --storage.tsdb.path=/work/data >/dev/null
url="http://$(docker port repairplan-prometheus 9090/tcp)"
curl -fsS --retry 30 --retry-delay 1 --retry-all-errors -o /dev/null "$url/-/ready"

go run ./cmd/repairplan history -prometheus "$url" -last 3d >"$tmp/got.jsonl"
diff "$tmp/want.jsonl" "$tmp/got.jsonl"
echo "Prometheus gives the expected history."
