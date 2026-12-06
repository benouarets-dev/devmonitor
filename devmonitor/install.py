"""Installs devmonitor into Claude Code: hooks, skill, systemd user service."""

from __future__ import annotations

import json
import shutil
import subprocess
from pathlib import Path

from devmonitor import store

REPO = Path(__file__).resolve().parent.parent
WRAPPER = REPO / "bin" / "devmonitor"
SKILL_SRC = REPO / "skills" / "devmonitor"

# Every event devmonitor understands. No matcher: each entry matches all.
HOOK_EVENTS = (
    "SessionStart",
    "UserPromptSubmit",
    "PreToolUse",
    "PostToolUse",
    "PostToolUseFailure",
    "PermissionRequest",
    "Notification",
    "Stop",
    "StopFailure",
    "SubagentStart",
    "SubagentStop",
    "SessionEnd",
)
MARKER = "devmonitor hook"


def default_settings() -> Path:
    return Path.home() / ".claude" / "settings.json"


def hook_command(executable: Path | None = None) -> str:
    # The command must end in "devmonitor hook" so uninstall can find it.
    return f"{executable or WRAPPER} hook"


def _is_ours(entry: dict) -> bool:
    return any(MARKER in str(h.get("command", "")) for h in entry.get("hooks", []) if isinstance(h, dict))


def merge_hooks(settings: dict, command: str, events=HOOK_EVENTS) -> dict:
    """Removes old devmonitor entries, then adds one per event. Foreign hooks stay."""
    strip_hooks(settings)
    hooks = settings.setdefault("hooks", {})
    for event in events:
        hooks.setdefault(event, []).append(
            {"hooks": [{"type": "command", "command": command, "timeout": 5}]}
        )
    return settings


def strip_hooks(settings: dict) -> dict:
    hooks = settings.get("hooks")
    if not isinstance(hooks, dict):
        return settings
    for event in list(hooks):
        entries = [e for e in hooks[event] if not (isinstance(e, dict) and _is_ours(e))]
        if entries:
            hooks[event] = entries
        else:
            del hooks[event]
    if not hooks:
        del settings["hooks"]
    return settings


def _load_settings(path: Path) -> dict:
    if not path.exists():
        return {}
    data = json.loads(path.read_text())
    if not isinstance(data, dict):
        raise SystemExit(f"{path} is not a JSON object")
    return data


def _save_settings(path: Path, data: dict) -> None:
    if path.exists():
        shutil.copy2(path, path.with_name(path.name + ".devmonitor-bak"))
    store.write_json(path, data)


def install_hooks(path: Path, command: str, dry_run: bool = False) -> str:
    data = merge_hooks(_load_settings(path), command)
    if dry_run:
        return json.dumps(data.get("hooks", {}), indent=2)
    _save_settings(path, data)
    return f"devmonitor hooks for {len(HOOK_EVENTS)} events written to {path} (backup: {path.name}.devmonitor-bak)"


def uninstall_hooks(path: Path, dry_run: bool = False) -> str:
    data = strip_hooks(_load_settings(path))
    if dry_run:
        return json.dumps(data.get("hooks", {}), indent=2)
    _save_settings(path, data)
    return f"devmonitor hooks removed from {path}"


def install_skill(target_root: Path | None = None) -> str:
    root = target_root or Path.home() / ".claude" / "skills"
    target = root / "devmonitor"
    root.mkdir(parents=True, exist_ok=True)
    if target.is_symlink() or target.exists():
        if target.is_symlink() and target.resolve() == SKILL_SRC.resolve():
            return f"skill already linked: {target} -> {SKILL_SRC}"
        raise SystemExit(f"{target} exists and is not devmonitor's link; remove it first")
    target.symlink_to(SKILL_SRC)
    return f"skill linked: {target} -> {SKILL_SRC}"


def uninstall_skill(target_root: Path | None = None) -> str:
    target = (target_root or Path.home() / ".claude" / "skills") / "devmonitor"
    if target.is_symlink():
        target.unlink()
        return f"skill link removed: {target}"
    return "no devmonitor skill link found"


SERVICE = """[Unit]
Description=devmonitor engine (Claude Code activity -> opngw dashboard)

[Service]
ExecStart={exe} run
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
"""


def service_path() -> Path:
    return Path.home() / ".config" / "systemd" / "user" / "devmonitor.service"


def install_service(enable: bool = False) -> str:
    path = service_path()
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(SERVICE.format(exe=WRAPPER))
    lines = [f"unit written: {path}"]
    if enable:
        subprocess.run(["systemctl", "--user", "daemon-reload"], check=True)
        subprocess.run(["systemctl", "--user", "enable", "--now", "devmonitor.service"], check=True)
        lines.append("enabled and started: systemctl --user status devmonitor")
    else:
        lines.append("start with: systemctl --user daemon-reload && systemctl --user enable --now devmonitor")
    return "\n".join(lines)


def uninstall_service() -> str:
    path = service_path()
    subprocess.run(["systemctl", "--user", "disable", "--now", "devmonitor.service"], check=False)
    path.unlink(missing_ok=True)
    subprocess.run(["systemctl", "--user", "daemon-reload"], check=False)
    return f"service removed: {path}"
