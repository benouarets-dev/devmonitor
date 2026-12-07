"""Generates the golden files for the Go port of events/render/usage/agents.

Run once from the repo root: python3 -P internal/render/testdata/gen_golden.py

Each case feeds event sequences through the Python apply_event and render functions with a
fixed clock, TZ=UTC and HOME=/home/golden, and writes golden_<case>.json with the inputs and
the expected outputs. The Go test replays the inputs and compares semantically.
"""

from __future__ import annotations

import json
import os
import sys
import tempfile
import time
from datetime import datetime, timedelta
from pathlib import Path

os.environ["TZ"] = "UTC"
time.tzset()
os.environ["HOME"] = "/home/golden"

REPO = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(REPO))

from devmonitor import agents, usage  # noqa: E402
from devmonitor.config import Config  # noqa: E402
from devmonitor.events import apply_event, prune_agents  # noqa: E402
from devmonitor.render import (  # noqa: E402
    process_session,
    registry_session,
    render_process_session,
    render_registry_session,
    render_session,
)

OUT = Path(__file__).resolve().parent
T0 = datetime.fromisoformat("2026-12-07T10:00:00+01:00")
MS0 = 1_800_000_000_000
CWD = "/nonexistent-golden/work/proj"
SID = "abcdef1234"
HOST = "golden-host"


def iso(minutes: float = 0) -> str:
    return (T0 + timedelta(minutes=minutes)).isoformat(timespec="seconds")


def ev(name, **kw):
    return {"session_id": SID, "cwd": CWD, "hook_event_name": name, **kw}


def step(event, minutes, ms=None):
    return {"event": event, "now": iso(minutes), "now_ms": MS0 + int(minutes * 60_000) if ms is None else ms}


def cfg_for(state_dir: Path) -> Config:
    return Config(tasks_dir=state_dir / "tasks.d", state_dir=state_dir, host=HOST,
                  quiet_after=600, keep_agents=3600)


def run_events(name, steps, renders, session=None, prune=None, transcripts=None, every=1):
    """steps: [{event, now, now_ms}]; renders: minutes offsets for final renders."""
    with tempfile.TemporaryDirectory() as tmp:
        state = Path(tmp)
        cfg = cfg_for(state)
        s = json.loads(json.dumps(session or {"session_id": SID}))
        after = []
        for i, st in enumerate(steps):
            apply_event(s, json.loads(json.dumps(st["event"])), st["now"], st["now_ms"])
            if i % every and i != len(steps) - 1:
                continue
            now = datetime.fromisoformat(st["now"])
            after.append({"step": i, "session": json.loads(json.dumps(s)), "render": render_session(cfg, s, now)})
        files = {}
        if transcripts:
            for rel, text in transcripts.items():
                p = state / "tx" / rel
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_text(text)
            s_tx = json.loads(json.dumps(s).replace("{TMP}", str(state / "tx")))
            u = usage.update(cfg, s_tx)
            files["usage_summary"] = usage.summary(u)
        final = []
        for m in renders:
            final.append({"now": iso(m), "render": render_session(cfg, s, T0 + timedelta(minutes=m))})
        pruned = None
        if prune is not None:
            pruned = {"now": iso(prune), "dropped": sorted(prune_agents(s, T0 + timedelta(minutes=prune), 24 * 3600)),
                      "session": json.loads(json.dumps(s))}
    data = {
        "kind": "events",
        "initial": session or {"session_id": SID},
        "steps": steps,
        "after": after,
        "renders": final,
        "prune": pruned,
        "transcripts": transcripts,
        "usage_summary": files.get("usage_summary"),
    }
    write(name, data)


def write(name, data):
    (OUT / f"golden_{name}.json").write_text(json.dumps(data, indent=1, ensure_ascii=False) + "\n")


def line(mid, model, inp, out, cache_read=0):
    return json.dumps({"type": "assistant", "message": {
        "id": mid, "model": model,
        "usage": {"input_tokens": inp, "output_tokens": out, "cache_read_input_tokens": cache_read,
                  "cache_creation_input_tokens": 0}}}) + "\n"


def main():
    for p in OUT.glob("golden_*.json"):
        p.unlink()

    run_events("turns", [
        step(ev("SessionStart", source="startup", session_name="", transcript_path="/x/t.jsonl"), 0),
        step(ev("UserPromptSubmit", prompt="Fix the build\nmore"), 1),
        step(ev("PreToolUse", tool_name="Bash", tool_use_id="b1",
                tool_input={"command": "cargo test --token SECRET", "description": "Run cargo test"}), 2),
        step(ev("PermissionRequest", tool_name="Bash", tool_input={"command": "rm SECRET"}), 4),
        step(ev("PostToolUse", tool_name="Bash", tool_use_id="b1", tool_input={}), 5),
        step(ev("Notification", notification_type="permission_prompt", message="Claude needs your permission"), 6),
        step(ev("Notification", notification_type="other", message="needs permission for x"), 6.5),
        step(ev("Notification", notification_type="idle_prompt", message="idle"), 7),
        step(ev("UserPromptSubmit", prompt="second   prompt"), 8),
        step(ev("PreToolUse", tool_name="Read", tool_use_id="r1",
                tool_input={"file_path": CWD + "/src/main.rs"}), 9),
        step(ev("PreToolUse", tool_name="Edit", tool_use_id="e1",
                tool_input={"file_path": "/home/golden/notes/x.md", "new_string": "SECRET"}), 9.5),
        step(ev("PreToolUse", tool_name="mcp__github__create_pr", tool_use_id="m1", tool_input={"body": "SECRET"}), 10),
        step(ev("PostToolUseFailure", tool_name="mcp__github__create_pr", tool_use_id="m1", is_interrupt=True,
                tool_input={}, error="SECRET"), 10.5),
        step(ev("PreToolUse", tool_name="Grep", tool_use_id="g1", tool_input={"pattern": "fn  main\n(x)"}), 11),
        step(ev("PostToolUseFailure", tool_name="Grep", tool_use_id="g1", tool_input={"pattern": "fn main"}), 11.2),
        step(ev("PreToolUse", tool_name="Glob", tool_input={"pattern": "**/*.go"}), 12),
        step(ev("PostToolUse", tool_name="Glob", tool_input={}), 12.5),
        step(ev("StopFailure", error="overloaded " * 20), 13),
        step(ev("UserPromptSubmit", prompt="third"), 14),
        step(ev("SessionEnd", reason="logout"), 15),
    ], renders=[15, 16, 60, 60 * 30])

    run_events("quiet", [
        step(ev("UserPromptSubmit", prompt="long build"), 0),
        step(ev("PreToolUse", tool_name="WebFetch", tool_use_id="w1", tool_input={"url": "https://x/?k=SECRET"}), 1),
    ], renders=[1, 12, 25, 200, 60 * 26])

    todos = [
        {"content": "Write tests", "status": "completed", "activeForm": "Writing tests"},
        {"content": "Ship it", "status": "in_progress", "activeForm": "Shipping it"},
        {"content": "Tell user", "status": "pending", "activeForm": "Telling"},
        "junk",
    ]
    todos2 = [
        {"content": "Write tests", "status": "completed", "activeForm": "Writing tests"},
        {"content": "Ship it", "status": "completed", "activeForm": "Shipping it"},
        {"content": "Tell user", "status": "in_progress", "activeForm": "Telling the user"},
        {"content": "Same", "status": "in_progress"},
    ]
    run_events("todos", [
        step(ev("PostToolUse", tool_name="TodoWrite", tool_input={"todos": todos}), 0),
        step(ev("PostToolUse", tool_name="TaskCreate", tool_input={"subject": "Gate", "activeForm": "Gating"},
                tool_response={"task": {"id": "7", "subject": "Gate"}}), 1),
        step(ev("PostToolUse", tool_name="TaskUpdate", tool_input={"taskId": "7", "status": "in_progress"}), 2),
        step(ev("PostToolUse", tool_name="TaskCreate", tool_input={"description": "Docs"},
                tool_response="Task #8 created successfully"), 3),
        step(ev("PostToolUse", tool_name="TaskCreate", tool_input={"subject": "Json"},
                tool_response='{"taskId": 9}'), 3.5),
        step(ev("PostToolUse", tool_name="TaskCreate", tool_input={"subject": "Word"},
                tool_response="created task 12 now"), 3.7),
        step(ev("PostToolUse", tool_name="TaskUpdate", tool_input={"taskId": "15", "status": "completed",
                                                                  "subject": "Late one"}), 4),
        step(ev("PostToolUse", tool_name="TodoWrite", tool_input={"todos": todos2}), 5),
        step(ev("PostToolUse", tool_name="TaskUpdate", tool_input={"taskId": "8", "status": "deleted"}), 6),
        step(ev("PostToolUse", tool_name="TaskUpdate", tool_input={"id": 9, "status": "in_progress",
                                                                  "activeForm": "Jsoning"}), 7),
    ], renders=[8])

    run_events("subagents", [
        step(ev("UserPromptSubmit", prompt="research"), 0),
        step(ev("PreToolUse", tool_name="Agent", tool_use_id="ag1",
                tool_input={"description": "Search repos", "subagent_type": "Explore", "model": "haiku"}), 1),
        step(ev("PreToolUse", tool_name="Task", tool_use_id="ag2",
                tool_input={"description": "Research hooks", "subagent_type": "general-purpose"}), 1.5),
        step(ev("SubagentStart", agent_id="a1", agent_type="Explore"), 2),
        step(ev("PreToolUse", agent_id="a1", tool_name="Grep", tool_use_id="g1", tool_input={"pattern": "foo"}), 3),
        step(ev("PostToolUse", agent_id="a1", tool_name="Grep", tool_use_id="g1", tool_input={}), 3.5),
        step(ev("PreToolUse", agent_id="a1", tool_name="Agent", tool_use_id="ag3",
                tool_input={"description": "inner"}), 3.7),
        step(ev("SubagentStop", agent_id="a2", agent_type="general-purpose", model="sonnet",
                agent_transcript_path="/x/a2.jsonl"), 5, MS0 + 5 * 60_000),
        step(ev("SubagentStart", agent_id="a2", agent_type="general-purpose"), 4, MS0 + 4 * 60_000),
        step(ev("SubagentStart", agent_id="a3"), 5.5),
        step(ev("SubagentStop", agent_id="p1", agent_type=""), 6),
        step(ev("SubagentStop", agent_id="a1", agent_type="Explore"), 7),
        step(ev("SubagentStop", agent_id="a4", agent_type="Plan"), 8),
        step(ev("SessionEnd", reason="exit"), 9),
    ], renders=[9, 30, 80, 60 * 5], prune=60 * 30)

    run_events("out_of_order", [
        step(ev("UserPromptSubmit", prompt="go"), 0, 1000),
        step(ev("PostToolUse", tool_name="Read", tool_use_id="r1", tool_input={}), 0, 1500),
        step(ev("PreToolUse", tool_name="Read", tool_use_id="r1", tool_input={"file_path": "/x"}), 0, 1200),
        step(ev("PostToolUseFailure", tool_name="Bash", tool_use_id="b2", tool_input={}), 0, 1600),
        step(ev("PreToolUse", tool_name="Bash", tool_use_id="b2", tool_input={"description": "x"}), 0, 1550),
        step(ev("Stop"), 1, 2000),
        step(ev("PreToolUse", tool_name="Bash", tool_use_id="b9", tool_input={"description": "late"}), 1, 1900),
        step(ev("UserPromptSubmit", prompt="again"), 2, 3000),
        step(ev("PreToolUse", tool_name="Read", tool_use_id="r2", tool_input={}), 2, 3200),
        step(ev("PermissionRequest", tool_name="Read", tool_input={}), 2, 3100),
        step(ev("PostToolUse", tool_name="Read", tool_input={}), 2, 3300),
    ], renders=[3])

    run_events("capped", [
        step(ev("PreToolUse", tool_name="Grep", tool_use_id=f"g{i}", tool_input={"pattern": f"p{i}"}), 0, i)
        for i in range(15)
    ] + [step(ev("PostToolUse", tool_name="Grep", tool_use_id=f"x{i}", tool_input={}), 0, 100 + i) for i in range(25)]
      + [step(ev("UserPromptSubmit", prompt=f"p{i}"), i / 10, 200 + i) for i in range(55)],
      renders=[10], every=30)

    cross = ('<cross-session-message from="uds:/run/x.sock" from-name="devmonitor" from-mode="bypass">\n'
             "devmonitor is live: hooks are in.\nmore</cross-session-message>")
    cmd = ("<command-name>rename</command-name>\n<command-message>rename</command-message>\n"
           "<command-args>devmonitor\nsecond</command-args>")
    note = ('<task-notification> <task-id>bi567qaf3</task-id> <status>failed</status> '
            '<summary>Background command "Push rebased branch" failed with exit code 1</summary>'
            '</task-notification>')
    prompts = [cross, cmd, note, "<task-notification><task-id>x1</task-id></task-notification>",
               "<task-notification><status>done</status><summary>plain summary\nline</summary>",
               "<system-reminder>ctx\nlines</system-reminder>\n\nFix the <b>build</b>",
               '<cross-session-message from="a">\n<system-reminder>x</system-reminder></cross-session-message>',
               "<cross-session-message>body only\n", "x" * 300, "  \n\n  spaced   out\ttext  ", "a < b",
               "<local-command-stdout>out</local-command-stdout>", ""]
    run_events("prompts", [step(ev("UserPromptSubmit", prompt=p), i) for i, p in enumerate(prompts)],
               renders=[20])

    run_events("named", [
        step(ev("UserPromptSubmit", prompt="hi", session_name="my-session"), 0),
        step(ev("Stop"), 1),
    ], renders=[2], session={"session_id": SID, "tools": 3, "agent": "codex", "source_kind": None})

    tx = {
        "sess.jsonl": line("m1", "opus", 10, 5) + line("m1", "opus", 10, 9)
        + json.dumps({"type": "user", "message": {"content": "hi"}}) + "\n"
        + line("m2", "opus", 1, 1, cache_read=100) + line("syn", "<synthetic>", 5, 5) + '{"type": "assi',
        "sess/subagents/agent-a1.jsonl": line("s1", "haiku", 3, 4),
        "a9.jsonl": line("s9", "sonnet", 0, 0),
    }
    run_events("usage", [
        step(ev("UserPromptSubmit", prompt="count", transcript_path="{TMP}/sess.jsonl"), 0),
    ], renders=[1], transcripts=tx,
       session={"session_id": SID, "agents": {"a9": {"title": "t", "state": "running", "started": iso(0),
                                                    "transcript_path": "{TMP}/a9.jsonl"}}})

    # Registry and process sessions.
    entries = [
        {"pid": 1, "sessionId": "regbusy01x", "cwd": CWD, "name": "dash", "status": "busy",
         "updatedAt": MS0, "startedAt": MS0 - 5000},
        {"pid": 1, "sessionId": "regidle02", "cwd": "", "status": "idle", "startedAt": MS0 + 1234},
        {"pid": 1, "sessionId": "regwait03", "cwd": "/", "status": "waiting"},
        {"pid": 1, "sessionId": "regodd04", "cwd": CWD + "/", "status": "shell", "updatedAt": MS0 + 999},
        {"pid": 1, "sessionId": "regnone05", "cwd": "/nonexistent-golden//a/./../b/"},
    ]
    out = []
    for e in entries:
        s = registry_session(e)
        out.append({"entry": e, "session": s, "render": render_registry_session(s, HOST)})
    write("registry", {"kind": "registry", "cases": out})

    procs = [{"pid": 4242, "agent": "pi", "cwd": CWD}, {"pid": 7, "agent": "unknownagent", "cwd": ""},
             {"pid": 8, "agent": "gemini", "cwd": "/"}]
    out = []
    for p in procs:
        s = process_session(p, T0)
        out.append({"proc": p, "now": iso(0), "session": s, "render": render_process_session(s, HOST)})
    write("process", {"kind": "process", "cases": out})

    # Neutral agent events.
    base = {"agent": "codex", "session_id": "th-1", "cwd": CWD}
    raws = [
        {**base, "event": "session_start", "name": "codex-1", "pid": 4242},
        {**base, "event": "prompt", "prompt": "Fix the parser\nmore", "model": "gpt-5"},
        {**base, "event": "tool_start", "tool": "shell", "tool_use_id": "c1", "description": "Run tests",
         "command": "curl https://secret"},
        {**base, "event": "tool_end", "tool": "shell", "tool_use_id": "c1",
         "usage": {"model": "gpt-5", "input_tokens": 10, "output_tokens": 3}},
        {**base, "event": "tool_start", "tool": "apply_patch", "tool_use_id": "c2"},
        {**base, "event": "tool_error", "tool_use_id": "c2"},
        {**base, "event": "waiting", "tool": "shell"},
        {**base, "event": "subagent_start", "subagent_id": "s1"},
        {**base, "event": "subagent_end", "subagent_id": "s1", "subagent_type": "worker"},
        {**base, "event": "turn_end", "usage": {"input_tokens": 20, "output_tokens": 0}},
        {**base, "event": "session_end"},
    ]
    with tempfile.TemporaryDirectory() as tmp:
        cfg = cfg_for(Path(tmp))
        s = {"session_id": agents.session_key("codex", "th-1")}
        after = []
        for i, raw in enumerate(raws):
            key, event, extra = agents.to_hook_event(raw)
            now = iso(i)
            apply_event(s, event, now, MS0 + i * 60_000)
            u = extra.pop("agent_usage", None)
            if u:
                s.setdefault("agent_usage", {}).update(u)
            s.update(extra)
            after.append({"key": key, "now": now, "now_ms": MS0 + i * 60_000, "event": event, "session": json.loads(json.dumps(s)),
                          "render": render_session(cfg, s, datetime.fromisoformat(now))})
    bad = [None, {}, {**base, "event": "nope"}, {**base, "agent": "claude", "event": "prompt"},
           {**base, "agent": "../x", "event": "prompt"}, {**base, "session_id": "", "event": "prompt"},
           {**base, "agent": "a" * 33, "event": "prompt"}]
    write("agents", {"kind": "agents", "raws": raws, "now_ms0": MS0, "t0": iso(0), "after": after, "bad": bad})


if __name__ == "__main__":
    main()
