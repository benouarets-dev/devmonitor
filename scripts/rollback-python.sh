#!/usr/bin/env bash
# Back to the Python devmonitor in one command:  scripts/rollback-python.sh [ref]
# ref defaults to the tag python-final (the last Python commit). The Go binary first
# removes its hooks, adapters and service (Python would not recognise the Go inbox and
# adapter entries), then the Python checkout installs its own and starts its engine.
set -euo pipefail
here="$(cd -P "$(dirname "$0")/.." && pwd)"
ref="${1:-python-final}"
py_dir="$HOME/.local/share/devmonitor-python"
go_bin="${DEVMONITOR_BINARY:-$HOME/.local/lib/devmonitor/devmonitor}"
conf="${DEVMONITOR_CONFIG:-${XDG_CONFIG_HOME:-$HOME/.config}/devmonitor/config.toml}"

git -C "$here" rev-parse -q --verify "$ref^{commit}" >/dev/null || { echo "rollback: unknown ref $ref" >&2; exit 1; }
if [ -d "$py_dir/.git" ] || [ -f "$py_dir/.git" ]; then
  git -C "$py_dir" checkout -q --detach "$ref"
else
  git -C "$here" worktree add -q --detach "$py_dir" "$ref"
fi
[ -f "$py_dir/devmonitor/__main__.py" ] || { echo "rollback: $ref has no Python devmonitor" >&2; exit 1; }

roots=()
if [ -f "$conf" ]; then
  while IFS= read -r r; do [ -n "$r" ] && roots+=("$r"); done < <(python3 -c '
import sys, tomllib, os
d = tomllib.load(open(sys.argv[1], "rb"))
for r in d.get("project_roots", ["~/Projects"]): print(os.path.expanduser(r))' "$conf")
fi
[ ${#roots[@]} -gt 0 ] || roots=("$HOME/Projects")

if [ -x "$go_bin" ]; then
  "$go_bin" uninstall service || true
  for r in "${roots[@]}"; do
    [ -d "$r" ] || continue
    "$go_bin" uninstall hooks --all-projects "$r" >/dev/null || true
    "$go_bin" uninstall agent all --all-projects "$r" >/dev/null || true
  done
fi

ln -sf "$py_dir/bin/devmonitor" "$HOME/.local/bin/devmonitor"
for r in "${roots[@]}"; do
  [ -d "$r" ] && "$py_dir/bin/devmonitor" install hooks --all-projects "$r" | tail -n 1
done
if [ -L "$HOME/.claude/skills/devmonitor" ]; then
  rm "$HOME/.claude/skills/devmonitor"
  "$py_dir/bin/devmonitor" install skill
fi
"$py_dir/bin/devmonitor" install service --enable
sleep 3
"$py_dir/bin/devmonitor" status | head -n 3
echo "rolled back to Python devmonitor at $(git -C "$py_dir" rev-parse --short HEAD) in $py_dir"
