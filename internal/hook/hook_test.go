package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

func setup(t *testing.T) (*config.Config, string) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "devmonitor")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVMONITOR_TASKS_DIR", filepath.Join(root, "tasks.d"))
	t.Setenv("DEVMONITOR_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("DEVMONITOR_CONFIG", "/nonexistent")
	t.Setenv("DEVMONITOR_CLAUDE_SESSIONS", filepath.Join(root, "claude-sessions"))
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg, repo
}

func event(repo, name string, kv ...any) string {
	e := map[string]any{"session_id": "abcdef1234", "cwd": repo, "hook_event_name": name}
	for i := 0; i+1 < len(kv); i += 2 {
		e[kv[i].(string)] = kv[i+1]
	}
	data, _ := json.Marshal(e)
	return string(data)
}

func TestHookEndToEnd(t *testing.T) {
	cfg, repo := setup(t)
	if code := Run(strings.NewReader(event(repo, "UserPromptSubmit", "prompt", "hello")), 0); code != 0 {
		t.Fatal(code)
	}
	out := store.ReadMap(filepath.Join(cfg.TasksDir, "claude-devmonitor-abcdef12.json"))
	task := out["tasks"].([]any)[0].(map[string]any)
	if task["state"] != "running" || task["title"] != "hello" {
		t.Fatal(out)
	}
	s := store.ReadMap(store.SessionPath(cfg.SessionsDir(), "abcdef1234"))
	if s["name_checked_ms"] == nil {
		t.Fatal(s)
	}
}

func TestHookTakesTheNameFromTheRegistry(t *testing.T) {
	cfg, repo := setup(t)
	if err := os.MkdirAll(cfg.ClaudeSessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entry, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "abcdef1234", "name": "devmon"})
	if err := os.WriteFile(filepath.Join(cfg.ClaudeSessionsDir, "1.json"), entry, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Handle([]byte(event(repo, "SessionStart")), cfg, 100_000); err != nil {
		t.Fatal(err)
	}
	out := store.ReadMap(filepath.Join(cfg.TasksDir, "claude-devmonitor-abcdef12.json"))
	if out["owner"] != "devmon" || out["session_name"] != "devmon" {
		t.Fatal(out)
	}
}

func TestHookNeverFails(t *testing.T) {
	cfg, _ := setup(t)
	for _, in := range []string{"{not json", "[1]", "", "{} {}", `{"session_id": ""}`} {
		if code := Run(strings.NewReader(in), 0); code != 0 {
			t.Fatal(code)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "hook.log")); err != nil {
		t.Fatal("no hook.log")
	}
	entries, _ := os.ReadDir(cfg.TasksDir)
	if len(entries) != 0 {
		t.Fatal(entries)
	}
}

func TestLogIsCapped(t *testing.T) {
	cfg, _ := setup(t)
	log := filepath.Join(cfg.StateDir, "hook.log")
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, make([]byte, maxLog+1), 0o644); err != nil {
		t.Fatal(err)
	}
	SafeHandle([]byte("{oops"), cfg, 0)
	if st, _ := os.Stat(log); st.Size() > 1024 {
		t.Fatal(st.Size())
	}
}
