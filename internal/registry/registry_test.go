package registry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, dir, file string, entry map[string]any) {
	t.Helper()
	data, _ := json.Marshal(entry)
	if err := os.WriteFile(filepath.Join(dir, file), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadLiveOnlyAndNewest(t *testing.T) {
	dir := t.TempDir()
	me := os.Getpid()
	write(t, dir, "1.json", map[string]any{"pid": me, "sessionId": "s1", "name": "old", "updatedAt": 1})
	write(t, dir, "2.json", map[string]any{"pid": me, "sessionId": "s1", "name": "new", "updatedAt": 5})
	write(t, dir, "3.json", map[string]any{"pid": 1<<22 + 12345, "sessionId": "dead", "name": "x"})
	write(t, dir, "4.json", map[string]any{"pid": "12", "sessionId": "badpid"})
	write(t, dir, "5.json", map[string]any{"pid": me})
	if err := os.WriteFile(filepath.Join(dir, "6.json"), []byte("{oops"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := Load(dir)
	if len(got) != 1 || got["s1"]["name"] != "new" {
		t.Fatal(got)
	}
	if NameOf(dir, "s1") != "new" || NameOf(dir, "dead") != nil {
		t.Fatal("NameOf")
	}
	if len(Load(filepath.Join(dir, "missing"))) != 0 {
		t.Fatal("missing dir")
	}
	if !Alive(int64(me)) || Alive(1<<22+12345) {
		t.Fatal("Alive")
	}
}
