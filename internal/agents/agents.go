// Package agents maps other coding agents onto the Claude pipeline through one neutral event
// format.
//
// Adapters turn an agent's own hooks, plugins or notify calls into this format and pipe it into
// `devmonitor event` (JSON object or JSON lines on stdin). The same session state, rendering,
// runs, tool calls, messages and remote push then apply to every agent.
//
// Event (keys besides agent, session_id and event are optional):
//
//	agent        "codex" | "pi" | "hermes" | "gemini" | … (safe name)
//	session_id   the agent's own session/thread id
//	event        session_start | prompt | tool_start | tool_end | tool_error | waiting |
//	             turn_end | session_end | subagent_start | subagent_end
//	cwd, name (session name), prompt (first line becomes the title), model, pid
//	tool         tool name;  tool_use_id  pairs start and end
//	description  a short summary the agent itself wrote (like Bash's description).
//	             Never a command, URL, query, file content or error text.
//	todos        on tool_* events: the agent's task list [{content, status}] with status
//	             pending | in_progress | completed (shown like Claude Code's TodoWrite)
//	subagent_id, subagent_type (subagent_*)
//	usage        cumulative session totals: {model?, input_tokens, output_tokens,
//	             cache_read_tokens, cache_creation_tokens}
package agents

import (
	"strings"

	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/events"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/render"
	"github.com/benouarets-dev/devmonitor/internal/store"
	"github.com/benouarets-dev/devmonitor/internal/usage"
)

// Events maps neutral event names to Claude Code hook event names.
var Events = map[string]string{
	"session_start":  "SessionStart",
	"prompt":         "UserPromptSubmit",
	"tool_start":     "PreToolUse",
	"tool_end":       "PostToolUse",
	"tool_error":     "PostToolUseFailure",
	"waiting":        "PermissionRequest",
	"turn_end":       "Stop",
	"session_end":    "SessionEnd",
	"subagent_start": "SubagentStart",
	"subagent_end":   "SubagentStop",
}

// UsageKeys are the counters of a usage report.
var UsageKeys = usage.Keys

// EventError is an invalid neutral event.
type EventError struct{ Msg string }

func (e *EventError) Error() string { return e.Msg }

// SessionKey is the devmonitor session id of an agent session.
func SessionKey(agent, sessionID string) string { return agent + "-" + sessionID }

// ToHookEvent converts a neutral event into (devmonitor session id, Claude-shaped hook event,
// extra session fields).
func ToHookEvent(raw any) (string, map[string]any, map[string]any, error) {
	r, ok := raw.(map[string]any)
	if !ok {
		return "", nil, nil, &EventError{"event must be an object"}
	}
	agent, aok := r["agent"].(string)
	if !aok || store.SafeName(agent) != agent || pyval.RuneLen(agent) > 32 || agent == "claude" {
		return "", nil, nil, &EventError{"invalid agent"}
	}
	sid, sok := r["session_id"].(string)
	if !sok || sid == "" || pyval.RuneLen(sid) > 200 {
		return "", nil, nil, &EventError{"invalid session_id"}
	}
	kindStr, kok := r["event"].(string)
	hookName, known := Events[kindStr]
	if !kok || !known {
		return "", nil, nil, &EventError{"unknown event " + pyval.Repr(r["event"])}
	}
	kind := kindStr
	key := SessionKey(agent, sid)
	event := map[string]any{"session_id": key, "hook_event_name": hookName}
	for _, k := range []string{"cwd", "prompt", "tool_use_id"} {
		if s, ok := r[k].(string); ok {
			event[k] = s
		}
	}
	if name, ok := r["name"].(string); ok {
		event["session_name"] = pyval.Cut(name, 100)
	}
	if strings.HasPrefix(kind, "tool_") {
		event["tool_name"] = pyval.Cut(pyval.Str(pyval.Or(r["tool"], "tool")), 60)
		if desc, ok := r["description"].(string); ok && desc != "" {
			event["tool_input"] = map[string]any{"description": pyval.Cut(desc, 200)}
		} else {
			event["tool_input"] = map[string]any{}
		}
		if todos, ok := r["todos"].([]any); ok {
			event["tool_name"] = "TodoWrite"
			event["tool_input"] = map[string]any{"todos": todoItems(todos)}
		}
	}
	if kind == "waiting" {
		event["tool_name"] = pyval.Cut(pyval.StrOr(r["tool"]), 60)
	}
	if strings.HasPrefix(kind, "subagent_") {
		event["agent_id"] = pyval.Cut(pyval.StrOr(r["subagent_id"]), 100)
		event["agent_type"] = pyval.Cut(pyval.Str(pyval.Or(r["subagent_type"], "subagent")), 60)
	}
	extra := map[string]any{"agent": agent}
	if pid, ok := r["pid"].(int64); ok {
		extra["pid"] = pid
	}
	if model, ok := r["model"].(string); ok {
		extra["model"] = pyval.Cut(model, 100)
	}
	if u, ok := r["usage"].(map[string]any); ok {
		counts := map[string]any{}
		for _, k := range UsageKeys {
			counts[k] = pyval.Int(u[k])
		}
		model := pyval.Cut(pyval.Str(pyval.Or(u["model"], r["model"], "unknown")), 100)
		extra["agent_usage"] = map[string]any{model: counts}
	}
	return key, event, extra, nil
}

// Handle applies one neutral event and renders the session; it returns the session id.
// startedMs is the moment the event arrived (Unix ms); 0 means now.
func Handle(cfg *config.Config, raw any, startedMs int64) (string, error) {
	key, event, extra, err := ToHookEvent(raw)
	if err != nil {
		return "", err
	}
	now := clock.NowISO()
	if startedMs == 0 {
		startedMs = clock.Now().UnixMilli()
	}
	var snapshot map[string]any
	err = store.EditSession(cfg.SessionsDir(), key, func(session map[string]any) error {
		events.ApplyEvent(session, event, now, startedMs)
		if u, ok := extra["agent_usage"].(map[string]any); ok {
			dst := pyval.SetDefaultMap(session, "agent_usage")
			for k, v := range u {
				dst[k] = v
			}
		}
		for k, v := range extra {
			if k != "agent_usage" {
				session[k] = v
			}
		}
		snapshot = make(map[string]any, len(session))
		for k, v := range session {
			snapshot[k] = v
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	_, err = store.WriteJSON(render.OutputPath(cfg, snapshot), render.RenderSession(cfg, snapshot, clock.Now()), true)
	return key, err
}

// UsageSummary is the usage summary of an agent session from its reported totals, or nil.
func UsageSummary(session map[string]any) map[string]any { return usage.AgentSummary(session) }

// todoItems keeps only the content and status of at most 100 todo items.
func todoItems(todos []any) []any {
	out := []any{}
	for _, x := range todos {
		t, ok := x.(map[string]any)
		if !ok {
			continue
		}
		content, _ := t["content"].(string)
		status, _ := t["status"].(string)
		out = append(out, map[string]any{"content": pyval.Cut(content, 140), "status": pyval.Cut(status, 20)})
		if len(out) == 100 {
			break
		}
	}
	return out
}
