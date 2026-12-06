import json
import os
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO))

from devmonitor import engine, install, store  # noqa: E402
from devmonitor.config import Config  # noqa: E402
from devmonitor.events import apply_event, describe_tool  # noqa: E402
from devmonitor.render import render_session  # noqa: E402

T0 = datetime.fromisoformat("2026-12-07T10:00:00+01:00")


def iso(minutes: float = 0) -> str:
    return (T0 + timedelta(minutes=minutes)).isoformat(timespec="seconds")


def ev(name, **kw):
    return {"session_id": "abcdef1234", "cwd": str(REPO), "hook_event_name": name, **kw}


class TempCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        root = Path(self.tmp.name)
        self.cfg = Config(tasks_dir=root / "tasks.d", state_dir=root / "state")

    def tearDown(self):
        self.tmp.cleanup()


class EventTests(unittest.TestCase):
    def test_turn_lifecycle(self):
        cfg = Config(tasks_dir=Path("/x"), state_dir=Path("/y"))
        s = {"session_id": "abcdef1234"}
        apply_event(s, ev("SessionStart", source="startup"), iso(0))
        self.assertEqual(s["project"], "devmonitor")
        apply_event(s, ev("UserPromptSubmit", prompt="Fix the build\nmore"), iso(1))
        apply_event(s, ev("PreToolUse", tool_name="Bash", tool_input={"command": "cargo test"}), iso(2))
        out = render_session(cfg, s, T0 + timedelta(minutes=3))
        main = out["tasks"][0]
        self.assertEqual(main["title"], "Fix the build")
        self.assertEqual(main["state"], "running")
        self.assertIn("Bash: cargo test", main["note"])
        self.assertEqual(out["owner"], "devmonitor · abcdef12")

        apply_event(s, ev("PermissionRequest", tool_name="Bash", tool_input={"command": "rm x"}), iso(4))
        self.assertEqual(render_session(cfg, s, T0)["tasks"][0]["state"], "blocked")
        apply_event(s, ev("PostToolUse", tool_name="Bash", tool_input={}), iso(5))
        self.assertEqual(s["phase"], "working")
        apply_event(s, ev("Stop"), iso(6))
        self.assertEqual(render_session(cfg, s, T0)["tasks"][0]["state"], "done")

    def test_quiet_note(self):
        cfg = Config(tasks_dir=Path("/x"), state_dir=Path("/y"))
        s = {"session_id": "abcdef1234"}
        apply_event(s, ev("UserPromptSubmit", prompt="long build"), iso(0))
        note = render_session(cfg, s, T0 + timedelta(minutes=25))["tasks"][0]["note"]
        self.assertIn("no event for 25 min", note)

    def test_todos_and_task_tools(self):
        cfg = Config(tasks_dir=Path("/x"), state_dir=Path("/y"))
        s = {"session_id": "abcdef1234"}
        todos = [
            {"content": "Write tests", "status": "completed", "activeForm": "Writing tests"},
            {"content": "Ship it", "status": "in_progress", "activeForm": "Shipping it"},
            {"content": "Tell user", "status": "pending", "activeForm": "Telling"},
        ]
        apply_event(s, ev("PostToolUse", tool_name="TodoWrite", tool_input={"todos": todos}), iso(0))
        apply_event(
            s,
            ev("PostToolUse", tool_name="TaskCreate", tool_input={"subject": "Gate"},
               tool_response={"task": {"id": "7", "subject": "Gate"}}),
            iso(1),
        )
        apply_event(s, ev("PostToolUse", tool_name="TaskUpdate", tool_input={"taskId": "7", "status": "in_progress"}), iso(2))
        tasks = render_session(cfg, s, T0)["tasks"][1:]
        self.assertEqual([(t["title"], t["state"]) for t in tasks], [
            ("Write tests", "done"), ("Ship it", "running"), ("Tell user", "queued"), ("Gate", "running"),
        ])
        self.assertEqual(tasks[1]["note"], "Shipping it")
        apply_event(s, ev("PostToolUse", tool_name="TaskUpdate", tool_input={"taskId": "7", "status": "deleted"}), iso(3))
        self.assertNotIn("7", s["tasks"])

    def test_subagents(self):
        cfg = Config(tasks_dir=Path("/x"), state_dir=Path("/y"))
        s = {"session_id": "abcdef1234"}
        apply_event(s, ev("PreToolUse", tool_name="Agent",
                          tool_input={"description": "Search repos", "subagent_type": "Explore"}), iso(0))
        apply_event(s, ev("SubagentStart", agent_id="a1", agent_type="Explore"), iso(1))
        apply_event(s, ev("PreToolUse", agent_id="a1", tool_name="Grep", tool_input={"pattern": "foo"}), iso(2))
        agent = render_session(cfg, s, T0)["tasks"][1]
        self.assertEqual(agent["title"], "Agent: Search repos")
        self.assertEqual(agent["state"], "running")
        self.assertIn("Grep foo", agent["note"])
        apply_event(s, ev("SubagentStop", agent_id="a1", agent_type="Explore"), iso(3))
        self.assertEqual(render_session(cfg, s, T0 + timedelta(minutes=5))["tasks"][1]["state"], "done")
        # Finished agents drop out after keep_agents.
        self.assertEqual(len(render_session(cfg, s, T0 + timedelta(hours=3))["tasks"]), 1)

    def test_describe_tool(self):
        self.assertEqual(describe_tool("mcp__github__create_pr", {}), "github: create_pr")
        self.assertEqual(describe_tool("Edit", {"file_path": "/a/b/c.py"}, "/a"), "Edit b/c.py")


class EngineTests(TempCase):
    def _session(self, sid, **fields):
        with store.edit_session(self.cfg, sid) as s:
            s.update({"project": "opngw", "phase": "working", "last_event": iso(0), "started": iso(0), **fields})

    def test_tick_writes_and_expires(self):
        self._session("live0001")
        self._session("ended001", phase="ended", ended=iso(0))
        self._session("stale001", phase="idle", last_event=iso(-60 * 24))
        stats = engine.tick(self.cfg, T0 + timedelta(minutes=30))
        self.assertEqual(stats["sessions"], 1)
        self.assertEqual(stats["removed"], 2)
        files = sorted(p.name for p in self.cfg.tasks_dir.iterdir())
        self.assertEqual(files, ["claude-opngw-live0001.json"])
        # Second pass with same clock changes nothing.
        self.assertEqual(engine.tick(self.cfg, T0 + timedelta(minutes=30))["written"], 0)

    def test_orphans_only_own_files(self):
        self.cfg.tasks_dir.mkdir(parents=True)
        store.write_json(self.cfg.tasks_dir / "claude-x-dead.json", {"generator": "devmonitor", "tasks": []})
        store.write_json(self.cfg.tasks_dir / "claude-manual.json", {"owner": "me", "tasks": []})
        store.write_json(self.cfg.tasks_dir / "opngw-1e.json", {"owner": "x", "tasks": []})
        engine.tick(self.cfg, T0)
        self.assertEqual(sorted(p.name for p in self.cfg.tasks_dir.iterdir()), ["claude-manual.json", "opngw-1e.json"])


class InstallTests(TempCase):
    def test_merge_keeps_foreign_hooks(self):
        settings = {"theme": "dark", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "other"}]}]}}
        install.merge_hooks(settings, "/r/bin/devmonitor hook")
        install.merge_hooks(settings, "/r/bin/devmonitor hook")  # idempotent
        self.assertEqual(len(settings["hooks"]["Stop"]), 2)
        self.assertEqual(len(settings["hooks"]["PreToolUse"]), 1)
        install.strip_hooks(settings)
        self.assertEqual(settings, {"theme": "dark", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "other"}]}]}})

    def test_install_hooks_file_with_backup(self):
        path = Path(self.tmp.name) / "settings.json"
        path.write_text(json.dumps({"theme": "x"}))
        install.install_hooks(path, "/r/bin/devmonitor hook")
        data = json.loads(path.read_text())
        self.assertEqual(set(data["hooks"]), set(install.HOOK_EVENTS))
        self.assertTrue((Path(self.tmp.name) / "settings.json.devmonitor-bak").exists())


class CliTests(TempCase):
    def _run(self, *args, stdin=""):
        env = {**os.environ, "DEVMONITOR_TASKS_DIR": str(self.cfg.tasks_dir),
               "DEVMONITOR_STATE_DIR": str(self.cfg.state_dir), "DEVMONITOR_CONFIG": "/nonexistent"}
        return subprocess.run([str(REPO / "bin" / "devmonitor"), *args], input=stdin, env=env,
                              capture_output=True, text=True, check=True)

    def test_hook_end_to_end(self):
        r = self._run("hook", stdin=json.dumps(ev("UserPromptSubmit", prompt="hello")))
        self.assertEqual(r.stdout, "")
        out = json.loads((self.cfg.tasks_dir / "claude-devmonitor-abcdef12.json").read_text())
        self.assertEqual(out["tasks"][0]["state"], "running")

    def test_hook_never_fails(self):
        r = self._run("hook", stdin="{not json")
        self.assertEqual(r.returncode, 0)
        self.assertTrue((self.cfg.state_dir / "hook.log").exists())

    def test_manual_task(self):
        self._run("task", "opngw-1e", "M18 batch", "running", "gate")
        self._run("task", "opngw-1e", "M18 batch", "done")
        data = json.loads((self.cfg.tasks_dir / "opngw-1e.json").read_text())
        self.assertEqual(data["tasks"][0]["state"], "done")
        self.assertEqual(data["tasks"][0]["note"], "gate")


if __name__ == "__main__":
    unittest.main()
