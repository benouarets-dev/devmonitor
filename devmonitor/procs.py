"""Running coding agents found by process scan, for agents without an adapter.

The engine scans every PROC_EVERY seconds and shows each agent process that no
adapter reports as a minimal session ("source": "process"). Claude Code is left
out: its own registry already covers it.

Signatures are a table: an agent matches when the basename of the executable, or
of the script an interpreter (node, bun, python, deno) runs, is one of `names`, or
when the real path of that script contains one of `paths`. Only the topmost
matching process of a tree counts (a node wrapper and its native child are one
agent). Electron helpers (`--type=`) never count.

Linux reads /proc; macOS uses `ps` and `lsof` for the working directory.
"""

from __future__ import annotations

import os
import sys
from pathlib import Path

INTERPRETERS = {"node", "bun", "deno", "python", "python3", "uv", "npx", "tsx"}

# agent -> names (basenames of executable or script), paths (substrings of the script's real path)
SIGNATURES: dict[str, dict] = {
    "codex": {"names": {"codex"}, "paths": {"/@openai/codex/"}},
    "pi": {"names": set(), "paths": {"pi-coding-agent"}},
    "hermes": {"names": {"hermes", "hermes-agent"}, "paths": {"/hermes-agent/", "/hermes_agent/"}},
    "antigravity": {"names": {"antigravity", "Antigravity"}, "paths": {"/Antigravity.app/"}},
    "gemini": {"names": {"gemini"}, "paths": {"/@google/gemini-cli/"}},
    "opencode": {"names": {"opencode"}, "paths": {"/opencode-ai/"}},
    "aider": {"names": {"aider"}, "paths": set()},
    "cursor": {"names": {"cursor-agent"}, "paths": set()},
    "amp": {"names": {"amp"}, "paths": {"/@sourcegraph/amp/"}},
    "qwen": {"names": {"qwen"}, "paths": {"/@qwen-code/"}},
    "crush": {"names": {"crush"}, "paths": set()},
    "droid": {"names": {"droid"}, "paths": {"/@factory/"}},
    "kiro": {"names": {"kiro-cli"}, "paths": set()},
}


def _base(arg: str) -> str:
    return os.path.basename(arg).removesuffix(".exe")


def _script(argv: list[str]) -> str | None:
    """The script or module an interpreter runs, if argv[0] is an interpreter."""
    exe = _base(argv[0]).split(".")[0] if argv else ""
    if exe.rstrip("0123456789.") not in INTERPRETERS and exe not in INTERPRETERS:
        return None
    args = argv[1:]
    for i, a in enumerate(args):
        if a == "-m" and i + 1 < len(args):
            return args[i + 1]
        if a in ("run", "x", "exec") and exe in ("uv", "bun", "npx"):
            continue
        if not a.startswith("-"):
            return a
    return None


def classify(argv: list[str]) -> str | None:
    """The agent a command line belongs to, or None."""
    if not argv or any(a.startswith("--type=") for a in argv[1:]):
        return None
    candidates = [argv[0]]
    script = _script(argv)
    if script:
        candidates = [script]
    for cand in candidates:
        name = _base(cand)
        try:
            real = os.path.realpath(cand) if os.sep in cand else cand
        except OSError:
            real = cand
        for agent, sig in SIGNATURES.items():
            if name in sig["names"] or _base(real) in sig["names"]:
                return agent
            if any(p in real or p in cand for p in sig["paths"]):
                return agent
    return None


def _linux() -> list[dict]:
    out = []
    for d in os.listdir("/proc"):
        if not d.isdigit():
            continue
        try:
            with open(f"/proc/{d}/cmdline", "rb") as fh:
                argv = [a.decode(errors="replace") for a in fh.read().split(b"\0") if a]
            with open(f"/proc/{d}/stat") as fh:
                ppid = int(fh.read().rsplit(")", 1)[1].split()[1])
        except (OSError, ValueError, IndexError):
            continue
        out.append({"pid": int(d), "ppid": ppid, "argv": argv})
    return out


def _cwd_linux(pid: int) -> str | None:
    try:
        return os.readlink(f"/proc/{pid}/cwd")
    except OSError:
        return None


def _ps() -> list[dict]:
    import shlex
    import subprocess

    try:
        text = subprocess.run(["ps", "-axo", "pid=,ppid=,args="], capture_output=True, text=True,
                              timeout=10).stdout
    except (OSError, subprocess.SubprocessError):
        return []
    out = []
    for line in text.splitlines():
        parts = line.split(None, 2)
        if len(parts) < 3:
            continue
        try:
            argv = shlex.split(parts[2])
        except ValueError:
            argv = parts[2].split()
        out.append({"pid": int(parts[0]), "ppid": int(parts[1]), "argv": argv})
    return out


def _cwd_lsof(pid: int) -> str | None:
    import subprocess

    try:
        text = subprocess.run(["lsof", "-a", "-p", str(pid), "-d", "cwd", "-Fn"], capture_output=True,
                              text=True, timeout=5).stdout
    except (OSError, subprocess.SubprocessError):
        return None
    return next((line[1:] for line in text.splitlines() if line.startswith("n")), None)


def scan(table: list[dict] | None = None, cwd_of=None) -> list[dict]:
    """[{pid, agent, cwd}] for the topmost process of each running agent."""
    if table is None:
        table = _linux() if Path("/proc/self/cmdline").exists() else _ps()
        cwd_of = _cwd_linux if sys.platform.startswith("linux") else _cwd_lsof
    by_pid = {p["pid"]: p for p in table}
    agent_of = {p["pid"]: classify(p["argv"]) for p in table}
    out = []
    for p in table:
        agent = agent_of[p["pid"]]
        if not agent:
            continue
        parent, seen, nested = p["ppid"], 0, False
        while parent in by_pid and seen < 50:
            if agent_of.get(parent) == agent:
                nested = True
                break
            parent, seen = by_pid[parent]["ppid"], seen + 1
        if not nested:
            out.append({"pid": p["pid"], "agent": agent, "cwd": cwd_of(p["pid"]) if cwd_of else None})
    return out
