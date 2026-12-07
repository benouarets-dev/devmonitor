#!/usr/bin/env bash
# devmonitor installer: one command, Linux or macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh | bash -s -- \
#     --hub 192.168.1.24 --token <token>
#
# On the dashboard machine, `devmonitor remote invite` prints this line with its address
# and token filled in. Without --hub, devmonitor runs for this machine's own dashboard.
#
# Options:
#   --hub HOST[:PORT]|URL  dashboard machine to push to (port 8791 by default)
#   --token TOKEN          shared token (or env DEVMONITOR_TOKEN; asked for when missing)
#   --name NAME            this machine's name in the dashboard (default: short hostname)
#   --projects DIR         folder with your git repos (default ~/Projects; repeatable)
#   --dir DIR              where devmonitor lives (default: ~/Projects/devmonitor if it
#                          exists, else ~/.local/share/devmonitor)
#   --receive [PORT]       make this machine the dashboard machine (receiver, default 8791)
#   --no-hooks             do not install the per-project hooks
#   --no-service           do not install the engine service
#   --no-agents            do not install adapters for other coding agents
#   --python PATH          Python 3.11+ to use (found automatically otherwise)
set -euo pipefail

# Everything runs inside main, so `curl … | bash` has read the whole script before any
# command could consume stdin.
main() {
REPO_URL="${DEVMONITOR_REPO:-https://github.com/benouarets-dev/devmonitor.git}"
HUB="" TOKEN="${DEVMONITOR_TOKEN:-}" NAME="" DIR="" RECEIVE="" PY=""
PROJECTS=() HOOKS=1 SERVICE=1 AGENTS=1

while [ $# -gt 0 ]; do
  case "$1" in
    --hub) HUB="${2:?--hub needs a host}"; shift 2 ;;
    --token) TOKEN="${2:?--token needs a value}"; shift 2 ;;
    --name) NAME="${2:?--name needs a value}"; shift 2 ;;
    --projects) PROJECTS+=("${2:?--projects needs a folder}"); shift 2 ;;
    --dir) DIR="${2:?--dir needs a folder}"; shift 2 ;;
    --python) PY="${2:?--python needs a path}"; shift 2 ;;
    --receive)
      if [ $# -gt 1 ] && [[ "$2" =~ ^[0-9]+$ ]]; then RECEIVE="$2"; shift 2; else RECEIVE=8791; shift; fi ;;
    --no-hooks) HOOKS=0; shift ;;
    --no-service) SERVICE=0; shift ;;
    --no-agents) AGENTS=0; shift ;;
    -h|--help) sed -n '2,25p' "$0" 2>/dev/null || true; exit 0 ;;
    *) die "unknown option: $1 (see --help)" ;;
  esac
done
[ -n "$HUB" ] && [ -n "$RECEIVE" ] && die "--hub and --receive exclude each other"

OS="$(uname -s)"
case "$OS" in Linux|Darwin) ;; *) die "unsupported system: $OS (Linux or macOS)" ;; esac
command -v git >/dev/null || die "git is missing (macOS: xcode-select --install)"

# ---------------------------------------------------------------- Python 3.11+
py_ok() { "$1" -c 'import sys, tomllib; sys.exit(sys.version_info < (3, 11))' >/dev/null 2>&1; }
if [ -n "$PY" ]; then
  py_ok "$PY" || die "$PY is not Python 3.11+"
else
  for c in python3 python3.14 python3.13 python3.12 python3.11 \
           /opt/homebrew/bin/python3 /usr/local/bin/python3 /home/linuxbrew/.linuxbrew/bin/python3; do
    p="$(command -v "$c" 2>/dev/null || true)"
    if [ -n "$p" ] && py_ok "$p"; then PY="$p"; break; fi
  done
fi
if [ -z "$PY" ] && [ "$OS" = Darwin ] && command -v brew >/dev/null; then
  say "installing Python with Homebrew (macOS's own python3 is too old)"
  brew install python </dev/null >/dev/null
  PY="$(brew --prefix)/bin/python3"
fi
[ -n "$PY" ] && py_ok "$PY" || die "Python 3.11+ not found. macOS: brew install python; Linux: your package manager"
PY="$(cd "$(dirname "$PY")" && pwd)/$(basename "$PY")"
say "Python: $PY ($("$PY" -c 'import platform; print(platform.python_version())'))"

# ---------------------------------------------------------------- checkout
if [ -z "$DIR" ]; then
  if [ -d "$HOME/Projects/devmonitor/.git" ]; then DIR="$HOME/Projects/devmonitor"; else DIR="$HOME/.local/share/devmonitor"; fi
fi
if [ -d "$DIR/.git" ]; then
  say "updating $DIR"
  git -C "$DIR" pull -q --ff-only || warn "could not update $DIR (local changes?); using it as it is"
else
  say "cloning devmonitor into $DIR"
  mkdir -p "$(dirname "$DIR")"
  git clone -q "$REPO_URL" "$DIR"
fi
DM="$DIR/bin/devmonitor"
mkdir -p "$HOME/.local/bin"
ln -sf "$DM" "$HOME/.local/bin/devmonitor"
export DEVMONITOR_PYTHON="$PY"

# ---------------------------------------------------------------- config
CONF_ARGS=(--python "$PY")
[ -n "$NAME" ] && CONF_ARGS+=(--host "$NAME")
[ ${#PROJECTS[@]} -eq 0 ] && PROJECTS=("$HOME/Projects")
for p in "${PROJECTS[@]}"; do CONF_ARGS+=(--project-root "$p"); done
"$DM" remote configure "${CONF_ARGS[@]}"

if [ -n "$HUB" ]; then
  case "$HUB" in http://*|https://*) URL="$HUB" ;; *:*) URL="http://$HUB" ;; *) URL="http://$HUB:8791" ;; esac
  if [ -z "$TOKEN" ]; then
    [ -r /dev/tty ] || die "no token: pass --token or DEVMONITOR_TOKEN (on the dashboard machine: devmonitor remote token)"
    printf 'token from the dashboard machine (devmonitor remote token): ' >/dev/tty
    IFS= read -rs TOKEN </dev/tty; echo >/dev/tty
  fi
  [ -n "$TOKEN" ] || die "empty token"
  say "pushing to $URL"
  printf '%s\n' "$TOKEN" | "$DM" remote push "$URL" || warn "test push failed: check the address, the token and the firewall of the dashboard machine (port ${URL##*:})"
elif [ -n "$RECEIVE" ]; then
  say "receiver on port $RECEIVE"
  "$DM" remote receive --port "$RECEIVE"
fi

# ---------------------------------------------------------------- hooks, skill, service
if [ "$HOOKS" = 1 ]; then
  for p in "${PROJECTS[@]}"; do
    if [ -d "$p" ]; then
      say "per-project hooks under $p"
      "$DM" install hooks --all-projects "$p" </dev/null | tail -n 3
    else
      warn "$p does not exist: no hooks installed there"
    fi
  done
fi
# Adapters for other coding agents found here (Codex, Pi, …) come with the engine's sync.
[ "$AGENTS" = 0 ] && "$DM" remote configure --agent-adapters none
if [ -d "$HOME/.claude" ]; then "$DM" install skill; fi
if [ "$SERVICE" = 1 ]; then
  say "engine service"
  "$DM" install service --enable
fi

# ---------------------------------------------------------------- summary
sleep 3
echo
"$DM" status | head -n 4
"$DM" remote status | head -n 4
case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) warn "add ~/.local/bin to PATH to use the devmonitor command" ;; esac
echo
say "done. Running Claude Code sessions pick up the hooks at their next event (or run /hooks)."
}

say()  { printf '\033[1m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33mwarning:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

main "$@"
