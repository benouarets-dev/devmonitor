// Package registry reads Claude Code's live session registry: ~/.claude/sessions/<pid>.json.
//
// Each file holds pid, sessionId, cwd, name (the /rename name other sessions use to address
// it), status (busy|idle|shell|…) and startedAt / updatedAt in ms. The registry gives
// sessions their names and lets the engine show live sessions that have no hooks installed.
package registry

import (
	"errors"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// Alive reports whether a process with this pid exists (signal 0; EPERM counts as alive).
func Alive(pid int64) bool {
	err := syscall.Kill(int(pid), 0)
	return !errors.Is(err, syscall.ESRCH)
}

// Load maps sessionId to its registry entry, live processes only.
func Load(directory string) map[string]map[string]any {
	out := map[string]map[string]any{}
	paths, _ := filepath.Glob(filepath.Join(directory, "*.json"))
	sort.Strings(paths)
	for _, path := range paths {
		data := store.ReadMap(path)
		if data == nil {
			continue
		}
		if !pyval.Truthy(data["sessionId"]) {
			continue
		}
		sid := pyval.Str(data["sessionId"])
		pid, ok := data["pid"].(int64)
		if !ok || !Alive(pid) {
			continue
		}
		// A pid can be reused: keep the most recently updated entry.
		if old, in := out[sid]; in && pyval.Float(old["updatedAt"]) > pyval.Float(data["updatedAt"]) {
			continue
		}
		out[sid] = data
	}
	return out
}

// NameOf is the registry name of a live session, or nil.
func NameOf(directory, sessionID string) any {
	if entry, ok := Load(directory)[sessionID]; ok {
		return entry["name"]
	}
	return nil
}
