#!/usr/bin/env bash
# Builds the web page into site/. To look at it:
#   web/build.sh && python3 -m http.server -d site
set -euo pipefail
cd "$(dirname "$0")/.."

rm -rf site
mkdir -p site/examples/policies site/examples/google-2011
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o site/repairplan.wasm ./web
gzip -9 site/repairplan.wasm
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" web/*.html web/*.css web/app.js web/worker.js site/
cp examples/fleet.yaml examples/*.jsonl site/examples/
cp examples/policies/*.yaml site/examples/policies/
cp examples/google-2011/{fleet.yaml,policy.yaml,history.jsonl.gz} site/examples/google-2011/
