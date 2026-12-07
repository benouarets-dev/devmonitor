"""Installs devmonitor into Claude Code: hooks, skill, systemd user service."""

from __future__ import annotations

import json
import os
import shutil
import sys
import subprocess
from pathlib import Path

from devmonitor import store

REPO = Path(__file__).resolve().parent.parent
WRAPPER = REPO / "bin" / "devmonitor"
HOOK_ENTRY = REPO / "bin" / "devmonitor-hook"
INBOX_ENTRY = REPO / "bin" / "devmonitor-inbox"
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
# Both the current and the old wrapper-based command mark a hook as ours.
MARKERS = ("devmonitor-hook", "devmonitor hook", "devmonitor-inbox")
# The message listener (asyncRewake: its exit code 2 wakes the session with the messages).
INBOX_EVENTS = ("SessionStart", "Stop")
INBOX_TIMEOUT = 24 * 3600


def default_settings() -> Path:
    return Path.home() / ".claude" / "settings.json"


def python_cmd() -> str:
    """The configured interpreter, quoted for a hook command ("python3" by default)."""
    import shlex

    from devmonitor import config

    py = config.load().python
    return py if py == "python3" else shlex.quote(py)


def hook_command(executable: Path | None = None) -> str:
    """The command written into settings: python3 -S straight on the hook entry.

    No shell wrapper and no site import: the hook runs twice per tool call in every
    session, and both cost more than the hook itself. `executable` is for tests.
    """
    if executable is not None:
        return f"{executable} hook"
    import shlex

    return f"{python_cmd()} -S {shlex.quote(str(HOOK_ENTRY))}"


def inbox_command() -> str:
    import shlex

    return f"{python_cmd()} -S {shlex.quote(str(INBOX_ENTRY))}"


def _inbox_hook() -> dict:
    return {"type": "command", "command": inbox_command(), "timeout": INBOX_TIMEOUT, "asyncRewake": True}


def _is_ours(entry: dict) -> bool:
    return any(
        any(m in str(h.get("command", "")) for m in MARKERS)
        for h in entry.get("hooks", [])
        if isinstance(h, dict)
    )


def merge_hooks(settings: dict, command: str, events=HOOK_EVENTS, inbox: bool = True) -> dict:
    """Removes old devmonitor entries, then adds one per event. Foreign hooks stay."""
    strip_hooks(settings)
    hooks = settings.setdefault("hooks", {})
    for event in events:
        # async: Claude Code does not wait for the hook (devmonitor only observes).
        entry = [{"type": "command", "command": command, "timeout": 10, "async": True}]
        if inbox and event in INBOX_EVENTS:
            entry.append(_inbox_hook())
        hooks.setdefault(event, []).append({"hooks": entry})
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


def project_settings(project: Path) -> Path:
    """Per-project, never committed: <project>/.claude/settings.local.json."""
    return project / ".claude" / "settings.local.json"


def git_projects(root: Path) -> list[Path]:
    if not root.is_dir():
        return []
    return sorted(p for p in root.iterdir() if p.is_dir() and (p / ".git").exists())


def worktrees(repo: Path) -> list[Path]:
    """Every existing worktree of a repo (Orca workspaces, agent worktrees), main one included."""
    try:
        out = subprocess.run(
            ["git", "-C", str(repo), "worktree", "list", "--porcelain"],
            capture_output=True, text=True, timeout=10, check=True,
            env={**os.environ, "GIT_OPTIONAL_LOCKS": "0"},
        ).stdout
    except (subprocess.SubprocessError, OSError):
        return [repo]
    paths = [Path(line[9:]) for line in out.splitlines() if line.startswith("worktree ")]
    return [p for p in paths if p.is_dir()] or [repo]


def project_dirs(roots: list[Path], with_worktrees: bool = True) -> list[Path]:
    seen: set[Path] = set()
    out: list[Path] = []
    for root in roots:
        for repo in git_projects(root):
            for d in worktrees(repo) if with_worktrees else [repo]:
                d = d.resolve()
                if d not in seen:
                    seen.add(d)
                    out.append(d)
    return out


def has_hooks(project: Path, command: str) -> bool:
    try:
        data = json.loads(project_settings(project).read_text())
    except (OSError, ValueError):
        return False
    hooks = data.get("hooks") if isinstance(data, dict) else None
    if not isinstance(hooks, dict):
        return False
    for event in HOOK_EVENTS:
        entries = hooks.get(event) or []
        if not any(
            isinstance(h, dict) and h.get("command") == command and h.get("async") is True
            for e in entries if isinstance(e, dict) for h in e.get("hooks", [])
        ):
            return False
    for event in INBOX_EVENTS:
        if not any(
            isinstance(h, dict) and h == _inbox_hook()
            for e in hooks.get(event) or [] if isinstance(e, dict) for h in e.get("hooks", [])
        ):
            return False
    return True


def _mtime(path: Path) -> int:
    try:
        return path.stat().st_mtime_ns
    except OSError:
        return 0


def sync_signature(roots: list[Path]) -> tuple:
    """Cheap fingerprint of everything that can add a project folder or break its hooks:
    the roots' listings, each repo's .git/worktrees and each known settings file.
    Only stat calls, no git process."""
    parts: list = []
    for root in roots:
        parts.append((str(root), _mtime(root)))
        for repo in git_projects(root):
            parts.append((str(repo), _mtime(repo / ".git" / "worktrees"), _mtime(project_settings(repo)),
                          _mtime(repo / ".claude" / LEGACY_BACKUP)))
            wt_dir = repo / ".git" / "worktrees"
            if wt_dir.is_dir():
                for wt in wt_dir.iterdir():
                    gitdir = wt / "gitdir"
                    try:
                        checkout = Path(gitdir.read_text().strip()).parent
                    except OSError:
                        continue
                    parts.append((str(checkout), _mtime(project_settings(checkout)),
                                  _mtime(checkout / ".claude" / LEGACY_BACKUP)))
    return tuple(parts)


def sync_hooks(roots: list[Path], command: str | None = None, agent_adapters: list | None = None) -> list[str]:
    """Installs per-project hooks wherever they are missing or outdated."""
    command = command or hook_command()
    done = []
    for project in project_dirs(roots):
        move_legacy_backup(project)
        if has_hooks(project, command):
            continue
        install_hooks(project_settings(project), command)
        ensure_ignored(project)
        done.append(str(project))
    agents = list(agent_adapters if agent_adapters is not None else [])
    if agents:
        from devmonitor import adapters

        for project in project_dirs(roots):
            for agent in agents:
                try:
                    note = adapters.install(project, agent)
                except (OSError, ValueError, subprocess.SubprocessError):
                    continue
                if note and not note.startswith("skipped"):
                    done.append(f"{project} ({agent})")
    return done


def ensure_ignored(project: Path, rel: str = ".claude/settings.local.json") -> str | None:
    """Adds rel to .git/info/exclude unless git already ignores it."""
    if not (project / ".git").exists():
        return None
    ignored = subprocess.run(["git", "-C", str(project), "check-ignore", "-q", rel]).returncode == 0
    if ignored:
        return None
    # info/exclude is read from the common dir, also for linked worktrees.
    git_dir = subprocess.run(
        ["git", "-C", str(project), "rev-parse", "--git-common-dir"], capture_output=True, text=True, check=True
    ).stdout.strip()
    common = Path(git_dir) if Path(git_dir).is_absolute() else project / git_dir
    exclude = common / "info" / "exclude"
    exclude.parent.mkdir(parents=True, exist_ok=True)
    with open(exclude, "a") as fh:
        fh.write(f"\n{rel}\n")
    return f"added {rel} to {exclude}"


def _load_settings(path: Path) -> dict:
    if not path.exists():
        return {}
    data = json.loads(path.read_text())
    if not isinstance(data, dict):
        raise SystemExit(f"{path} is not a JSON object")
    return data


LEGACY_BACKUP = "settings.local.json.devmonitor-bak"


def backup_dir() -> Path:
    """Backups live in devmonitor's state dir, never next to the settings file: a file
    inside a checkout shows up as untracked and breaks gates (e.g. Go module zips)."""
    from devmonitor import config

    return config.load().state_dir / "backups"


def _backup_base(path: Path) -> Path:
    return backup_dir() / store.safe_name(str(path.resolve()).lstrip("/"))


def _save_settings(path: Path, data: dict) -> str:
    """Writes settings. Keeps `<base>.original.json` (before devmonitor first touched the
    file, never overwritten) and `<base>.last.json` (before this write) outside the checkout."""
    backup = ""
    if path.exists():
        base = _backup_base(path)
        base.parent.mkdir(parents=True, exist_ok=True)
        original = base.with_name(base.name + ".original.json")
        if not original.exists():
            shutil.copy2(path, original)
        last = base.with_name(base.name + ".last.json")
        shutil.copy2(path, last)
        backup = f" (backup: {last})"
    store.write_json(path, data)
    return backup


def move_legacy_backup(project: Path) -> str | None:
    """Moves a settings.local.json.devmonitor-bak left inside a checkout by older
    versions into the backup dir (as the original, if none is kept yet)."""
    legacy = project / ".claude" / LEGACY_BACKUP
    if not legacy.is_file():
        return None
    base = _backup_base(project_settings(project))
    base.parent.mkdir(parents=True, exist_ok=True)
    original = base.with_name(base.name + ".original.json")
    target = original if not original.exists() else base.with_name(base.name + ".legacy.json")
    shutil.move(str(legacy), str(target))
    return f"moved {legacy} -> {target}"


def install_hooks(path: Path, command: str, dry_run: bool = False) -> str:
    data = merge_hooks(_load_settings(path), command)
    if dry_run:
        return json.dumps(data.get("hooks", {}), indent=2)
    backup = _save_settings(path, data)
    return f"devmonitor hooks for {len(HOOK_EVENTS)} events written to {path}{backup}"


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


LAUNCHD_LABEL = "dev.devmonitor.engine"
LAUNCHD = """<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>{label}</string>
  <key>ProgramArguments</key><array>{args}</array>
  <key>AssociatedBundleIdentifiers</key><string>dev.devmonitor.engine</string>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>{path}</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>{log}</string>
  <key>StandardErrorPath</key><string>{log}</string>
</dict>
</plist>
"""


def is_macos() -> bool:
    return sys.platform == "darwin"


def service_path() -> Path:
    if is_macos():
        return Path.home() / "Library" / "LaunchAgents" / f"{LAUNCHD_LABEL}.plist"
    return Path.home() / ".config" / "systemd" / "user" / "devmonitor.service"


def _launchd_domain() -> str:
    return f"gui/{os.getuid()}"


def install_service(enable: bool = False) -> str:
    from xml.sax.saxutils import escape

    path = service_path()
    path.parent.mkdir(parents=True, exist_ok=True)
    if is_macos():
        from devmonitor import config

        from devmonitor import macos

        cfg = config.load()
        log = cfg.state_dir / "engine.log"
        log.parent.mkdir(parents=True, exist_ok=True)
        lines = []
        try:
            launcher = macos.build_app()
            argv = [str(launcher), str(WRAPPER), "run"]
            lines.append(f"engine app: {macos.app_dir()} (Local Network: \"devmonitor\")")
        except (RuntimeError, OSError, subprocess.CalledProcessError) as exc:
            argv = [str(WRAPPER), "run"]
            lines.append(f"WARNING: no engine app ({exc}). The engine runs without it, and macOS "
                         "Local Network privacy will block its pushes to other machines.")
        args = "".join(f"<string>{escape(a)}</string>" for a in argv)
        path.write_text(LAUNCHD.format(label=LAUNCHD_LABEL, args=args,
                                       path=escape(os.environ.get("PATH", "/usr/bin:/bin")), log=escape(str(log))))
        lines.insert(0, f"launch agent written: {path}")
        if enable:
            _launchd_reload(path)
            lines.append(f"loaded: launchctl print {_launchd_domain()}/{LAUNCHD_LABEL} · log {log}")
            if cfg.push_url:
                lines.append(_check_push(cfg))
        else:
            lines.append(f"start with: launchctl bootstrap {_launchd_domain()} {path}")
        return "\n".join(lines)
    path.write_text(SERVICE.format(exe=WRAPPER))
    lines = [f"unit written: {path}"]
    if enable:
        subprocess.run(["systemctl", "--user", "daemon-reload"], check=True)
        subprocess.run(["systemctl", "--user", "enable", "--now", "devmonitor.service"], check=True)
        lines.append("enabled and started: systemctl --user status devmonitor")
    else:
        lines.append("start with: systemctl --user daemon-reload && systemctl --user enable --now devmonitor")
    return "\n".join(lines)


def _launchd_reload(path: Path) -> None:
    """bootout, then bootstrap; launchd needs a moment to unload, so retry exit 5."""
    import time

    subprocess.run(["launchctl", "bootout", f"{_launchd_domain()}/{LAUNCHD_LABEL}"], check=False,
                   capture_output=True)
    for attempt in range(10):
        r = subprocess.run(["launchctl", "bootstrap", _launchd_domain(), str(path)], capture_output=True,
                           text=True)
        if r.returncode == 0:
            return
        time.sleep(0.5 + attempt * 0.5)
    raise RuntimeError(f"launchctl bootstrap failed (exit {r.returncode}): {r.stderr.strip()}")


def _check_push(cfg, wait: float = 20.0) -> str:
    """After starting the launchd engine: did its first push get through?"""
    import time

    from devmonitor import macos
    from devmonitor.engine import heartbeat_path

    deadline = time.monotonic() + wait
    while time.monotonic() < deadline:
        time.sleep(2)
        beat = store.read_json(heartbeat_path(cfg)) or {}
        if "push_error" not in beat:
            continue
        err = beat.get("push_error")
        if not err:
            return f"push to {cfg.push_url}: ok"
        if macos.blocked_by_local_network(err):
            return "PUSH BLOCKED: " + macos.LOCAL_NETWORK_HINT
        return f"push to {cfg.push_url} failed: {err}"
    return "push not confirmed yet: check `devmonitor status` and the engine log"


def restart_hint() -> str:
    if is_macos():
        return f"launchctl kickstart -k {_launchd_domain()}/{LAUNCHD_LABEL}"
    return "systemctl --user restart devmonitor"


def uninstall_service() -> str:
    path = service_path()
    if is_macos():
        subprocess.run(["launchctl", "bootout", f"{_launchd_domain()}/{LAUNCHD_LABEL}"], check=False,
                       capture_output=True)
        path.unlink(missing_ok=True)
        return f"launch agent removed: {path}"
    subprocess.run(["systemctl", "--user", "disable", "--now", "devmonitor.service"], check=False)
    path.unlink(missing_ok=True)
    subprocess.run(["systemctl", "--user", "daemon-reload"], check=False)
    return f"service removed: {path}"
