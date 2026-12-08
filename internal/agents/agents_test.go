package agents

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

func TestAdapterEventsUseTheSamePipeline(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.StateDir = filepath.Join(root, "state")
	cfg.TasksDir = filepath.Join(root, "tasks.d")
	base := func(kv ...any) map[string]any {
		e := map[string]any{"agent": "codex", "session_id": "th-1", "cwd": repo}
		for i := 0; i+1 < len(kv); i += 2 {
			e[kv[i].(string)] = kv[i+1]
		}
		return e
	}
	steps := []map[string]any{
		base("event", "session_start", "name", "codex-1", "pid", int64(os.Getpid())),
		base("event", "prompt", "prompt", "Fix the parser\nmore"),
		base("event", "tool_start", "tool", "shell", "tool_use_id", "c1", "description", "Run tests", "command", "curl https://secret"),
		base("event", "tool_end", "tool", "shell", "tool_use_id", "c1",
			"usage", map[string]any{"model": "gpt-5", "input_tokens": int64(10), "output_tokens": int64(3)}),
		base("event", "turn_end"),
	}
	for _, s := range steps {
		key, err := Handle(cfg, s, 0)
		if err != nil || key != "codex-th-1" {
			t.Fatal(key, err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(cfg.TasksDir, "claude-*.json"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	raw, _ := os.ReadFile(files[0])
	data := store.ReadMap(files[0])
	task := data["tasks"].([]any)[0].(map[string]any)
	run := data["runs"].([]any)[0].(map[string]any)
	call := data["tool_calls"].([]any)[0].(map[string]any)
	total := data["usage"].(map[string]any)["total"].(map[string]any)
	if data["agent"] != "codex" || data["owner"] != "codex-1" || task["title"] != "Fix the parser" ||
		run["outcome"] != "success" || call["status"] != "success" || total["input_tokens"] != int64(10) {
		t.Fatal(string(raw))
	}
	if strings.Contains(string(raw), "secret") {
		t.Fatal("secret leaked")
	}
	bad := []any{map[string]any{}, base("event", "nope"), base("agent", "claude", "event", "prompt"),
		base("agent", "../x", "event", "prompt"), nil, base("session_id", "", "event", "prompt")}
	for _, b := range bad {
		_, _, _, err := ToHookEvent(b)
		var ee *EventError
		if !errors.As(err, &ee) {
			t.Fatalf("%v: %v", b, err)
		}
	}
	if _, _, _, err := ToHookEvent(base("event", 5)); err == nil || err.Error() != "unknown event 5" {
		t.Fatal(err)
	}
	if _, _, _, err := ToHookEvent(base("event", "x")); err.Error() != "unknown event 'x'" {
		t.Fatal(err)
	}
}

func TestTodosOfAdapterAgents(t *testing.T) {
	_, ev, _, err := ToHookEvent(map[string]any{"agent": "opencode", "session_id": "ses_1", "event": "tool_end",
		"tool": "todowrite", "tool_use_id": "c1", "todos": []any{
			map[string]any{"content": "Write tests", "status": "in_progress", "priority": "high", "id": "1"},
			"junk",
			map[string]any{"content": "Ship", "status": "pending"},
		}})
	if err != nil {
		t.Fatal(err)
	}
	inp := ev["tool_input"].(map[string]any)
	todos := inp["todos"].([]any)
	if ev["tool_name"] != "TodoWrite" || len(todos) != 2 ||
		todos[0].(map[string]any)["content"] != "Write tests" || todos[0].(map[string]any)["priority"] != nil {
		t.Fatalf("%v", ev)
	}
}
