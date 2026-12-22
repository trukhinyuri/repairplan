#!/usr/bin/env bash
# Downloads programs that the checks need and that "go run" cannot build.
# Each one is pinned to a version and a checksum, for Linux only.
#   PATH="$PWD/.tools:$PATH"; hack/tools.sh kubectl prometheus shellcheck zizmor
set -euo pipefail
cd "$(dirname "$0")/.."
arch="$(uname -m)"
mkdir -p .tools
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

get() { # URL SHA256
  curl -fsSL --retry 3 -o "$tmp/file" "$1"
  echo "$2  $tmp/file" | sha256sum --check --quiet
}

for tool in "$@"; do
  case "$tool-$arch" in
  kubectl-aarch64)
    get https://dl.k8s.io/release/v1.37.0/bin/linux/arm64/kubectl 922df28df248cc00a9e025f947704f1d1482de64ece54cfe57e61f19eaf1eef3 ;;
  kubectl-x86_64)
    get https://dl.k8s.io/release/v1.37.0/bin/linux/amd64/kubectl 6129359f4e1f3848a5572ccb0b26cf28b8ca08cef38c95a765b2f64a2c961a2f ;;
  prometheus-aarch64)
    get https://github.com/prometheus/prometheus/releases/download/v3.17.0/prometheus-3.17.0.linux-arm64.tar.gz 149efa3659ecb9b656f49ed1c3f6527e5d069730a0f7f54e072afa8f2377ae04 ;;
  prometheus-x86_64)
    get https://github.com/prometheus/prometheus/releases/download/v3.17.0/prometheus-3.17.0.linux-amd64.tar.gz 9a73a05033c76ccec9dba2285eabdd897d347186908fa79417356f915fdb9427 ;;
  shellcheck-aarch64)
    get https://github.com/koalaman/shellcheck/releases/download/v0.12.0/shellcheck-v0.12.0.linux.aarch64.tar.gz 67c620344c90f87fe229844d537bc45499c9e6bb93efeb136d0ccf05b6f51aed ;;
  shellcheck-x86_64)
    get https://github.com/koalaman/shellcheck/releases/download/v0.12.0/shellcheck-v0.12.0.linux.x86_64.tar.gz 11b3672390576d2dc9d7172d52d51a90f917100b07e0f840a1a96bcc6bc9294e ;;
  zizmor-aarch64)
    get https://files.pythonhosted.org/packages/9f/34/17f1f41e41c9ca5a2f8e9f9b33a9f439d2838a339cf774ded871e69197b1/zizmor-1.33.1-py3-none-manylinux_2_24_aarch64.whl 0927b0f2f86d67a98444ae7fe2529963e29ffc3acff73e588f479f33361c926c ;;
  *)
    echo "no $tool for $arch" >&2
    exit 1
    ;;
  esac
  case "$tool" in
  kubectl) install -m 0755 "$tmp/file" .tools/kubectl ;;
  prometheus) tar -xzf "$tmp/file" -C .tools --strip-components=1 --wildcards '*/prometheus' '*/promtool' ;;
  shellcheck) tar -xzf "$tmp/file" -C .tools --strip-components=1 --wildcards '*/shellcheck' ;;
  zizmor)
    python3 -m zipfile -e "$tmp/file" "$tmp/wheel"
    install -m 0755 "$tmp"/wheel/*.data/scripts/zizmor .tools/zizmor
    ;;
  esac
  echo "$tool is ready"
done
