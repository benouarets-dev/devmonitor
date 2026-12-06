#!/usr/bin/env bash
# The only gate: byte-compile, unit tests, skill front matter.
set -euo pipefail
cd "$(dirname "$0")/.."
python3 -m compileall -q devmonitor tests
python3 -m unittest discover -s tests -q
head -1 skills/devmonitor/SKILL.md | grep -qx -- '---' || { echo "SKILL.md: missing front matter"; exit 1; }
grep -q '^name: devmonitor$' skills/devmonitor/SKILL.md || { echo "SKILL.md: name must be devmonitor"; exit 1; }
find . -name __pycache__ -type d -prune -exec rm -rf {} +
echo "check: ok"
