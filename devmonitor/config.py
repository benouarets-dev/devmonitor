"""Configuration: defaults, ~/.config/devmonitor/config.toml, environment."""

from __future__ import annotations

import os
from dataclasses import dataclass
from pathlib import Path


def _xdg(var: str, fallback: str) -> Path:
    value = os.environ.get(var)
    return Path(value) if value else Path.home() / fallback


CONFIG_FILE = _xdg("XDG_CONFIG_HOME", ".config") / "devmonitor" / "config.toml"


@dataclass
class Config:
    # Folder the dashboard reads (opngw-dashboard/data/tasks.d).
    tasks_dir: Path
    # Folder for per-session state, locks, engine heartbeat and hook log.
    state_dir: Path
    # Engine tick in seconds.
    interval: float = 2.0
    # A working session without any event for this long gets a "quiet" note.
    quiet_after: float = 10 * 60
    # Sessions without any event for this long are removed from the dashboard.
    stale_after: float = 6 * 3600
    # Ended sessions stay visible (as done) for this long.
    keep_ended: float = 15 * 60
    # Finished subagents stay listed for this long.
    keep_agents: float = 60 * 60
    # File name prefix of generated task files; only these are ever deleted.
    prefix: str = "claude-"
    # Claude Code's live session registry (names, status).
    claude_sessions_dir: Path = Path.home() / ".claude" / "sessions"
    # Show live sessions from the registry that have no hook state yet.
    registry_sessions: bool = True
    # Roots whose git repos (and all their worktrees, e.g. Orca workspaces) get
    # per-project hooks kept in place by the engine. Empty list: no auto sync.
    project_roots: list = None  # type: ignore[assignment]
    # Seconds between hook syncs.
    sync_interval: float = 30.0

    def __post_init__(self):
        if self.project_roots is None:
            self.project_roots = [Path.home() / "Projects"]

    @property
    def sessions_dir(self) -> Path:
        return self.state_dir / "sessions"


def load() -> Config:
    tasks_dir = Path.home() / "Projects" / "opngw-dashboard" / "data" / "tasks.d"
    state_dir = _xdg("XDG_STATE_HOME", ".local/state") / "devmonitor"
    cfg = Config(tasks_dir=tasks_dir, state_dir=state_dir)

    path = Path(os.environ.get("DEVMONITOR_CONFIG", CONFIG_FILE))
    if path.is_file():
        import tomllib  # only loaded when a config file exists (keeps hooks fast)

        data = tomllib.loads(path.read_text())
        if "tasks_dir" in data:
            cfg.tasks_dir = Path(data["tasks_dir"]).expanduser()
        if "state_dir" in data:
            cfg.state_dir = Path(data["state_dir"]).expanduser()
        if "interval" in data:
            cfg.interval = float(data["interval"])
        if "quiet_after_min" in data:
            cfg.quiet_after = float(data["quiet_after_min"]) * 60
        if "stale_after_h" in data:
            cfg.stale_after = float(data["stale_after_h"]) * 3600
        if "keep_ended_min" in data:
            cfg.keep_ended = float(data["keep_ended_min"]) * 60
        if "keep_agents_min" in data:
            cfg.keep_agents = float(data["keep_agents_min"]) * 60
        if "claude_sessions_dir" in data:
            cfg.claude_sessions_dir = Path(data["claude_sessions_dir"]).expanduser()
        if "registry_sessions" in data:
            cfg.registry_sessions = bool(data["registry_sessions"])
        if "project_roots" in data:
            cfg.project_roots = [Path(p).expanduser() for p in data["project_roots"]]
        if "sync_interval" in data:
            cfg.sync_interval = float(data["sync_interval"])
        if "prefix" in data:
            cfg.prefix = str(data["prefix"])

    if v := os.environ.get("DEVMONITOR_TASKS_DIR"):
        cfg.tasks_dir = Path(v).expanduser()
    if v := os.environ.get("DEVMONITOR_STATE_DIR"):
        cfg.state_dir = Path(v).expanduser()
    if v := os.environ.get("DEVMONITOR_CLAUDE_SESSIONS"):
        cfg.claude_sessions_dir = Path(v).expanduser()
    return cfg
