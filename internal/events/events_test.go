package events_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/events"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/render"
)

var t0, _ = clock.Parse("2026-12-07T10:00:00+01:00")

func iso(minutes float64) string {
	return t0.Add(time.Duration(minutes * float64(time.Minute))).Format("2006-01-02T15:04:05-07:00")
}

func at(minutes float64) time.Time { return t0.Add(time.Duration(minutes * float64(time.Minute))) }

// repo makes <tmp>/devmonitor with a .git entry, like the Python tests' checkout.
func repo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "devmonitor")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

type evf func(name string, kv ...any) map[string]any

func evFor(cwd string) evf {
	return func(name string, kv ...any) map[string]any {
		e := map[string]any{"session_id": "abcdef1234", "cwd": cwd, "hook_event_name": name}
		for i := 0; i+1 < len(kv); i += 2 {
			e[kv[i].(string)] = kv[i+1]
		}
		return e
	}
}

func cfg(t *testing.T) *config.Config {
	c := config.Defaults()
	c.StateDir = filepath.Join(t.TempDir(), "state")
	c.TasksDir = filepath.Join(c.StateDir, "tasks.d")
	return c
}

func m(kv ...any) map[string]any {
	out := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func apply(s, e map[string]any, now string) { events.ApplyEvent(s, e, now, clock.Now().UnixMilli()) }

func tasks(out map[string]any) []map[string]any {
	var ts []map[string]any
	for _, x := range out["tasks"].([]any) {
		ts = append(ts, x.(map[string]any))
	}
	return ts
}

func TestTurnLifecycle(t *testing.T) {
	ev := evFor(repo(t))
	c := cfg(t)
	s := m("session_id", "abcdef1234")
	apply(s, ev("SessionStart", "source", "startup"), iso(0))
	if s["project"] != "devmonitor" {
		t.Fatalf("project %v", s["project"])
	}
	apply(s, ev("UserPromptSubmit", "prompt", "Fix the build\nmore"), iso(1))
	apply(s, ev("PreToolUse", "tool_name", "Bash", "tool_input", m("command", "cargo test", "description", "Run cargo test")), iso(2))
	out := render.RenderSession(c, s, at(3))
	main := tasks(out)[0]
	if main["title"] != "Fix the build" || main["state"] != "running" || !strings.Contains(main["note"].(string), "Bash: Run cargo test") {
		t.Fatalf("main task %v", main)
	}
	if out["owner"] != "devmonitor · abcdef12" {
		t.Fatalf("owner %v", out["owner"])
	}
	apply(s, ev("PermissionRequest", "tool_name", "Bash", "tool_input", m("command", "rm x")), iso(4))
	if st := tasks(render.RenderSession(c, s, t0))[0]["state"]; st != "blocked" {
		t.Fatalf("state %v", st)
	}
	apply(s, ev("PostToolUse", "tool_name", "Bash", "tool_input", m()), iso(5))
	if s["phase"] != "working" {
		t.Fatalf("phase %v", s["phase"])
	}
	apply(s, ev("Stop"), iso(6))
	if st := tasks(render.RenderSession(c, s, t0))[0]["state"]; st != "done" {
		t.Fatalf("state %v", st)
	}
}

func TestQuietNote(t *testing.T) {
	ev := evFor(repo(t))
	s := m("session_id", "abcdef1234")
	apply(s, ev("UserPromptSubmit", "prompt", "long build"), iso(0))
	note := tasks(render.RenderSession(cfg(t), s, at(25)))[0]["note"].(string)
	if !strings.Contains(note, "seit 25 min kein Event") {
		t.Fatal(note)
	}
}

func TestTodosAndTaskTools(t *testing.T) {
	ev := evFor(repo(t))
	s := m("session_id", "abcdef1234")
	todos := []any{
		m("content", "Write tests", "status", "completed", "activeForm", "Writing tests"),
		m("content", "Ship it", "status", "in_progress", "activeForm", "Shipping it"),
		m("content", "Tell user", "status", "pending", "activeForm", "Telling"),
	}
	apply(s, ev("PostToolUse", "tool_name", "TodoWrite", "tool_input", m("todos", todos)), iso(0))
	apply(s, ev("PostToolUse", "tool_name", "TaskCreate", "tool_input", m("subject", "Gate"),
		"tool_response", m("task", m("id", "7", "subject", "Gate"))), iso(1))
	apply(s, ev("PostToolUse", "tool_name", "TaskUpdate", "tool_input", m("taskId", "7", "status", "in_progress")), iso(2))
	ts := tasks(render.RenderSession(cfg(t), s, t0))[1:]
	var got [][2]any
	for _, x := range ts {
		got = append(got, [2]any{x["title"], x["state"]})
	}
	want := [][2]any{{"Write tests", "done"}, {"Ship it", "running"}, {"Tell user", "queued"}, {"Gate", "running"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	if ts[1]["note"] != "Shipping it" {
		t.Fatal(ts[1])
	}
	apply(s, ev("PostToolUse", "tool_name", "TaskUpdate", "tool_input", m("taskId", "7", "status", "deleted")), iso(3))
	if _, ok := s["tasks"].(map[string]any)["7"]; ok {
		t.Fatal("task 7 still there")
	}
}

func TestSubagents(t *testing.T) {
	ev := evFor(repo(t))
	c := cfg(t)
	s := m("session_id", "abcdef1234")
	apply(s, ev("PreToolUse", "tool_name", "Agent", "tool_input", m("description", "Search repos", "subagent_type", "Explore")), iso(0))
	apply(s, ev("SubagentStart", "agent_id", "a1", "agent_type", "Explore"), iso(1))
	apply(s, ev("PreToolUse", "agent_id", "a1", "tool_name", "Grep", "tool_input", m("pattern", "foo")), iso(2))
	agent := tasks(render.RenderSession(c, s, t0))[1]
	if agent["title"] != "Agent: Search repos" || agent["state"] != "running" || !strings.Contains(agent["note"].(string), "Grep foo") {
		t.Fatal(agent)
	}
	apply(s, ev("SubagentStop", "agent_id", "a1", "agent_type", "Explore"), iso(3))
	if st := tasks(render.RenderSession(c, s, at(5)))[1]["state"]; st != "done" {
		t.Fatal(st)
	}
	// Finished agents drop out after keep_agents.
	if n := len(tasks(render.RenderSession(c, s, at(180)))); n != 1 {
		t.Fatal(n)
	}
}

func TestPromptTitles(t *testing.T) {
	cross := "<cross-session-message from=\"uds:/run/x.sock\" from-name=\"devmonitor\" from-mode=\"bypass\">\n" +
		"devmonitor is live: hooks are in.\nmore</cross-session-message>"
	cases := map[string]string{
		cross: "Nachricht von devmonitor: devmonitor is live: hooks are in.",
		"<command-name>/rename</command-name>\n<command-message>rename</command-message>\n<command-args>devmonitor</command-args>": "/rename devmonitor",
		"<system-reminder>ctx\nlines</system-reminder>\n\nFix the <b>build</b>":                                                    "Fix the build",
	}
	for in, want := range cases {
		if got := events.PromptTitle(in, 120); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
	long := events.PromptTitle(strings.Repeat("x", 300), 120)
	if !strings.HasSuffix(long, "…") || pyval.RuneLen(long) != 120 {
		t.Fatal(long)
	}
}

func TestTaskNotificationTitle(t *testing.T) {
	note := `<task-notification> <task-id>bi567qaf3</task-id> <tool-use-id>toolu_1</tool-use-id> ` +
		`<output-file>/tmp/x/tasks/bi567qaf3.output</output-file> <status>failed</status> ` +
		`<summary>Background command "Push rebased branch and run gate" failed with exit code 1</summary>` +
		`</task-notification>`
	if got := events.PromptTitle(note, 120); got != "Hintergrundaufgabe failed: Push rebased branch and run gate" {
		t.Fatal(got)
	}
	if got := events.PromptTitle("<task-notification><task-id>x1</task-id></task-notification>", 120); got != "Hintergrundaufgabe beendet" {
		t.Fatal(got)
	}
}

func TestDescribeTool(t *testing.T) {
	if got := events.DescribeTool("mcp__github__create_pr", m(), ""); got != "github: create_pr" {
		t.Fatal(got)
	}
	if got := events.DescribeTool("Edit", m("file_path", "/a/b/c.py"), "/a"); got != "Edit b/c.py" {
		t.Fatal(got)
	}
}

func TestRuns(t *testing.T) {
	ev := evFor(repo(t))
	c := cfg(t)
	s := m("session_id", "abcdef1234")
	events.ApplyEvent(s, ev("UserPromptSubmit", "prompt", "first"), iso(0), 0)
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Read", "tool_use_id", "u1", "tool_input", m("file_path", "/a")), iso(1), 1000)
	events.ApplyEvent(s, ev("PermissionRequest", "tool_name", "Read", "tool_input", m()), iso(1), 1000)
	last := func() map[string]any { r := s["runs"].([]any); return r[len(r)-1].(map[string]any) }
	if last()["outcome"] != "waiting" {
		t.Fatal(last())
	}
	events.ApplyEvent(s, ev("PostToolUse", "tool_name", "Read", "tool_use_id", "u1", "tool_input", m()), iso(2), 3500)
	if last()["outcome"] != "running" {
		t.Fatal(last())
	}
	events.ApplyEvent(s, ev("Stop"), iso(3), 4000)
	events.ApplyEvent(s, ev("UserPromptSubmit", "prompt", "second"), iso(4), 5000)
	events.ApplyEvent(s, ev("UserPromptSubmit", "prompt", "third"), iso(5), 6000) // second never stopped
	events.ApplyEvent(s, ev("StopFailure", "error", "overloaded"), iso(6), 7000)
	out := render.RenderSession(c, s, at(10))
	var got [][3]any
	for _, x := range out["runs"].([]any) {
		r := x.(map[string]any)
		got = append(got, [3]any{r["summary"], r["outcome"], pyval.Int(r["tool_calls"])})
	}
	want := [][3]any{{"first", "success", int64(1)}, {"second", "failed", int64(0)}, {"third", "failed", int64(0)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	if out["runs"].([]any)[0].(map[string]any)["ended_at"] != iso(3) {
		t.Fatal(out["runs"])
	}
	// Runs older than 24 h drop out.
	if n := len(render.RenderSession(c, s, at(30*60))["runs"].([]any)); n != 0 {
		t.Fatal(n)
	}
}

func TestToolCallsAreSecretSafe(t *testing.T) {
	dir := repo(t)
	ev := evFor(dir)
	s := m("session_id", "abcdef1234")
	secret := "curl -H 'Authorization: Bearer sk-SECRET' https://x.example/?token=SECRET"
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Bash", "tool_use_id", "b1", "tool_input", m("command", secret)), iso(0), 0)
	events.ApplyEvent(s, ev("PostToolUseFailure", "tool_name", "Bash", "tool_use_id", "b1", "tool_input", m("command", secret),
		"error", "token SECRET rejected"), iso(0), 250)
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "WebFetch", "tool_use_id", "w1",
		"tool_input", m("url", "https://x.example/?key=SECRET")), iso(1), 300)
	events.ApplyEvent(s, ev("PostToolUse", "tool_name", "WebFetch", "tool_use_id", "w1", "tool_input", m(),
		"tool_response", "SECRET body"), iso(1), 900)
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Edit", "tool_use_id", "e1",
		"tool_input", m("file_path", filepath.Join(dir, "x.py"), "new_string", "SECRET")), iso(2), 1000)
	out := render.RenderSession(cfg(t), s, t0)
	data, _ := json.Marshal(out)
	if strings.Contains(string(data), "SECRET") {
		t.Fatal(string(data))
	}
	calls := out["tool_calls"].([]any)
	var got [][3]any
	for _, x := range calls {
		c := x.(map[string]any)
		got = append(got, [3]any{c["tool"], c["status"], c["summary"]})
	}
	want := [][3]any{{"Bash", "error", "Bash"}, {"WebFetch", "success", "WebFetch"}, {"Edit", "running", "x.py"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	c0, c1 := calls[0].(map[string]any), calls[1].(map[string]any)
	if pyval.Int(c0["duration_ms"]) != 250 || c0["error"] != "Tool fehlgeschlagen" || pyval.Int(c1["duration_ms"]) != 600 {
		t.Fatal(calls)
	}
	if _, ok := c0["started_ms"]; ok {
		t.Fatal("started_ms leaked")
	}
}

func TestAsyncOutOfOrder(t *testing.T) {
	ev := evFor(repo(t))
	s := m("session_id", "abcdef1234")
	events.ApplyEvent(s, ev("UserPromptSubmit", "prompt", "go"), iso(0), 1000)
	// PostToolUse (started at 1500) wins the lock before its PreToolUse (started at 1200).
	events.ApplyEvent(s, ev("PostToolUse", "tool_name", "Read", "tool_use_id", "r1", "tool_input", m()), iso(0), 1500)
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Read", "tool_use_id", "r1", "tool_input", m("file_path", "/x")), iso(0), 1200)
	lastOf := func(k string) map[string]any { l := s[k].([]any); return l[len(l)-1].(map[string]any) }
	call := lastOf("tool_calls")
	if call["status"] != "success" || pyval.Int(call["duration_ms"]) != 300 {
		t.Fatal(call)
	}
	if len(s["early_done"].(map[string]any)) != 0 {
		t.Fatal(s["early_done"])
	}
	// Stop arrives, then a late PreToolUse from before it: the session stays idle.
	events.ApplyEvent(s, ev("Stop"), iso(1), 2000)
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Bash", "tool_use_id", "b9", "tool_input", m("description", "late")), iso(1), 1900)
	if s["phase"] != "idle" || s["activity"] != nil || lastOf("runs")["outcome"] != "success" {
		t.Fatal(s)
	}
	if lastOf("tool_calls")["id"] != "b9" { // bookkeeping still applied
		t.Fatal(lastOf("tool_calls"))
	}
	// A late PermissionRequest does not reopen "waiting" after newer events.
	events.ApplyEvent(s, ev("UserPromptSubmit", "prompt", "again"), iso(2), 3000)
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Read", "tool_use_id", "r2", "tool_input", m()), iso(2), 3200)
	events.ApplyEvent(s, ev("PermissionRequest", "tool_name", "Read", "tool_input", m()), iso(2), 3100)
	if s["phase"] != "working" || lastOf("runs")["outcome"] != "running" {
		t.Fatal(s)
	}
}

func TestToolCallsCapped(t *testing.T) {
	ev := evFor(repo(t))
	s := m("session_id", "abcdef1234")
	for i := 0; i < 15; i++ {
		id := pyval.Str(int64(i))
		events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Grep", "tool_use_id", "g"+id, "tool_input", m("pattern", "p"+id)), iso(0), int64(i))
	}
	var got []string
	for _, x := range s["tool_calls"].([]any) {
		got = append(got, x.(map[string]any)["summary"].(string))
	}
	var want []string
	for i := 5; i < 15; i++ {
		want = append(want, "p"+pyval.Str(int64(i)))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestTitlesPhantomsAndOrder(t *testing.T) {
	ev := evFor(repo(t))
	s := m("session_id", "abcdef1234")
	events.ApplyEvent(s, ev("PreToolUse", "tool_name", "Agent", "tool_input", m(
		"description", "Research hooks", "subagent_type", "general-purpose", "prompt", "x")), iso(0), 1)
	// Stop overtakes Start (async hooks): stays done, still gets its title.
	events.ApplyEvent(s, ev("SubagentStop", "agent_id", "a1", "agent_type", "general-purpose"), iso(1), 3)
	events.ApplyEvent(s, ev("SubagentStart", "agent_id", "a1", "agent_type", "general-purpose"), iso(1), 2)
	agents := s["agents"].(map[string]any)
	a1 := agents["a1"].(map[string]any)
	if a1["title"] != "Research hooks" || a1["state"] != "done" {
		t.Fatal(a1)
	}
	// Claude Code's internal helpers: Stop only, no type.
	events.ApplyEvent(s, ev("SubagentStop", "agent_id", "p1", "agent_type", ""), iso(2), 4)
	if _, ok := agents["p1"]; ok {
		t.Fatal("phantom listed")
	}
	agents["old"] = m("title", "subagent", "type", "", "state", "done", "ended", iso(2))
	agents["a2"] = m("title", "Old work", "type", "x", "state", "done", "ended", iso(-2000))
	dropped := events.PruneAgents(s, at(3), 24*3600)
	sort.Strings(dropped)
	if !reflect.DeepEqual(dropped, []string{"a2", "old"}) {
		t.Fatal(dropped)
	}
	if len(agents) != 1 || agents["a1"] == nil {
		t.Fatal(agents)
	}
}

func TestNestedAgentParent(t *testing.T) {
	ev := evFor(repo(t))
	s := m("session_id", "abcdef1234")
	apply(s, ev("PreToolUse", "tool_name", "Agent", "tool_input", m("description", "outer")), iso(0))
	apply(s, ev("SubagentStart", "agent_id", "a1", "agent_type", "general"), iso(0))
	apply(s, ev("PreToolUse", "agent_id", "a1", "tool_name", "Agent", "tool_input", m("description", "inner")), iso(1))
	apply(s, ev("SubagentStart", "agent_id", "a2", "agent_type", "general"), iso(1))
	byID := map[string]map[string]any{}
	for _, x := range tasks(render.RenderSession(cfg(t), s, t0)) {
		if x["kind"] == "agent" {
			byID[x["agent_id"].(string)] = x
		}
	}
	if byID["a1"]["parent_agent_id"] != nil || byID["a2"]["parent_agent_id"] != "a1" || byID["a2"]["title"] != "Agent: inner" {
		t.Fatal(byID)
	}
}

func TestProjectRootAndPaths(t *testing.T) {
	dir := repo(t)
	sub := filepath.Join(dir, "a", "b")
	if got := events.ProjectRoot(sub + "/"); got != dir {
		t.Fatalf("%s != %s", got, dir)
	}
	if got := events.ProjectRoot("/nonexistent-x//y/./z/"); got != "/nonexistent-x/y/z" {
		t.Fatal(got)
	}
	t.Setenv("HOME", "/home/u")
	if got := events.ToolDetail("Read", m("file_path", "/home/u/x/y.txt"), "/other"); got != "~/x/y.txt" {
		t.Fatal(got)
	}
	if got := events.ToolDetail("WebFetch", m("url", "https://secret"), ""); got != "" {
		t.Fatal(got)
	}
}
