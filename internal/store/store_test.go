package store

import (
	"path/filepath"
	"testing"
)

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"abc-123":      "abc-123",
		"a b  c":       "a-b-c",
		"../x":         "x",
		"":             "unknown",
		"äöü":          "unknown",
		"name@host!!x": "name-host-x",
		"-.a.-":        "a",
	} {
		if got := SafeName(in); got != want {
			t.Errorf("SafeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEditAndList(t *testing.T) {
	dir := t.TempDir()
	err := EditSession(dir, "s/1", func(m map[string]any) error {
		m["n"] = 1
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	EditSession(dir, "s/1", func(m map[string]any) error {
		m["n"] = m["n"].(int64) + 1
		return nil
	})
	list := ListSessions(dir)
	if len(list) != 1 || list[0]["n"].(int64) != 2 || list[0]["session_id"] != "s/1" {
		t.Fatalf("list = %v", list)
	}
	if changed, _ := WriteJSON(filepath.Join(dir, "x.json"), map[string]any{"a": "<b>"}, true); !changed {
		t.Fatal("first write must change")
	}
	if changed, _ := WriteJSON(filepath.Join(dir, "x.json"), map[string]any{"a": "<b>"}, true); changed {
		t.Fatal("same content must not change")
	}
	RemoveSession(dir, "s/1")
	if len(ListSessions(dir)) != 0 {
		t.Fatal("not removed")
	}
}
