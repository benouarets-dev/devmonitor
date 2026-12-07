package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/benouarets-dev/devmonitor/internal/config"
)

func line(mid, model string, in, out, cacheRead int) string {
	data, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{
		"id": mid, "model": model,
		"usage": map[string]any{"input_tokens": in, "output_tokens": out, "cache_read_input_tokens": cacheRead,
			"cache_creation_input_tokens": 0}}})
	return string(data) + "\n"
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func TestIncrementalDedupAndSubagents(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults()
	cfg.StateDir = filepath.Join(root, "state")
	transcript := filepath.Join(root, "sess.jsonl")
	appendFile(t, transcript, line("m1", "opus", 10, 5, 0)+line("m1", "opus", 10, 5, 0)+`{"type": "user", "message": {"content": "hi"}}`+"\n")
	session := map[string]any{"session_id": "sess", "transcript_path": transcript, "agents": map[string]any{}}
	state, err := Update(cfg, session)
	if err != nil {
		t.Fatal(err)
	}
	if got := Summary(state)["total"].(map[string]any)["input_tokens"]; got != int64(10) {
		t.Fatal(got)
	}
	// Appended lines (one repeating m1 with final counts) and a half-written line.
	appendFile(t, transcript, line("m1", "opus", 10, 9, 0)+line("m2", "opus", 1, 1, 100)+`{"type": "assi`)
	sub := filepath.Join(root, "sess", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	appendFile(t, filepath.Join(sub, "agent-a1.jsonl"), line("s1", "haiku", 3, 4, 0))
	state, _ = Update(cfg, session)
	summ := Summary(state)
	want := map[string]any{"input_tokens": int64(14), "output_tokens": int64(14), "cache_read_tokens": int64(100), "cache_creation_tokens": int64(0)}
	if !reflect.DeepEqual(summ["total"], want) {
		t.Fatal(summ["total"])
	}
	var models []any
	for _, m := range summ["models"].([]any) {
		models = append(models, m.(map[string]any)["model"])
	}
	if !reflect.DeepEqual(models, []any{"haiku", "opus"}) {
		t.Fatal(models)
	}
	// Nothing new: same numbers, half line still pending.
	state, _ = Update(cfg, session)
	if !reflect.DeepEqual(Summary(state), summ) {
		t.Fatal(Summary(state))
	}
	if ModelOf(state, filepath.Join(sub, "agent-a1.jsonl")) != "haiku" {
		t.Fatal(state)
	}
	// A rewritten (shorter) file starts over and takes its old contribution back.
	if err := os.WriteFile(transcript, []byte(line("m9", "opus", 1, 0, 0)), 0o644); err != nil {
		t.Fatal(err)
	}
	state, _ = Update(cfg, session)
	if got := Summary(state)["total"].(map[string]any)["input_tokens"]; got != int64(4) {
		t.Fatal(got)
	}
	Remove(cfg, "sess")
	if _, err := os.Stat(Path(cfg, "sess")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestRecentIDsEvictOldest(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "t.jsonl")
	text := ""
	for i := 0; i < RecentIDs+5; i++ {
		text += line("id"+string(rune('a'+i%26))+string(rune('a'+i/26)), "m", 1, 0, 0)
	}
	appendFile(t, path, text)
	entry, totals := map[string]any{}, map[string]any{}
	if !readFile(path, entry, totals) {
		t.Fatal("no change")
	}
	recent := entry["recent"].(map[string]any)
	if len(recent) != RecentIDs {
		t.Fatal(len(recent))
	}
	if _, ok := recent["idaa"]; ok {
		t.Fatal("oldest id kept")
	}
	if len(entry[orderKey].([]any)) != RecentIDs {
		t.Fatal(entry[orderKey])
	}
}

func TestAgentSummary(t *testing.T) {
	s := map[string]any{"agent_usage": map[string]any{
		"gpt": map[string]any{"input_tokens": int64(10), "output_tokens": 3.0},
		"z":   map[string]any{"input_tokens": int64(0)},
		"bad": "x",
	}}
	got := AgentSummary(s)
	if len(got["models"].([]any)) != 1 || got["total"].(map[string]any)["output_tokens"] != int64(3) {
		t.Fatal(got)
	}
	if AgentSummary(map[string]any{}) != nil {
		t.Fatal("want nil")
	}
}
