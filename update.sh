#!/usr/bin/env bash
# devmonitor update: one command, Linux or macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/update.sh | bash
#   (newer installs also: devmonitor update)
#
# Pulls the newest devmonitor into the existing checkout, then lets the NEW code re-sync
# the per-project hooks and agent adapters, rewrite and restart the engine service and
# confirm it is up. Works for installs older than `devmonitor update` too.
# Options: --check (only report), --force (re-apply when already up to date).
set -euo pipefail

main() {
  local dir="" check=0 force=0
  for a in "$@"; do
    case "$a" in --check) check=1 ;; --force) force=1 ;; *) echo "unknown option: $a" >&2; exit 2 ;; esac
  done
  local dm
  dm="$(command -v devmonitor 2>/dev/null || true)"
  if [ -n "$dm" ]; then
    # Follow the ~/.local/bin link back into the checkout.
    while [ -L "$dm" ]; do
      local d; d="$(cd -P "$(dirname "$dm")" && pwd)"
      dm="$(readlink "$dm")"; case "$dm" in /*) ;; *) dm="$d/$dm" ;; esac
    done
    dir="$(cd -P "$(dirname "$dm")/.." && pwd)"
  fi
  if [ -z "$dir" ] || [ ! -d "$dir/.git" ]; then
    for d in "${DEVMONITOR_DIR:-}" "$HOME/Projects/devmonitor" "$HOME/.local/share/devmonitor"; do
      if [ -n "$d" ] && [ -d "$d/.git" ]; then dir="$d"; break; fi
    done
  fi
  if [ -z "$dir" ]; then
    echo "devmonitor is not installed here; install it first:" >&2
    echo "  curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh | bash" >&2
    exit 1
  fi
  if [ -n "$(git -C "$dir" status --porcelain --untracked-files=no)" ]; then
    echo "$dir has local changes; commit or stash them, then update again" >&2
    exit 1
  fi
  if ! git -C "$dir" rev-parse --abbrev-ref '@{u}' >/dev/null 2>&1; then
    echo "$dir has no upstream branch; update the default branch only" >&2
    exit 1
  fi
  local old behind
  old="$(git -C "$dir" rev-parse HEAD)"
  git -C "$dir" fetch -q
  behind="$(git -C "$dir" rev-list --count 'HEAD..@{u}')"
  if [ "$check" = 1 ]; then
    if [ "$behind" = 0 ]; then echo "up to date"; else echo "$behind new commit(s)"; fi
    exit 0
  fi
  if [ "$behind" = 0 ] && [ "$force" = 0 ]; then
    echo "devmonitor is up to date (${old:0:7})"
    exit 0
  fi
  [ "$behind" = 0 ] || git -C "$dir" pull -q --ff-only
  "$dir/bin/devmonitor" update --post "$old" </dev/null
}

main "$@"
