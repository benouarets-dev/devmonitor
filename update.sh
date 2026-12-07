#!/usr/bin/env bash
# devmonitor update: one command, Linux or macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/update.sh | bash
#   (or simply: devmonitor update)
#
# Pulls the newest devmonitor into the existing checkout, re-syncs the per-project hooks
# and agent adapters, rewrites and restarts the engine service and confirms it is up.
# Options are passed on: --check (only report), --force (re-apply when up to date).
set -euo pipefail

main() {
  local dm=""
  if command -v devmonitor >/dev/null 2>&1; then
    dm="$(command -v devmonitor)"
  else
    for d in "${DEVMONITOR_DIR:-}" "$HOME/Projects/devmonitor" "$HOME/.local/share/devmonitor"; do
      if [ -n "$d" ] && [ -x "$d/bin/devmonitor" ]; then dm="$d/bin/devmonitor"; break; fi
    done
  fi
  if [ -z "$dm" ]; then
    echo "devmonitor is not installed here; install it first:" >&2
    echo "  curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh | bash" >&2
    exit 1
  fi
  "$dm" update "$@" </dev/null
}

main "$@"
