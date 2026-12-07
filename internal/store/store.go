// Package store keeps locked, atomic JSON files for session state and task output.
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// SafeName turns runs of characters outside [A-Za-z0-9_.-] into one "-", trims "-" and "."
// at both ends and returns "unknown" for an empty result.
func SafeName(value string) string {
	out := make([]byte, 0, len(value))
	for _, r := range value {
		switch {
		case r < 128 && (r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-'):
			out = append(out, byte(r))
		case len(out) == 0 || out[len(out)-1] != '-':
			out = append(out, '-')
		}
	}
	trimmed := strings.Trim(string(out), "-.")
	if trimmed == "" {
		return "unknown"
	}
	return trimmed
}

// ReadJSON decodes a JSON file; a missing or invalid file gives nil.
func ReadJSON(path string) any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return Normalize(v)
}

// ReadMap is ReadJSON for a JSON object; anything else gives nil.
func ReadMap(path string) map[string]any {
	m, _ := ReadJSON(path).(map[string]any)
	return m
}

// Normalize turns json.Number values into int64 when integral, else float64, recursively.
func Normalize(v any) any {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		f, _ := t.Float64()
		return f
	case map[string]any:
		for k, x := range t {
			t[k] = Normalize(x)
		}
		return t
	case []any:
		for i, x := range t {
			t[i] = Normalize(x)
		}
		return t
	}
	return v
}

// Encode renders data like Python's json.dumps(indent=2, ensure_ascii=False) plus a newline:
// two-space indent, no HTML escaping. Object keys come sorted.
func Encode(data any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteJSON writes atomically (temp file and rename). With onlyIfChanged it returns false
// without writing when the file already holds the same text.
func WriteJSON(path string, data any, onlyIfChanged bool) (bool, error) {
	text, err := Encode(data)
	if err != nil {
		return false, err
	}
	return WriteBytes(path, text, onlyIfChanged)
}

// WriteBytes is WriteJSON for prepared bytes.
func WriteBytes(path string, text []byte, onlyIfChanged bool) (bool, error) {
	if onlyIfChanged {
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, text) {
			return false, nil
		}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%d.tmp", filepath.Base(path), os.Getpid(), time.Now().UnixNano()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(text); err != nil {
		f.Close()
		os.Remove(tmp)
		return false, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// Locked runs fn under an exclusive flock on lockPath.
func Locked(lockPath string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

// SessionPath is the state file of a session in sessionsDir.
func SessionPath(sessionsDir, sessionID string) string {
	return filepath.Join(sessionsDir, SafeName(sessionID)+".json")
}

func lockOf(path string) string {
	return strings.TrimSuffix(path, ".json") + ".lock"
}

// EditSession runs fn on the session's map under its lock and saves the map afterwards.
// A missing session starts as {"session_id": id}. When fn returns an error nothing is saved.
func EditSession(sessionsDir, sessionID string, fn func(map[string]any) error) error {
	path := SessionPath(sessionsDir, sessionID)
	return Locked(lockOf(path), func() error {
		session := ReadMap(path)
		if session == nil {
			session = map[string]any{"session_id": sessionID}
		}
		if err := fn(session); err != nil {
			return err
		}
		_, err := WriteJSON(path, session, false)
		return err
	})
}

// RemoveSession deletes a session's state file and its lock file.
func RemoveSession(sessionsDir, sessionID string) error {
	path := SessionPath(sessionsDir, sessionID)
	err := Locked(lockOf(path), func() error {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	os.Remove(lockOf(path))
	return err
}

// ListSessions returns every session map with a session_id, sorted by file name.
func ListSessions(sessionsDir string) []map[string]any {
	paths, _ := filepath.Glob(filepath.Join(sessionsDir, "*.json"))
	sort.Strings(paths)
	var out []map[string]any
	for _, p := range paths {
		if m := ReadMap(p); m != nil {
			if id, _ := m["session_id"].(string); id != "" {
				out = append(out, m)
			}
		}
	}
	return out
}
