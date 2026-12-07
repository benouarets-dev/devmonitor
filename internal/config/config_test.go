package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseTOML(t *testing.T) {
	d, err := parseTOML(`# c
receive_port = 8791
host = "Mac Book" # comment
project_roots = [
  "~/a", # x
  '/b',
]
process_agents = false
interval = 1.5
[table]
ignored = 1
`)
	if err != nil {
		t.Fatal(err)
	}
	if d["receive_port"] != int64(8791) || d["host"] != "Mac Book" || d["process_agents"] != false || d["interval"] != 1.5 {
		t.Fatalf("%v", d)
	}
	if arr := d["project_roots"].([]any); len(arr) != 2 || arr[1] != "/b" {
		t.Fatalf("%v", arr)
	}
	if _, ok := d["ignored"]; ok {
		t.Fatal("table key leaked")
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	os.WriteFile(path, []byte("push_url = \"http://hub:8791\"\nhost = \"my host\"\n"), 0o644)
	t.Setenv("DEVMONITOR_CONFIG", path)
	t.Setenv("DEVMONITOR_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("DEVMONITOR_TASKS_DIR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "my-host" || cfg.TasksDir != filepath.Join(dir, "state", "tasks.d") {
		t.Fatalf("%+v", cfg)
	}
}
