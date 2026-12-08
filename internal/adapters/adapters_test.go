package adapters

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func gitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no global excludes file
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func TestCodexConvertAndUsage(t *testing.T) {
	dir := t.TempDir()
	rollout := filepath.Join(dir, "rollout.jsonl")
	os.WriteFile(rollout, []byte(`{"type": "turn_context", "payload": {"model": "gpt-5.5"}}
{"type": "event_msg", "payload": {"type": "token_count", "info": {"total_token_usage": {"input_tokens": 100, "cached_input_tokens": 40, "output_tokens": 7}}}}
`), 0o644)
	base := map[string]any{"session_id": "th-9", "cwd": "/repo", "transcript_path": rollout, "model": "gpt-5.5"}
	with := func(extra map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	evs := Convert("codex", with(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "Add tests"}))
	if len(evs) != 1 || evs[0]["event"] != "prompt" || evs[0]["prompt"] != "Add tests" || evs[0]["cwd"] != "/repo" {
		t.Fatalf("prompt %v", evs)
	}
	evs = Convert("codex", with(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
		"tool_use_id": "t1", "tool_input": map[string]any{"command": "rm -rf /x", "description": "Clean"}}))
	if evs[0]["tool"] != "Bash" || evs[0]["tool_use_id"] != "t1" || evs[0]["description"] != "Clean" {
		t.Fatalf("tool %v", evs)
	}
	if strings.Contains(jsonText(evs), "rm -rf") {
		t.Fatal("tool arguments leak")
	}
	evs = Convert("codex", with(map[string]any{"hook_event_name": "Stop"}))
	want := map[string]any{"model": "gpt-5.5", "input_tokens": int64(60), "output_tokens": int64(7),
		"cache_read_tokens": int64(40), "cache_creation_tokens": int64(0)}
	if evs[0]["event"] != "turn_end" || !reflect.DeepEqual(evs[0]["usage"], want) {
		t.Fatalf("stop %v", evs)
	}
	// The model from the payload wins over turn_context.
	if u := CodexUsage(rollout, "gpt-x"); u["model"] != "gpt-x" {
		t.Fatalf("model %v", u)
	}
	os.WriteFile(rollout, []byte(`{"type": "token_usage_record", "payload": {"model": "m2", "thread_token_usage": {"input_tokens": 5, "cache_write_input_tokens": 2}}}`+"\n"), 0o644)
	if u := CodexUsage(rollout, ""); u["model"] != "m2" || u["cache_creation_tokens"] != int64(2) {
		t.Fatalf("record %v", u)
	}
	if CodexUsage(filepath.Join(dir, "missing"), "") != nil {
		t.Fatal("usage of a missing file")
	}
}

func TestStopDelivery(t *testing.T) {
	ev := map[string]any{"agent": "codex", "event": "turn_end"}
	if !DeliversAtStop(ev, map[string]any{}) {
		t.Fatal("codex Stop delivers")
	}
	if DeliversAtStop(ev, map[string]any{"stop_hook_active": true}) {
		t.Fatal("active stop hook delivers again")
	}
	if DeliversAtStop(map[string]any{"agent": "gemini", "event": "turn_end"}, nil) {
		t.Fatal("gemini delivers")
	}
	var out map[string]string
	if err := json.Unmarshal(StopReply("hello"), &out); err != nil || out["decision"] != "block" || out["reason"] != "hello" {
		t.Fatalf("%v %v", out, err)
	}
	if StopReply("") != nil {
		t.Fatal("empty reply")
	}
}

func TestOtherPayloadShapes(t *testing.T) {
	c := Convert
	if c("gemini", map[string]any{"hook_event_name": "Notification", "notification_type": "ToolPermission",
		"session_id": "g"})[0]["event"] != "waiting" {
		t.Fatal("gemini waiting")
	}
	g := c("gemini", map[string]any{"hook_event_name": "AfterTool", "session_id": "g", "tool_name": "x",
		"turn_id": int64(3), "tool_response": map[string]any{"error": "boom"}})[0]
	if g["event"] != "tool_error" || g["tool_use_id"] != "x-3" {
		t.Fatalf("gemini tool %v", g)
	}
	ag := c("antigravity", map[string]any{"hookEventName": "PreInvocation", "conversationId": "c1",
		"workspacePaths": []any{"/w"}, "lastUserInput": "Do it"})[0]
	if ag["event"] != "prompt" || ag["cwd"] != "/w" || ag["prompt"] != "Do it" {
		t.Fatalf("antigravity %v", ag)
	}
	he := c("hermes", map[string]any{"hook_event_name": "pre_llm_call", "session_id": nil,
		"extra": map[string]any{"session_id": "h1", "user_message": "Hi"}})[0]
	if he["session_id"] != "h1" || he["event"] != "prompt" || he["prompt"] != "Hi" {
		t.Fatalf("hermes %v", he)
	}
	if c("hermes", map[string]any{"hook_event_name": "pre_approval_request", "session_id": "h"})[0]["tool"] != "approval" {
		t.Fatal("hermes approval")
	}
	if c("codex-notify", map[string]any{"type": "agent-turn-complete", "thread-id": "t"})[0]["event"] != "turn_end" {
		t.Fatal("codex notify")
	}
	if c("codex", map[string]any{"hook_event_name": "PreCompact", "session_id": "x"}) != nil {
		t.Fatal("unmapped codex event")
	}
	if c("nope", map[string]any{"hook_event_name": "Stop", "session_id": "x"}) != nil {
		t.Fatal("unknown agent")
	}
	sub := c("codex", map[string]any{"hook_event_name": "SubagentStart", "session_id": "x", "agent_id": "a1"})[0]
	if sub["subagent_id"] != "a1" {
		t.Fatalf("subagent %v", sub)
	}
	if _, ok := sub["subagent_type"]; ok {
		t.Fatal("empty fields are left out")
	}
	evs, payload, err := Events("codex", []byte(`{"hook_event_name": "Stop", "session_id": "s", "stop_hook_active": true}`))
	if err != nil || len(evs) != 1 || DeliversAtStop(evs[0], payload) {
		t.Fatalf("events %v %v", evs, err)
	}
	if evs, _, err := Events("codex", []byte("  ")); err != nil || evs != nil {
		t.Fatal("empty payload")
	}
}

func TestProjectInstallIsExcludedAndReversible(t *testing.T) {
	gitEnv(t)
	proj := filepath.Join(t.TempDir(), "proj")
	run(t, "git", "init", "-q", proj)
	os.MkdirAll(filepath.Join(proj, ".gemini"), 0o755)
	gemini := filepath.Join(proj, ".gemini", "settings.json")
	os.WriteFile(gemini, []byte(`{"theme": "x", "hooks": {"BeforeTool": [{"hooks": [{"type": "command", "command": "mine"}]}]}}`), 0o644)
	// An old Python entry is replaced, not duplicated.
	os.MkdirAll(filepath.Join(proj, ".codex"), 0o755)
	os.WriteFile(filepath.Join(proj, ".codex", "hooks.json"), []byte(`{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "python3 -S /r/bin/devmonitor-adapter codex"}]}]}}`), 0o644)
	bin := "/opt/dev monitor/devmonitor"
	agents := []string{"codex", "gemini", "droid", "kiro", "antigravity", "pi", "opencode"}
	for _, agent := range agents {
		note, err := Install(proj, agent, bin, false)
		if err != nil || !strings.Contains(note, agent) {
			t.Fatalf("%s: %q %v", agent, note, err)
		}
		if note, err := Install(proj, agent, bin, false); note != "" || err != nil {
			t.Fatalf("%s not idempotent: %q %v", agent, note, err)
		}
	}
	if status := run(t, "git", "-C", proj, "status", "--porcelain"); status != "" {
		t.Fatalf("files show up in git: %s", status)
	}
	var codex map[string]any
	b, _ := os.ReadFile(filepath.Join(proj, ".codex", "hooks.json"))
	json.Unmarshal(b, &codex)
	stop := codex["hooks"].(map[string]any)["Stop"].([]any)
	if len(stop) != 1 || !strings.Contains(string(b), `'/opt/dev monitor/devmonitor' adapter codex`) {
		t.Fatalf("codex hooks %s", b)
	}
	if strings.Contains(string(b), "python3") {
		t.Fatal("old entry kept")
	}
	var gem map[string]any
	b, _ = os.ReadFile(gemini)
	json.Unmarshal(b, &gem)
	if n := len(gem["hooks"].(map[string]any)["BeforeTool"].([]any)); n != 2 {
		t.Fatalf("gemini BeforeTool has %d groups", n)
	}
	pi, _ := os.ReadFile(filepath.Join(proj, ".pi", "extensions", "devmonitor.ts"))
	if !strings.Contains(string(pi), `const DEVMONITOR = "/opt/dev monitor/devmonitor";`) || strings.Contains(string(pi), PiPlaceholder) {
		t.Fatal("pi template not rendered")
	}
	oc, _ := os.ReadFile(filepath.Join(proj, ".opencode", "plugins", "devmonitor.js"))
	if !strings.Contains(string(oc), `const DEVMONITOR = "/opt/dev monitor/devmonitor";`) || strings.Contains(string(oc), PiPlaceholder) ||
		!strings.Contains(string(oc), `export default { id: "devmonitor", setup };`) {
		t.Fatal("opencode plugin not rendered")
	}
	// A foreign plugin of the same name is never removed.
	foreign := filepath.Join(t.TempDir(), "p")
	os.MkdirAll(filepath.Join(foreign, ".opencode", "plugins"), 0o755)
	os.WriteFile(filepath.Join(foreign, ".opencode", "plugins", "devmonitor.js"), []byte("export default {}"), 0o644)
	if note, err := Uninstall(foreign, "opencode"); note != "" || err != nil || !exists(filepath.Join(foreign, ".opencode", "plugins", "devmonitor.js")) {
		t.Fatalf("foreign plugin touched: %q %v", note, err)
	}
	for _, agent := range agents {
		if _, err := Uninstall(proj, agent); err != nil {
			t.Fatal(err)
		}
	}
	b, _ = os.ReadFile(gemini)
	json.Unmarshal(b, &gem)
	want := map[string]any{"theme": "x", "hooks": map[string]any{"BeforeTool": []any{map[string]any{"hooks": []any{
		map[string]any{"type": "command", "command": "mine"}}}}}}
	if !reflect.DeepEqual(gem, want) {
		t.Fatalf("gemini after uninstall %v", gem)
	}
	for _, rel := range []string{".codex/hooks.json", ".kiro/hooks/devmonitor.json", ".pi/extensions/devmonitor.ts", ".opencode/plugins/devmonitor.js",
		".agents/hooks.json", ".factory/settings.local.json"} {
		if exists(filepath.Join(proj, rel)) {
			t.Fatalf("%s left behind", rel)
		}
	}
}

func TestTrackedFileIsSkipped(t *testing.T) {
	gitEnv(t)
	proj := filepath.Join(t.TempDir(), "proj")
	run(t, "git", "init", "-q", proj)
	os.MkdirAll(filepath.Join(proj, ".gemini"), 0o755)
	os.WriteFile(filepath.Join(proj, ".gemini", "settings.json"), []byte("{}\n"), 0o644)
	run(t, "git", "-C", proj, "add", ".gemini/settings.json")
	note, err := Install(proj, "gemini", "/b/devmonitor", false)
	if err != nil || !strings.HasPrefix(note, "skipped") {
		t.Fatalf("%q %v", note, err)
	}
	if b, _ := os.ReadFile(filepath.Join(proj, ".gemini", "settings.json")); string(b) != "{}\n" {
		t.Fatal("tracked file changed")
	}
	os.WriteFile(filepath.Join(proj, ".agents.json"), nil, 0o644)
	os.MkdirAll(filepath.Join(proj, ".agents"), 0o755)
	os.WriteFile(filepath.Join(proj, ".agents", "hooks.json"), []byte("[1]"), 0o644)
	if note, _ := Install(proj, "antigravity", "/b/devmonitor", false); !strings.Contains(note, "not a JSON object") {
		t.Fatalf("non-object: %q", note)
	}
}

func TestInstalledAgentsAndSnippet(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".codex"), 0o755)
	os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o755)
	os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o755)
	if got := InstalledAgents(home); !reflect.DeepEqual(got, []string{"codex", "antigravity", "pi"}) {
		t.Fatalf("%v", got)
	}
	snip := HermesSnippet("/b/devmonitor")
	if !strings.Contains(snip, `- command: "/b/devmonitor adapter hermes"`) || !strings.Contains(snip, "on_session_finalize:") {
		t.Fatal(snip)
	}
	if !IsOurs("python3 -S '/r/bin/devmonitor-adapter' codex") || !IsOurs("'/a b/devmonitor' adapter pi") ||
		IsOurs("mine") || IsOurs("/r/bin/devmonitor hook") {
		t.Fatal("IsOurs")
	}
}
