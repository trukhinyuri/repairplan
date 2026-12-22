#!/usr/bin/env bash
# Checks "repairplan history" against a real Prometheus. It needs prometheus and
# promtool (hack/tools.sh prometheus), Go and GNU date. The data is the known
# cluster of the Go tests.
set -euo pipefail

cd "$(dirname "$0")/.."
address=127.0.0.1:19090
tmp="$(mktemp -d)"
trap 'kill "$(jobs -p)" 2>/dev/null || true; wait; rm -rf "$tmp"' EXIT

# The tests use the year 2000, which no server keeps. Move the data to yesterday.
day="$(date -u -d yesterday +%F)"
move="$(($(date -u -d "$day" +%s) - $(date -u -d 2000-01-01 +%s)))"
go test -count=1 ./internal/prometheus -run '^TestKnownCluster$' -args -openmetrics "$tmp/data-2000.txt"
awk -v move="$move" '/^#/ {print; next} {printf "%s %s %d\n", $1, $2, $3 + move}' "$tmp/data-2000.txt" >"$tmp/data.txt"
sed "s/2000-01-01/$day/" internal/prometheus/testdata/known.jsonl >"$tmp/want.jsonl"

promtool tsdb create-blocks-from openmetrics "$tmp/data.txt" "$tmp/data"
echo '{}' >"$tmp/prometheus.yml"
prometheus --config.file="$tmp/prometheus.yml" --storage.tsdb.path="$tmp/data" \
  --web.listen-address="$address" 2>"$tmp/log" &
curl -fsS --retry 30 --retry-delay 1 --retry-all-errors -o /dev/null "http://$address/-/ready" || {
  cat "$tmp/log" >&2
  exit 1
}

go run ./cmd/repairplan history -prometheus "http://$address" -last 3d >"$tmp/got.jsonl"
diff "$tmp/want.jsonl" "$tmp/got.jsonl"
echo "Prometheus gives the expected history."
