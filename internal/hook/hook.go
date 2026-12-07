// Package hook is the fast entry point for Claude Code hooks (`devmonitor hook`).
//
// It runs twice per tool call in every session, so it does only what one event needs: no
// registry scan once the session name is known. It never prints and never fails; errors go
// to <state_dir>/hook.log.
package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"

	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/events"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/registry"
	"github.com/benouarets-dev/devmonitor/internal/render"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// NameRecheckMs is how often (ms) an unnamed session looks its name up in the registry.
const NameRecheckMs = 60_000

const maxLog = 256 * 1024

// LogError appends err (and stack, when given) to <state_dir>/hook.log. The log is emptied
// once it grows past 256 KiB. It never fails.
func LogError(cfg *config.Config, err error, stack []byte) {
	defer func() { _ = recover() }()
	log := filepath.Join(cfg.StateDir, "hook.log")
	if os.MkdirAll(filepath.Dir(log), 0o755) != nil {
		return
	}
	if st, e := os.Stat(log); e == nil && st.Size() > maxLog {
		_ = os.WriteFile(log, nil, 0o644)
	}
	f, e := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if e != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %v\n%s\n", clock.NowISO(), err, stack)
}

// DecodeEvent parses one JSON value like Python's json.loads (numbers become int64 or
// float64, trailing data is an error). Blank input is an empty object.
func DecodeEvent(raw []byte) (any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("extra data after the JSON value")
	}
	return store.Normalize(v), nil
}

// Handle applies one hook event (raw JSON) to its session under the session lock and writes
// the session's task file. startedMs is the moment the hook process started (Unix ms), its
// place in the event order; 0 means now.
func Handle(raw []byte, cfg *config.Config, startedMs int64) error {
	v, err := DecodeEvent(raw)
	if err != nil {
		return err
	}
	event, ok := v.(map[string]any)
	if !ok || !pyval.Truthy(event["session_id"]) {
		return nil
	}
	sessionID := pyval.Str(event["session_id"])
	now := clock.NowISO()
	if startedMs == 0 {
		startedMs = clock.Now().UnixMilli()
	}
	var snapshot map[string]any
	err = store.EditSession(cfg.SessionsDir(), sessionID, func(session map[string]any) error {
		if !pyval.Truthy(session["name"]) && !pyval.Truthy(event["session_name"]) &&
			startedMs-pyval.Int(session["name_checked_ms"]) > NameRecheckMs {
			// Only while the name is unknown, at most once a minute; the engine keeps it
			// current after /rename.
			event["session_name"] = registry.NameOf(cfg.ClaudeSessionsDir, sessionID)
			session["name_checked_ms"] = startedMs
		}
		events.ApplyEvent(session, event, now, startedMs)
		snapshot = make(map[string]any, len(session))
		for k, val := range session {
			snapshot[k] = val
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = store.WriteJSON(render.OutputPath(cfg, snapshot), render.RenderSession(cfg, snapshot, clock.Now()), true)
	return err
}

// SafeHandle is Handle that never fails: errors and panics go to hook.log.
func SafeHandle(raw []byte, cfg *config.Config, startedMs int64) {
	defer func() {
		if r := recover(); r != nil {
			LogError(cfg, fmt.Errorf("panic: %v", r), debug.Stack())
		}
	}()
	if err := Handle(raw, cfg, startedMs); err != nil {
		LogError(cfg, err, nil)
	}
}

// Run is the whole hook: load the config, read the event from stdin, handle it. It always
// returns 0 and prints nothing. A broken config file ends it silently (as in Python, where
// the config error happens before there is a log to write to).
func Run(stdin io.Reader, startedMs int64) int {
	defer func() { _ = recover() }()
	cfg, err := config.Load()
	if err != nil || cfg == nil {
		return 0
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		LogError(cfg, err, nil)
		return 0
	}
	SafeHandle(raw, cfg, startedMs)
	return 0
}
