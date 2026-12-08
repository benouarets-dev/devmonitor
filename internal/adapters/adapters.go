// Package adapters turns other coding agents' native hook payloads into neutral events.
//
// `devmonitor adapter <agent>` is the command the agents' own hook systems run. It converts
// the payload (stdin, or the last argv argument for Codex `notify`) into the neutral format
// of the agents pipeline and applies it. It never fails the agent. On Stop it hands waiting
// devmonitor messages to agents whose Stop hook can continue the turn (Codex, Factory Droid).
//
// Install targets per project (git-excluded, never a tracked file):
//
//	codex        .codex/hooks.json                (trust once via /hooks in Codex)
//	gemini       .gemini/settings.json            (hooks key; skipped if tracked)
//	droid        .factory/settings.local.json
//	kiro         .kiro/hooks/devmonitor.json
//	antigravity  .agents/hooks.json
//	pi           .pi/extensions/devmonitor.ts     (trust the project once in Pi)
//	opencode     .opencode/plugins/devmonitor.js  (OpenCode 2 plugin; messages via session.prompt)
//
// Hermes has only a global config: HermesSnippet prints what to add.
package adapters

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/benouarets-dev/devmonitor/internal/procs"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// Pair maps one native hook event to a neutral event.
type Pair struct{ Native, Neutral string }

// EventMap is an ordered native -> neutral event table.
type EventMap []Pair

// Get returns the neutral event of a native one, or "".
func (m EventMap) Get(native string) string {
	for _, p := range m {
		if p.Native == native {
			return p.Neutral
		}
	}
	return ""
}

// Natives lists the native events in table order.
func (m EventMap) Natives() []string {
	out := make([]string, len(m))
	for i, p := range m {
		out[i] = p.Native
	}
	return out
}

// ClaudeShaped maps the agents whose payloads look like Claude Code's.
var ClaudeShaped = map[string]EventMap{
	"codex": {{"SessionStart", "session_start"}, {"UserPromptSubmit", "prompt"}, {"PreToolUse", "tool_start"},
		{"PostToolUse", "tool_end"}, {"PermissionRequest", "waiting"}, {"Stop", "turn_end"},
		{"Interrupt", "turn_end"}, {"SessionEnd", "session_end"}, {"SubagentStart", "subagent_start"},
		{"SubagentStop", "subagent_end"}},
	"droid": {{"SessionStart", "session_start"}, {"UserPromptSubmit", "prompt"}, {"PreToolUse", "tool_start"},
		{"PostToolUse", "tool_end"}, {"Stop", "turn_end"}, {"SessionEnd", "session_end"},
		{"SubagentStop", "subagent_end"}},
	"kiro": {{"SessionStart", "session_start"}, {"UserPromptSubmit", "prompt"}, {"PreToolUse", "tool_start"},
		{"PostToolUse", "tool_end"}, {"PermissionRequest", "waiting"}, {"Stop", "turn_end"},
		{"SessionEnd", "session_end"}, {"SubagentStop", "subagent_end"}},
	"gemini": {{"SessionStart", "session_start"}, {"BeforeAgent", "prompt"}, {"BeforeTool", "tool_start"},
		{"AfterTool", "tool_end"}, {"AfterAgent", "turn_end"}, {"SessionEnd", "session_end"}},
}

// Antigravity maps Antigravity's hook events.
var Antigravity = EventMap{{"SessionStart", "session_start"}, {"PreInvocation", "prompt"},
	{"PreToolUse", "tool_start"}, {"PostToolUse", "tool_end"}, {"Stop", "turn_end"}}

// Hermes maps Hermes' shell hook events.
var Hermes = EventMap{{"on_session_start", "session_start"}, {"pre_llm_call", "prompt"},
	{"pre_tool_call", "tool_start"}, {"post_tool_call", "tool_end"}, {"pre_approval_request", "waiting"},
	{"on_session_end", "turn_end"}, {"on_session_finalize", "session_end"},
	{"subagent_start", "subagent_start"}, {"subagent_stop", "subagent_end"}}

// StopDelivery lists the agents whose Stop hook can continue the turn with a reason:
// devmonitor messages are delivered there.
var StopDelivery = map[string]bool{"codex": true, "droid": true}

// Adapters lists every agent with an adapter.
var Adapters = []string{"codex", "gemini", "droid", "kiro", "antigravity", "pi", "opencode", "hermes"}

// s returns value when it is a non-empty string, else "".
func s(value any) string {
	v, _ := value.(string)
	return v
}

func dict(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

// truthy follows Python's truth rules for decoded JSON values.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case int64:
		return t != 0
	case float64:
		return t != 0
	case json.Number:
		return t.String() != "0"
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	}
	return true
}

func toInt(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case float64:
		return int64(t)
	case int:
		return int64(t)
	case bool:
		if t {
			return 1
		}
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	}
	return 0
}

// pyStr renders a scalar the way a Python f-string does, falsy values as "".
func pyStr(v any) string {
	if !truthy(v) {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// event builds a neutral event, leaving out empty optional fields.
type event map[string]any

func (e event) set(key, value string) {
	if value != "" {
		e[key] = value
	}
}

// Convert returns the neutral events for one native payload (none when nothing maps).
// Fields that would be empty are left out.
func Convert(agent string, p map[string]any) []map[string]any {
	if p == nil {
		p = map[string]any{}
	}
	if table, ok := ClaudeShaped[agent]; ok {
		hookEvent := s(p["hook_event_name"])
		kind := table.Get(hookEvent)
		if agent == "gemini" && hookEvent == "Notification" && p["notification_type"] == "ToolPermission" {
			kind = "waiting"
		}
		sid := s(p["session_id"])
		if kind == "" || sid == "" {
			return nil
		}
		ev := event{"agent": agent, "session_id": sid, "event": kind}
		ev.set("cwd", s(p["cwd"]))
		if kind == "prompt" {
			ev.set("prompt", s(p["prompt"]))
		}
		if strings.HasPrefix(kind, "tool_") || kind == "waiting" {
			tool := s(p["tool_name"])
			if tool == "" {
				tool = "tool"
			}
			ev["tool"] = tool
			id := s(p["tool_use_id"])
			if id == "" && agent == "gemini" {
				id = tool + "-" + pyStr(p["turn_id"])
			}
			ev.set("tool_use_id", id)
			if inp := dict(p["tool_input"]); inp != nil {
				ev.set("description", s(inp["description"])) // written by the model, like Bash's
			}
			if resp := dict(p["tool_response"]); kind == "tool_end" && resp != nil && truthy(resp["error"]) {
				ev["event"] = "tool_error"
			}
		}
		if strings.HasPrefix(kind, "subagent_") {
			ev.set("subagent_id", s(p["agent_id"]))
			ev.set("subagent_type", s(p["agent_type"]))
		}
		ev.set("model", s(p["model"]))
		if agent == "codex" && (kind == "turn_end" || kind == "tool_end" || kind == "session_end") {
			if tp := s(p["transcript_path"]); tp != "" {
				if usage := CodexUsage(tp, s(p["model"])); usage != nil {
					ev["usage"] = usage
				}
			}
		}
		return []map[string]any{ev}
	}
	switch agent {
	case "codex-notify": // legacy notify: one call per finished turn
		tid := s(p["thread-id"])
		if p["type"] != "agent-turn-complete" || tid == "" {
			return nil
		}
		ev := event{"agent": "codex", "session_id": tid, "event": "turn_end"}
		ev.set("cwd", s(p["cwd"]))
		return []map[string]any{ev}
	case "antigravity":
		kind := Antigravity.Get(s(p["hookEventName"]))
		sid := s(p["conversationId"])
		if kind == "" || sid == "" {
			return nil
		}
		ev := event{"agent": agent, "session_id": sid, "event": kind}
		cwd := s(p["cwd"])
		if cwd == "" {
			if ws, ok := p["workspacePaths"].([]any); ok && len(ws) > 0 {
				cwd = s(ws[0])
			}
		}
		ev.set("cwd", cwd)
		ev.set("model", s(p["modelName"]))
		if kind == "prompt" {
			ev.set("prompt", s(p["lastUserInput"]))
		}
		call := dict(p["toolCall"])
		if strings.HasPrefix(kind, "tool_") {
			tool := s(call["name"])
			if tool == "" {
				tool = "tool"
			}
			ev["tool"] = tool
			ev.set("tool_use_id", s(call["id"]))
			if kind == "tool_end" && truthy(p["error"]) {
				ev["event"] = "tool_error"
			}
		}
		return []map[string]any{ev}
	case "hermes":
		kind := Hermes.Get(s(p["hook_event_name"]))
		extra := dict(p["extra"])
		sid := s(p["session_id"])
		if sid == "" {
			sid = s(extra["session_id"])
		}
		if kind == "" || sid == "" {
			return nil
		}
		ev := event{"agent": agent, "session_id": sid, "event": kind}
		ev.set("cwd", s(p["cwd"]))
		ev.set("model", s(extra["model"]))
		if kind == "prompt" {
			ev.set("prompt", s(extra["user_message"]))
		}
		if strings.HasPrefix(kind, "tool_") {
			tool := s(p["tool_name"])
			if tool == "" {
				tool = s(extra["tool_name"])
			}
			if tool == "" {
				tool = "tool"
			}
			ev["tool"] = tool
		}
		if kind == "waiting" {
			ev["tool"] = "approval"
		}
		return []map[string]any{ev}
	}
	return nil
}

// CodexUsage returns the session token totals from the tail (last 512 KiB) of a Codex
// rollout file, or nil.
func CodexUsage(path, model string) map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil
	}
	start := size - 512*1024
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		raw := bytes.TrimRight(lines[i], "\r")
		if !bytes.Contains(raw, []byte("token")) && !bytes.Contains(raw, []byte("turn_context")) {
			continue
		}
		var decoded any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&decoded) != nil {
			continue
		}
		line := dict(store.Normalize(decoded))
		payload := dict(line["payload"])
		if payload == nil {
			continue
		}
		var total map[string]any
		switch {
		case line["type"] == "token_usage_record":
			total = dict(payload["thread_token_usage"])
			if m := s(payload["model"]); m != "" {
				model = m
			}
		case line["type"] == "event_msg" && payload["type"] == "token_count":
			total = dict(dict(payload["info"])["total_token_usage"])
		case line["type"] == "turn_context" && model == "":
			model = s(payload["model"])
			continue
		}
		if total == nil {
			continue
		}
		cached := toInt(total["cached_input_tokens"])
		input := toInt(total["input_tokens"]) - cached
		if input < 0 {
			input = 0
		}
		name := model
		if name == "" {
			name = "codex"
		}
		return map[string]any{
			"model":                 name,
			"input_tokens":          input,
			"output_tokens":         toInt(total["output_tokens"]),
			"cache_read_tokens":     cached,
			"cache_creation_tokens": toInt(total["cache_write_input_tokens"]),
		}
	}
	return nil
}

// AgentPID returns the agent process this hook runs under (the nearest ancestor matching
// its signature), or 0.
func AgentPID(agent string) int {
	want := agent
	if agent == "codex-notify" {
		want = "codex"
	}
	pid := os.Getppid()
	for i := 0; i < 12; i++ {
		if pid <= 1 {
			return 0
		}
		argv, ok := procs.Argv(pid)
		if !ok {
			return 0
		}
		if procs.Classify(argv) == want {
			return pid
		}
		pid = procs.ParentPID(pid)
	}
	return 0
}

// ParsePayload decodes a native payload; empty input and anything but a JSON object give
// an empty map. Numbers become int64 or float64.
func ParsePayload(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	m, ok := store.Normalize(v).(map[string]any)
	if !ok {
		return map[string]any{}, nil
	}
	return m, nil
}

// Events parses one native payload and converts it. session_start and prompt events get
// the pid of the agent process (AgentPID) when one is found. The payload is returned for
// DeliversAtStop. This is the first half of Python's adapters.run; the caller applies each
// event (agents pipeline) and handles Stop delivery.
func Events(agent string, raw []byte) ([]map[string]any, map[string]any, error) {
	payload, err := ParsePayload(raw)
	if err != nil {
		return nil, nil, err
	}
	evs := Convert(agent, payload)
	for _, ev := range evs {
		if ev["event"] == "session_start" || ev["event"] == "prompt" {
			if pid := AgentPID(agent); pid > 0 {
				ev["pid"] = pid
			}
		}
	}
	return evs, payload, nil
}

// DeliversAtStop reports whether waiting messages for this event's session are handed to
// the agent now: a turn end of an agent in StopDelivery whose Stop hook is not already
// continuing a turn. Read (and consume) the inbox only when this is true.
func DeliversAtStop(ev map[string]any, payload map[string]any) bool {
	agent, _ := ev["agent"].(string)
	return ev["event"] == "turn_end" && StopDelivery[agent] && !truthy(payload["stop_hook_active"])
}

// StopReply is the Stop hook output that continues the turn with the formatted messages
// (mail.format_messages), or nil when there are none.
func StopReply(inboxText string) []byte {
	if inboxText == "" {
		return nil
	}
	out, _ := json.Marshal(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}{"block", inboxText})
	return out
}

// InstalledAgents lists the agents whose home folder exists under home (auto-sync installs
// their adapters).
func InstalledAgents(home string) []string {
	checks := []struct {
		agent string
		paths []string
	}{
		{"codex", []string{".codex"}},
		{"gemini", []string{".gemini/settings.json", ".gemini/tmp"}},
		{"droid", []string{".factory"}},
		{"kiro", []string{".kiro"}},
		{"antigravity", []string{".gemini/antigravity", ".gemini/antigravity-cli", ".gemini/antigravity-ide"}},
		{"pi", []string{".pi/agent"}},
		{"opencode", []string{".config/opencode", ".local/share/opencode"}},
	}
	var out []string
	for _, c := range checks {
		for _, p := range c.paths {
			if _, err := os.Stat(filepath.Join(home, p)); err == nil {
				out = append(out, c.agent)
				break
			}
		}
	}
	return out
}
