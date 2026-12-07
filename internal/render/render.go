// Package render turns session state into the dashboard's task file format.
//
// opngw-dashboard reads data/tasks.d/*.json:
//
//	{"owner", "updated", "tasks": [{title, state, note?, estimate_min?, started?}]}
//
// with state one of running | blocked | queued | done. Extra keys are ignored by the
// dashboard; devmonitor marks its files with "generator": "devmonitor".
package render

import (
	"math"
	"path/filepath"
	"sort"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/events"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/store"
	"github.com/benouarets-dev/devmonitor/internal/usage"
)

// Generator marks devmonitor's task files.
const Generator = "devmonitor"

const isoLayout = "2006-01-02T15:04:05-07:00"

// RunWindow is how long (seconds) finished runs stay in the output.
const RunWindow = 24 * 3600

// AgeSeconds is the time from the ISO timestamp value to now; ok is false when value is not a
// parsable non-empty string.
func AgeSeconds(value any, now time.Time) (float64, bool) {
	s, isStr := value.(string)
	if !isStr || s == "" {
		return 0, false
	}
	return clock.AgeSeconds(s, now)
}

// Minutes renders a duration as "N min", or "N h" from 120 minutes on.
func Minutes(seconds float64) string {
	m := int64(math.Floor(seconds / 60))
	if m < 120 {
		return pyval.Str(m) + " min"
	}
	return pyval.Str(floorDiv(m, 60)) + " h"
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// OutputName is the task file name of a session.
func OutputName(cfg *config.Config, session map[string]any) string {
	project := store.SafeName(pyval.Str(pyval.Or(session["project"], "session")))
	return cfg.Prefix + project + "-" + pyval.Cut(store.SafeName(pyval.Str(session["session_id"])), 8) + ".json"
}

// OutputPath is the task file of a session in cfg.TasksDir.
func OutputPath(cfg *config.Config, session map[string]any) string {
	return filepath.Join(cfg.TasksDir, OutputName(cfg, session))
}

// Owner is the Claude session name when known (what other sessions address), else
// "project · id8".
func Owner(session map[string]any) string {
	if pyval.Truthy(session["name"]) {
		return pyval.Str(session["name"])
	}
	return pyval.Str(pyval.Or(session["project"], "session")) + " · " + pyval.Cut(pyval.Str(session["session_id"]), 8)
}

// SessionTask is the session's own task (always first in the file).
func SessionTask(cfg *config.Config, session map[string]any, now time.Time) map[string]any {
	project := pyval.Or(session["project"], "session")
	phase := pyval.Or(session["phase"], "idle")
	// Cleaned again here so titles stored before a cleaner fix get repaired too.
	title := events.PromptTitle(session["prompt"], 120)
	if title == "" {
		title = "Claude-Session in " + pyval.Str(project)
	}
	task := map[string]any{"title": title, "kind": "session", "phase": phase, "updated_at": session["last_event"]}
	quiet, _ := AgeSeconds(session["last_event"], now)

	var note string
	switch {
	case pyval.EqualStr(phase, "working"):
		task["state"] = "running"
		note = pyval.Str(pyval.Or(session["activity"], "denkt nach"))
		if quiet >= cfg.QuietAfter {
			note += " · seit " + Minutes(quiet) + " kein Event"
		}
		task["started"] = pyval.Or(session["turn_started"], session["started"])
	case pyval.EqualStr(phase, "waiting"):
		task["state"] = "blocked"
		note = pyval.Str(pyval.Or(session["waiting_reason"], "wartet auf den Nutzer"))
		task["started"] = pyval.Or(session["turn_started"], session["started"])
	case pyval.EqualStr(phase, "ended"):
		task["state"] = "done"
		note = "Session beendet"
		if pyval.Truthy(session["end_reason"]) {
			note += " (" + pyval.Str(session["end_reason"]) + ")"
		}
	default:
		task["state"] = "done"
		note = "Runde fertig · wartet auf den nächsten Prompt"
	}
	if tools := session["tools"]; pyval.Truthy(tools) {
		note += " · Tool-Aufrufe: " + pyval.Str(tools)
	}
	task["note"] = note
	return task
}

// AgentTasks are the subagent tasks: running first, then by start time. Finished agents drop
// out after cfg.KeepAgents. Ties keep agent id order (Go maps have no insertion order).
func AgentTasks(cfg *config.Config, session map[string]any, now time.Time) []map[string]any {
	agents := pyval.Map(session["agents"])
	out := []map[string]any{}
	for _, id := range pyval.SortedKeys(agents) {
		a := pyval.Map(agents[id])
		if a == nil {
			a = map[string]any{}
		}
		if pyval.EqualStr(a["state"], "done") {
			if age, ok := AgeSeconds(a["ended"], now); ok && age > cfg.KeepAgents {
				continue
			}
		}
		state := "done"
		if pyval.EqualStr(a["state"], "running") {
			state = "running"
		}
		task := map[string]any{
			"title":           "Agent: " + pyval.Str(pyval.Or(a["title"], a["type"], "subagent")),
			"state":           state,
			"kind":            "agent",
			"agent_id":        id,
			"parent_agent_id": a["parent"],
			"model":           a["model"],
			"updated_at":      pyval.Or(a["updated"], a["ended"], a["started"]),
		}
		note := ""
		for _, x := range []any{a["type"], a["activity"]} {
			if pyval.Truthy(x) {
				if note != "" {
					note += " · "
				}
				note += pyval.Str(x)
			}
		}
		if note != "" {
			task["note"] = note
		}
		if pyval.Truthy(a["started"]) {
			task["started"] = a["started"]
		}
		out = append(out, task)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := out[i]["state"] != "running", out[j]["state"] != "running"
		if ri != rj {
			return !ri
		}
		return pyval.StrOr(out[i]["started"]) < pyval.StrOr(out[j]["started"])
	})
	return out
}

// TodoTasks are the TodoWrite todos followed by the TaskCreate tasks. Tasks come in id order
// (numeric ids by value): Go maps have no insertion order.
func TodoTasks(session map[string]any) []map[string]any {
	items := []map[string]any{}
	for _, x := range pyval.List(session["todos"]) {
		if t := pyval.Map(x); t != nil {
			items = append(items, t)
		}
	}
	tasks := pyval.Map(session["tasks"])
	for _, id := range taskOrder(tasks) {
		if t := pyval.Map(tasks[id]); t != nil {
			items = append(items, t)
		}
	}
	out := []map[string]any{}
	for _, t := range items {
		state := pyval.Or(t["state"], "queued")
		task := map[string]any{"title": pyval.Or(t["title"], "(untitled)"), "state": state, "kind": "todo", "updated_at": t["updated"]}
		if pyval.EqualStr(state, "running") && pyval.Truthy(t["label"]) && !pyval.Equal(t["label"], t["title"]) {
			task["note"] = t["label"]
		}
		if pyval.Truthy(t["started"]) {
			task["started"] = t["started"]
		}
		out = append(out, task)
	}
	return out
}

func taskOrder(tasks map[string]any) []string {
	keys := pyval.SortedKeys(tasks)
	num := func(s string) (int64, bool) {
		if s == "" || len(s) > 18 {
			return 0, false
		}
		var n int64
		for _, c := range s {
			if c < '0' || c > '9' {
				return 0, false
			}
			n = n*10 + int64(c-'0')
		}
		return n, true
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, aok := num(keys[i])
		b, bok := num(keys[j])
		if aok && bok {
			return a < b
		}
		return aok && !bok
	})
	return keys
}

// Runs are the session's runs of the last RunWindow (open runs always), as copies.
func Runs(session map[string]any, now time.Time) []any {
	out := []any{}
	for _, x := range pyval.List(session["runs"]) {
		r := pyval.Map(x)
		if r == nil {
			continue
		}
		age, ok := AgeSeconds(pyval.Or(r["ended_at"], r["started_at"]), now)
		if pyval.Truthy(r["ended_at"]) && ok && age > RunWindow {
			continue
		}
		c := map[string]any{}
		for k, v := range r {
			c[k] = v
		}
		out = append(out, c)
	}
	return out
}

// ToolCalls are the session's last tool calls without the internal started_ms.
func ToolCalls(session map[string]any) []any {
	out := []any{}
	for _, x := range pyval.List(session["tool_calls"]) {
		c := pyval.Map(x)
		if c == nil {
			continue
		}
		cp := map[string]any{}
		for k, v := range c {
			if k != "started_ms" {
				cp[k] = v
			}
		}
		out = append(out, cp)
	}
	return out
}

func taskList(ts []map[string]any) []any {
	out := make([]any, len(ts))
	for i, t := range ts {
		out[i] = t
	}
	return out
}

// RenderSession is the task file of a hooked (or adapter-fed) session at time now.
func RenderSession(cfg *config.Config, session map[string]any, now time.Time) map[string]any {
	tasks := []map[string]any{SessionTask(cfg, session, now)}
	tasks = append(tasks, AgentTasks(cfg, session, now)...)
	tasks = append(tasks, TodoTasks(session)...)
	source, ok := session["source_kind"]
	if !ok {
		source = "hooks"
	}
	var usageOut any
	if u := Usage(cfg, session); u != nil {
		usageOut = u
	}
	return map[string]any{
		"owner":        Owner(session),
		"updated":      session["last_event"],
		"generator":    Generator,
		"host":         cfg.Host,
		"agent":        pyval.Or(session["agent"], "claude"),
		"session_id":   session["session_id"],
		"session_name": session["name"],
		"project_dir":  session["project_dir"],
		"source":       source,
		"tasks":        taskList(tasks),
		"runs":         Runs(session, now),
		"tool_calls":   ToolCalls(session),
		"usage":        usageOut,
	}
}

// Usage is the session's usage summary: reported totals for other agents, else the stored
// transcript sums. nil when nothing was counted.
func Usage(cfg *config.Config, session map[string]any) map[string]any {
	if pyval.Truthy(session["agent_usage"]) {
		return usage.AgentSummary(session)
	}
	return usage.Summary(store.ReadMap(usage.Path(cfg, pyval.Str(session["session_id"]))))
}

var registryState = map[string]string{"busy": "running", "idle": "done", "waiting": "blocked"}

func rootOf(cwd string) any {
	if cwd == "" {
		return nil
	}
	return events.ProjectRoot(cwd)
}

// RegistrySession is the minimal session state for a live session that has sent no hook event
// yet.
func RegistrySession(entry map[string]any) map[string]any {
	cwd := pyval.StrOr(entry["cwd"])
	root := rootOf(cwd)
	var project any
	if root != nil {
		project = pyval.PathName(root.(string))
	}
	var last any
	if updated := pyval.Or(entry["updatedAt"], entry["startedAt"]); pyval.Truthy(updated) {
		last = clock.FromMillis(int64(math.Floor(pyval.Float(updated))))
	}
	return map[string]any{
		"session_id":      entry["sessionId"],
		"name":            entry["name"],
		"project":         project,
		"project_dir":     root,
		"cwd":             cwd,
		"last_event":      last,
		"registry_status": entry["status"],
		"source_kind":     "registry",
	}
}

// RenderRegistrySession is the task file of a registry-only session.
func RenderRegistrySession(session map[string]any, host string) map[string]any {
	status := pyval.Str(pyval.Or(session["registry_status"], "unknown"))
	state, ok := registryState[status]
	if !ok {
		state = "running"
	}
	task := map[string]any{
		"title":      "Claude-Session " + pyval.Str(pyval.Or(session["name"], pyval.Cut(pyval.Str(session["session_id"]), 8))),
		"state":      state,
		"kind":       "session",
		"phase":      status,
		"note":       "Status " + status + " · keine devmonitor-Hooks in dieser Session",
		"updated_at": session["last_event"],
	}
	return map[string]any{
		"owner":        Owner(session),
		"updated":      session["last_event"],
		"generator":    Generator,
		"host":         host,
		"agent":        "claude",
		"session_id":   session["session_id"],
		"session_name": session["name"],
		"project_dir":  session["project_dir"],
		"source":       "registry",
		"tasks":        []any{task},
	}
}

// AgentTitles are the display names of other coding agents.
var AgentTitles = map[string]string{"codex": "Codex", "pi": "Pi", "hermes": "Hermes", "antigravity": "Antigravity",
	"gemini": "Gemini CLI", "opencode": "OpenCode", "aider": "Aider", "cursor": "Cursor Agent",
	"amp": "Amp", "qwen": "Qwen Code", "crush": "Crush", "droid": "Factory Droid", "kiro": "Kiro"}

// AgentTitle is the display name of an agent (its id when unknown).
func AgentTitle(agent string) string {
	if t, ok := AgentTitles[agent]; ok {
		return t
	}
	return agent
}

// ProcessSession is the minimal session state for an agent seen only as a running process.
// proc holds pid, agent and cwd.
func ProcessSession(proc map[string]any, now time.Time) map[string]any {
	cwd := pyval.StrOr(proc["cwd"])
	root := rootOf(cwd)
	var project any
	if root != nil {
		project = pyval.PathName(root.(string))
	}
	return map[string]any{
		"session_id":  pyval.Str(proc["agent"]) + "-pid" + pyval.Str(proc["pid"]),
		"agent":       proc["agent"],
		"pid":         proc["pid"],
		"project":     project,
		"project_dir": root,
		"cwd":         cwd,
		"last_event":  now.Format(isoLayout), // in now's own zone, like datetime.isoformat
	}
}

// RenderProcessSession is the task file of a process-only agent session.
func RenderProcessSession(session map[string]any, host string) map[string]any {
	title := AgentTitle(pyval.Str(session["agent"]))
	where := pyval.Or(session["project"], "pid "+pyval.Str(session["pid"]))
	return map[string]any{
		"owner":        title + " · " + pyval.Str(where),
		"updated":      session["last_event"],
		"generator":    Generator,
		"host":         host,
		"agent":        session["agent"],
		"session_id":   session["session_id"],
		"session_name": nil,
		"project_dir":  session["project_dir"],
		"source":       "process",
		"tasks": []any{map[string]any{
			"title":      title + "-Session in " + pyval.Str(pyval.Or(session["project"], session["cwd"], "?")),
			"state":      "running",
			"kind":       "session",
			"phase":      "unknown",
			"note":       "Prozess erkannt · kein devmonitor-Adapter",
			"updated_at": session["last_event"],
		}},
	}
}
