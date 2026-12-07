#!/usr/bin/env bash
# Builds the devmonitor binary from this checkout and installs it atomically.
#   scripts/build.sh [target]   (default ~/.local/lib/devmonitor/devmonitor)
# The binary knows its commit (devmonitor version) and its checkout (skill link). Running
# engines keep their old binary until they restart: the new file replaces the path by rename.
set -euo pipefail
cd "$(dirname "$0")/.."
target="${1:-$HOME/.local/lib/devmonitor/devmonitor}"
command -v go >/dev/null || { echo "build: go is not installed (macOS: brew install go)" >&2; exit 1; }
mkdir -p "$(dirname "$target")"
commit="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
tmp="$(dirname "$target")/.devmonitor.$$.tmp"
trap 'rm -f "$tmp"' EXIT
GOMAXPROCS="${GOMAXPROCS:-2}" GOFLAGS="${GOFLAGS:--p=2}" CGO_ENABLED=0 \
  go build -trimpath -ldflags "-s -w -X main.version=$commit -X main.repoDir=$PWD" -o "$tmp" ./cmd/devmonitor
chmod 755 "$tmp"
mv -f "$tmp" "$target"
echo "built $target ($commit)"
