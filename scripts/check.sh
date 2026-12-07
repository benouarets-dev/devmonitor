#!/usr/bin/env bash
# The only gate: gofmt, stdlib only, go vet, go test, skill front matter.
set -euo pipefail
cd "$(dirname "$0")/.."
unformatted=$(gofmt -l cmd internal)
[ -z "$unformatted" ] || { echo "gofmt: $unformatted"; exit 1; }
! grep -q '^require' go.mod || { echo "go.mod: no dependencies (stdlib only)"; exit 1; }
GOMAXPROCS="${GOMAXPROCS:-2}" GOFLAGS="${GOFLAGS:--p=2}" go vet ./...
GOMAXPROCS="${GOMAXPROCS:-2}" GOFLAGS="${GOFLAGS:--p=2}" go test -count=1 ./... >/dev/null
head -1 skills/devmonitor/SKILL.md | grep -qx -- '---' || { echo "SKILL.md: missing front matter"; exit 1; }
grep -q '^name: devmonitor$' skills/devmonitor/SKILL.md || { echo "SKILL.md: name must be devmonitor"; exit 1; }
echo "check: ok"
