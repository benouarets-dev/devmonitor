"""Configuration: defaults, ~/.config/devmonitor/config.toml, environment."""

from __future__ import annotations

import os
from pathlib import Path


def _xdg(var: str, fallback: str) -> Path:
    value = os.environ.get(var)
    return Path(value) if value else Path.home() / fallback


CONFIG_FILE = _xdg("XDG_CONFIG_HOME", ".config") / "devmonitor" / "config.toml"


class Config:
    """Settings; a plain class (no dataclasses import) to keep the hook's startup small."""

    def __init__(
        self,
        tasks_dir: Path,
        state_dir: Path,
        interval: float = 2.0,
        quiet_after: float = 10 * 60,
        stale_after: float = 6 * 3600,
        keep_ended: float = 15 * 60,
        keep_agents: float = 60 * 60,
        prefix: str = "claude-",
        claude_sessions_dir: Path | None = None,
        registry_sessions: bool = True,
        project_roots: list | None = None,
        sync_interval: float = 30.0,
    ):
        # Folder the dashboard reads (opngw-dashboard/data/tasks.d).
        self.tasks_dir = tasks_dir
        # Folder for per-session state, locks, usage offsets, engine heartbeat, hook log.
        self.state_dir = state_dir
        # Engine tick in seconds.
        self.interval = interval
        # A working session without any event for this long gets a "quiet" note.
        self.quiet_after = quiet_after
        # Sessions without any event for this long are removed from the dashboard.
        self.stale_after = stale_after
        # Ended sessions stay visible (as done) for this long.
        self.keep_ended = keep_ended
        # Finished subagents stay listed for this long.
        self.keep_agents = keep_agents
        # File name prefix of generated task files; only these are ever deleted.
        self.prefix = prefix
        # Claude Code's live session registry (names, status).
        self.claude_sessions_dir = claude_sessions_dir or Path.home() / ".claude" / "sessions"
        # Show live sessions from the registry that have no hook state yet.
        self.registry_sessions = registry_sessions
        # Roots whose git repos (and all their worktrees) get per-project hooks kept in
        # place by the engine. Empty list: no auto sync.
        self.project_roots = [Path.home() / "Projects"] if project_roots is None else project_roots
        # Seconds between hook syncs.
        self.sync_interval = sync_interval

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
