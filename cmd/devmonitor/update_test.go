package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

func TestRepointKnownHooksOnlyWhereDevmonitorHooksExist(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	old := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"python3 -S /x/bin/devmonitor-hook","async":true}]}]}}`
	foreign := `{"permissions":{"allow":["Bash(devmonitor msg send:*)"]}}`
	write := func(rel, body string) string {
		p := filepath.Join(h, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
		return p
	}
	ours := write("Projects/app/.claude/settings.local.json", old)
	other := write("Projects/web/.claude/settings.local.json", foreign)
	global := write(".claude/settings.json", old)

	cfg := config.Defaults()
	cfg.StateDir = filepath.Join(h, "state")
	cfg.ClaudeSessionsDir = filepath.Join(h, "none")
	cfg.Binary = "/opt/dm/devmonitor"
	for id, dir := range map[string]string{"a": filepath.Join(h, "Projects/app/sub"), "b": filepath.Join(h, "Projects/web")} {
		if _, err := store.WriteJSON(store.SessionPath(cfg.SessionsDir(), id), map[string]any{"session_id": id, "cwd": dir}, false); err != nil {
			t.Fatal(err)
		}
	}
	repointKnownHooks(cfg)

	got, _ := os.ReadFile(ours)
	if strings.Contains(string(got), "python3") || !strings.Contains(string(got), "/opt/dm/devmonitor hook") {
		t.Fatalf("project hooks not re-pointed: %s", got)
	}
	if g, _ := os.ReadFile(other); string(g) != foreign {
		t.Fatalf("file without devmonitor hooks changed: %s", g)
	}
	if g, _ := os.ReadFile(global); string(g) != old {
		t.Fatalf("global settings changed: %s", g)
	}
}
