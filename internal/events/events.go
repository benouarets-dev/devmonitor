// Package events applies one Claude Code hook event to a session state map.
//
// Session state (stored per session id):
//
//	project, cwd, started, last_event, ended, phase (working|waiting|idle|ended),
//	prompt, turn_started, activity, waiting_reason, tools,
//	todos: [{title, state, started}], tasks: {id: {title, state, started}},
//	agents: {agent_id: {title, type, state, started, ended, activity}},
//	pending_agents: [{description, type}]
package events

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// Phases are the session phases.
var Phases = []string{"working", "waiting", "idle", "ended"}

// MaxRuns is the number of runs a session keeps.
const MaxRuns = 50

// MaxToolCalls is the number of tool calls a session keeps.
const MaxToolCalls = 10

// RunBoundaries are the events that open or close a run; they always apply, even late.
var RunBoundaries = []string{"UserPromptSubmit", "Stop", "StopFailure", "SessionEnd", "SessionStart"}

var phaseKeys = []string{"phase", "activity", "waiting_reason", "turn_started"}

// Short collapses whitespace in str(text or "") and cuts it to limit characters with "…".
func Short(text any, limit int) string {
	s := strings.Join(pyval.Fields(pyval.StrOr(text)), " ")
	if pyval.RuneLen(s) <= limit {
		return s
	}
	return pyval.Cut(s, limit-1) + "…"
}

// FirstLine is the first non-blank line of str(text or ""), shortened to limit.
func FirstLine(text any, limit int) string {
	for _, line := range pyval.SplitLines(pyval.StrOr(text)) {
		if pyval.Strip(line) != "" {
			return Short(line, limit)
		}
	}
	return ""
}

// Python's \w, \s and \b are Unicode-aware; these classes mirror them for RE2.
const (
	wordClass  = `\p{L}\p{N}_`
	spaceClass = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\p{Z}`
)

type patternSet struct {
	drop, tag, cross, attr, cmdName, cmdArgs, taskNote, taskStatus, taskSummary, quoted, hashID *regexp.Regexp
}

var (
	patternsOnce sync.Once
	pats         patternSet
)

// patterns are compiled on first use: most hook events never need them.
func patterns() *patternSet {
	patternsOnce.Do(func() {
		// "<name\b[^>]*>": the tag name is followed by ">" or a non-word character.
		open := func(name string) string { return `<` + name + `((?:[^>` + wordClass + `][^>]*)?)>` }
		var drops []string
		for _, n := range []string{"system-reminder", "local-command-stdout", "local-command-stderr", "command-message"} {
			drops = append(drops, open(n)+`.*?</`+n+`>`)
		}
		pats = patternSet{
			// Blocks that are context for the model, not what the user asked: dropped with content.
			drop:        regexp.MustCompile(`(?s)` + strings.Join(drops, "|")),
			tag:         regexp.MustCompile(`</?[A-Za-z][` + wordClass + `:-]*(?:[` + spaceClass + `][^<>]*)?/?>`),
			cross:       regexp.MustCompile(`(?s)` + open("cross-session-message") + `(.*?)(?:</cross-session-message>|\n?\z)`),
			attr:        regexp.MustCompile(`([` + wordClass + `-]+)="([^"]*)"`),
			cmdName:     regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>`),
			cmdArgs:     regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`),
			taskNote:    regexp.MustCompile(`(?s)<task-notification>(.*?)(?:</task-notification>|\n?\z)`),
			taskStatus:  regexp.MustCompile(`(?s)<status>(.*?)</status>`),
			taskSummary: regexp.MustCompile(`(?s)<summary>(.*?)</summary>`),
			quoted:      regexp.MustCompile(`"([^"]{1,200})"`),
			hashID:      regexp.MustCompile(`#(\p{Nd}+)`),
		}
	})
	return &pats
}

func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// firstNumberWord is Python's re.search(r"\b(\d+)\b"): the first word made only of digits.
func firstNumberWord(s string) (string, bool) {
	rs := []rune(s)
	for i := 0; i < len(rs); {
		if !isWord(rs[i]) {
			i++
			continue
		}
		j := i
		digits := true
		for j < len(rs) && isWord(rs[j]) {
			if !isDigit(rs[j]) {
				digits = false
			}
			j++
		}
		if digits {
			return string(rs[i:j]), true
		}
		i = j
	}
	return "", false
}

func isDigit(r rune) bool { return unicode.IsDigit(r) }

func stripTags(p *patternSet, s string) string {
	return p.tag.ReplaceAllLiteralString(p.drop.ReplaceAllLiteralString(s, ""), "")
}

// PromptTitle is a clean one-line title from a UserPromptSubmit prompt.
//
// Slash commands become "/cmd args", cross-session messages "Message from <name>: <first
// line>", task notifications "Background task <status>: <description>", wrapper tags are
// stripped and system reminders dropped.
func PromptTitle(prompt any, limit int) string {
	text := pyval.StrOr(prompt)
	if !strings.Contains(text, "<") {
		return FirstLine(text, limit)
	}
	p := patterns()
	if m := p.cmdName.FindStringSubmatch(text); m != nil {
		name := pyval.Strip(m[1])
		if !strings.HasPrefix(name, "/") {
			name = "/" + name
		}
		args := ""
		if a := p.cmdArgs.FindStringSubmatch(text); a != nil {
			args = FirstLine(a[1], 120)
		}
		return Short(pyval.Strip(name+" "+args), limit)
	}
	if m := p.taskNote.FindStringSubmatch(text); m != nil {
		// A background task finished: never show its id or output path, only the status
		// and its description (the quoted part of the summary).
		body := m[1]
		label := ""
		if s := p.taskSummary.FindStringSubmatch(body); s != nil {
			if q := p.quoted.FindStringSubmatch(s[1]); q != nil {
				label = q[1]
			} else {
				label = FirstLine(s[1], 120)
			}
		}
		state := "beendet"
		if st := p.taskStatus.FindStringSubmatch(body); st != nil {
			state = FirstLine(st[1], 120)
		}
		if label != "" {
			return Short("Hintergrundaufgabe "+state+": "+label, limit)
		}
		return Short("Hintergrundaufgabe "+state, limit)
	}
	if m := p.cross.FindStringSubmatch(text); m != nil {
		attrs := map[string]string{}
		for _, a := range p.attr.FindAllStringSubmatch(m[1], -1) {
			attrs[a[1]] = a[2]
		}
		sender := attrs["from-name"]
		if sender == "" {
			sender = attrs["from"]
		}
		if sender == "" {
			sender = "einer anderen Session"
		}
		body := FirstLine(stripTags(p, m[2]), limit)
		if body != "" {
			return Short("Nachricht von "+sender+": "+body, limit)
		}
		return Short("Nachricht von "+sender, limit)
	}
	return FirstLine(stripTags(p, text), limit)
}

// ProjectRoot is the nearest parent of cwd with a .git entry, else cwd itself (cleaned like
// pathlib).
func ProjectRoot(cwd string) string {
	parents := pyval.PathParents(cwd)
	for _, c := range parents {
		if _, err := os.Stat(filepath.Join(c, ".git")); err == nil {
			return c
		}
	}
	return parents[0]
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

func rel(path any, cwd string) string {
	s := pyval.StrOr(path)
	if cwd != "" {
		c := strings.TrimRight(cwd, "/")
		if strings.HasPrefix(s, c+"/") {
			return s[len(c)+1:]
		}
	}
	if home := homeDir(); home != "" && strings.HasPrefix(s, home+"/") {
		return "~" + s[len(home):]
	}
	return s
}

// ToolDetail is a short, secret-safe detail for a tool call, or "" for none: never raw
// commands, URLs, queries, file contents or results. Bash only shows its description.
func ToolDetail(tool string, input any, cwd string) string {
	inp := pyval.Map(input)
	if inp == nil {
		inp = map[string]any{}
	}
	switch tool {
	case "Bash":
		return Short(inp["description"], 80)
	case "Edit", "Write", "Read", "NotebookEdit", "MultiEdit":
		path := pyval.Or(inp["file_path"], inp["notebook_path"])
		if pyval.Truthy(path) {
			return rel(path, cwd)
		}
		return ""
	case "Grep", "Glob":
		return Short(inp["pattern"], 60)
	case "Agent", "Task":
		return Short(pyval.Or(inp["description"], inp["subagent_type"]), 80)
	}
	return ""
}

// ToolLabel names a tool; MCP tools become "server: tool".
func ToolLabel(tool string) string {
	if strings.HasPrefix(tool, "mcp__") {
		parts := strings.Split(tool, "__")
		if len(parts) >= 3 {
			return parts[1] + ": " + parts[len(parts)-1]
		}
	}
	return tool
}

// DescribeTool is the activity line for a tool call: label plus its secret-safe detail.
func DescribeTool(tool string, input any, cwd string) string {
	detail := ToolDetail(tool, input, cwd)
	label := ToolLabel(tool)
	if detail == "" {
		return label
	}
	sep := " "
	if tool == "Bash" || tool == "Agent" || tool == "Task" {
		sep = ": "
	}
	if tool == "Task" {
		label = "Agent"
	}
	return label + sep + detail
}

func openRun(session map[string]any) map[string]any {
	runs := pyval.List(session["runs"])
	if len(runs) == 0 {
		return nil
	}
	last := pyval.Map(runs[len(runs)-1])
	if last == nil || last["ended_at"] != nil {
		return nil
	}
	return last
}

func closeRun(session map[string]any, now, outcome string) {
	if run := openRun(session); run != nil {
		run["ended_at"] = now
		run["outcome"] = outcome
	}
}

// CloseOpenRun closes the session's open run, if any (the engine: the registry says idle and
// Stop never arrived).
func CloseOpenRun(session map[string]any, now, outcome string) { closeRun(session, now, outcome) }

func setRunOutcome(session map[string]any, outcome string) {
	if run := openRun(session); run != nil {
		run["outcome"] = outcome
	}
}

func listOf(session map[string]any, key string) []any {
	l, ok := session[key].([]any)
	if !ok {
		l = []any{}
	}
	return l
}

func startToolCall(session, event map[string]any, tool string, inp map[string]any, cwd, now string, nowMs int64) {
	calls := listOf(session, "tool_calls")
	seq := pyval.Int(session["tool_seq"]) + 1
	session["tool_seq"] = seq
	id := pyval.Str(pyval.Or(event["tool_use_id"], "t"+pyval.Str(seq)))
	summary := ToolDetail(tool, inp, cwd)
	if summary == "" {
		summary = ToolLabel(tool)
	}
	call := map[string]any{
		"id":          id,
		"tool":        ToolLabel(tool),
		"status":      "running",
		"started_at":  now,
		"started_ms":  nowMs,
		"duration_ms": nil,
		"summary":     summary,
	}
	if pyval.Truthy(event["agent_id"]) {
		call["agent_id"] = event["agent_id"]
	}
	if early := pyval.Map(session["early_done"]); len(early) > 0 {
		if e, ok := early[id]; ok {
			delete(early, id)
			if em := pyval.Map(e); len(em) > 0 { // its PostToolUse got the lock first
				failed := pyval.Truthy(em["failed"])
				call["status"] = "success"
				if failed {
					call["status"] = "error"
				}
				call["duration_ms"] = max(0, pyval.Int(em["ms"])-nowMs)
				if failed {
					call["error"] = em["error"]
				}
			}
		}
	}
	calls = append(calls, call)
	if len(calls) > MaxToolCalls {
		calls = calls[len(calls)-MaxToolCalls:]
	}
	session["tool_calls"] = calls
}

func finishToolCall(session, event map[string]any, tool string, failed bool, nowMs int64) {
	calls := pyval.List(session["tool_calls"])
	tid := event["tool_use_id"]
	var call map[string]any
	if pyval.Truthy(tid) {
		for i := len(calls) - 1; i >= 0; i-- {
			if c := pyval.Map(calls[i]); c != nil && pyval.EqualStr(c["id"], pyval.Str(tid)) {
				call = c
				break
			}
		}
	} else {
		for i := len(calls) - 1; i >= 0; i-- {
			if c := pyval.Map(calls[i]); c != nil && pyval.EqualStr(c["status"], "running") && pyval.EqualStr(c["tool"], ToolLabel(tool)) {
				call = c
				break
			}
		}
	}
	errText := "Tool fehlgeschlagen"
	if pyval.Truthy(event["is_interrupt"]) {
		errText = "interrupted"
	}
	if call == nil {
		if pyval.Truthy(tid) { // arrived before its PreToolUse: settle it when the start shows up
			early := pyval.SetDefaultMap(session, "early_done")
			early[pyval.Str(tid)] = map[string]any{"failed": failed, "ms": nowMs, "error": errText}
			// Keep the 20 newest (by hook start time).
			if len(early) > 20 {
				keys := pyval.SortedKeys(early)
				sort.SliceStable(keys, func(i, j int) bool {
					return pyval.Int(pyval.Map(early[keys[i]])["ms"]) < pyval.Int(pyval.Map(early[keys[j]])["ms"])
				})
				for _, k := range keys[:len(keys)-20] {
					delete(early, k)
				}
			}
		}
		return
	}
	call["status"] = "success"
	if failed {
		call["status"] = "error"
	}
	if call["started_ms"] != nil {
		call["duration_ms"] = max(0, nowMs-pyval.Int(call["started_ms"]))
	}
	if failed {
		call["error"] = errText
	}
}

var todoStates = map[string]string{"pending": "queued", "in_progress": "running", "completed": "done"}

func todoState(value any) string {
	if s, ok := todoStates[strings.ToLower(pyval.StrOr(value))]; ok {
		return s
	}
	return "queued"
}

// findID pulls a task id out of a TaskCreate tool_response (object or text). Object values
// are searched in sorted key order (Go maps keep no insertion order).
func findID(value any) string {
	switch v := value.(type) {
	case map[string]any:
		for _, key := range []string{"taskId", "task_id", "id"} {
			if x, ok := v[key]; ok && x != nil && !pyval.EqualStr(x, "") {
				return pyval.Str(x)
			}
		}
		for _, k := range pyval.SortedKeys(v) {
			if found := findID(v[k]); found != "" {
				return found
			}
		}
	case []any:
		for _, x := range v {
			if found := findID(x); found != "" {
				return found
			}
		}
	case string:
		dec := json.NewDecoder(strings.NewReader(v))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil {
			var extra any
			if errors.Is(dec.Decode(&extra), io.EOF) {
				return findID(store.Normalize(parsed))
			}
		}
		if m := patterns().hashID.FindStringSubmatch(v); m != nil {
			return m[1]
		}
		if n, ok := firstNumberWord(v); ok {
			return n
		}
	}
	return ""
}

func applyTodos(session map[string]any, todos any, now string) {
	list, ok := todos.([]any)
	if !ok {
		return
	}
	previous := map[string]map[string]any{}
	for _, x := range pyval.List(session["todos"]) {
		if t := pyval.Map(x); t != nil {
			if title, ok := t["title"].(string); ok {
				previous[title] = t
			}
		}
	}
	out := []any{}
	for _, x := range list {
		t := pyval.Map(x)
		if t == nil {
			continue
		}
		state := todoState(t["status"])
		src := t["content"]
		if state == "running" && pyval.Truthy(t["activeForm"]) {
			src = t["activeForm"]
		}
		title := Short(src, 140)
		key := Short(t["content"], 140)
		old := previous[key]
		if old == nil {
			old = map[string]any{}
		}
		var started any
		if pyval.Truthy(old["started"]) {
			started = old["started"]
		} else if state == "running" {
			started = now
		}
		changed := !pyval.EqualStr(old["state"], state) || !pyval.EqualStr(old["label"], title)
		var updated any = now
		if !changed && pyval.Truthy(old["updated"]) {
			updated = old["updated"]
		}
		out = append(out, map[string]any{"title": key, "label": title, "state": state, "started": started, "updated": updated})
	}
	session["todos"] = out
}

func applyTaskTool(session map[string]any, tool string, inp map[string]any, response any, now string) {
	tasks := pyval.SetDefaultMap(session, "tasks")
	switch tool {
	case "TaskCreate":
		tid := findID(response)
		if tid == "" {
			tid = pyval.Str(int64(len(tasks) + 1))
		}
		var label any
		if l := Short(inp["activeForm"], 140); l != "" {
			label = l
		}
		tasks[tid] = map[string]any{
			"title":   Short(pyval.Or(inp["subject"], inp["description"]), 140),
			"label":   label,
			"state":   "queued",
			"started": nil,
			"updated": now,
		}
	case "TaskUpdate":
		tid := pyval.StrOr(pyval.Or(inp["taskId"], inp["task_id"], inp["id"]))
		if tid == "" {
			return
		}
		status := strings.ToLower(pyval.StrOr(inp["status"]))
		if status == "deleted" {
			delete(tasks, tid)
			return
		}
		task := pyval.Map(tasks[tid])
		if _, ok := tasks[tid]; !ok || task == nil {
			task = map[string]any{"title": "Task #" + tid, "label": nil, "state": "queued", "started": nil}
			tasks[tid] = task
		}
		task["updated"] = now
		if pyval.Truthy(inp["subject"]) {
			task["title"] = Short(inp["subject"], 140)
		}
		if pyval.Truthy(inp["activeForm"]) {
			task["label"] = Short(inp["activeForm"], 140)
		}
		if status != "" {
			task["state"] = todoState(status)
			if task["state"] == "running" && !pyval.Truthy(task["started"]) {
				task["started"] = now
			}
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ApplyEvent mutates and returns session for one hook payload.
//
// Hooks run async (in the background), so two events of one session can reach the lock out of
// order. nowMs is the moment the hook process started (Unix ms). An event older than the
// newest one already applied still updates its bookkeeping (tool calls, todos, agents,
// counters) but must not turn the session's phase back.
func ApplyEvent(session, event map[string]any, now string, nowMs int64) map[string]any {
	newest := pyval.Int(session["event_ms"])
	name := pyval.StrOr(event["hook_event_name"])
	var keep map[string]any
	var keepOutcome any
	late := nowMs < newest && !contains(RunBoundaries, name)
	if late {
		keep = map[string]any{}
		for _, k := range phaseKeys {
			keep[k] = session[k]
		}
		if run := openRun(session); run != nil {
			keepOutcome = run["outcome"]
		}
	}
	apply(session, event, now, nowMs)
	if late {
		for k, v := range keep {
			session[k] = v
		}
		if run := openRun(session); run != nil && pyval.Truthy(keepOutcome) {
			run["outcome"] = keepOutcome
		}
	}
	session["event_ms"] = max(newest, nowMs)
	return session
}

// TakePending removes and returns the Agent tool call a subagent belongs to (same type
// first, else the oldest), or nil.
func TakePending(session map[string]any, agentType any) map[string]any {
	pending := pyval.List(session["pending_agents"])
	idx := -1
	for i, x := range pending {
		if p := pyval.Map(x); p != nil && pyval.Equal(p["type"], agentType) {
			idx = i
			break
		}
	}
	if idx < 0 && len(pending) > 0 {
		idx = 0
	}
	if idx < 0 {
		return nil
	}
	match := pyval.Map(pending[idx])
	rest := append(append([]any{}, pending[:idx]...), pending[idx+1:]...)
	session["pending_agents"] = rest
	return match
}

// PruneAgents drops finished agents that ended more than keepSeconds before now and phantom
// helper entries ("subagent" without a type). It returns the dropped ids, sorted.
func PruneAgents(session map[string]any, now time.Time, keepSeconds float64) []string {
	agents := pyval.Map(session["agents"])
	var drop []string
	for _, id := range pyval.SortedKeys(agents) {
		a := pyval.Map(agents[id])
		if a == nil || !pyval.EqualStr(a["state"], "done") {
			continue
		}
		title := a["title"]
		if !pyval.Truthy(a["type"]) && (title == nil || pyval.EqualStr(title, "") || pyval.EqualStr(title, "subagent")) {
			drop = append(drop, id)
			continue
		}
		ended, ok := clock.Parse(pyval.StrOr(a["ended"]))
		if !ok {
			continue
		}
		if now.Sub(ended).Seconds() > keepSeconds {
			drop = append(drop, id)
		}
	}
	for _, id := range drop {
		delete(agents, id)
	}
	return drop
}

func apply(session, event map[string]any, now string, nowMs int64) {
	nameRaw := pyval.Or(event["hook_event_name"], "")
	name := pyval.StrOr(nameRaw)
	cwd := pyval.StrOr(pyval.Or(event["cwd"], session["cwd"]))
	if cwd != "" && !pyval.Truthy(session["project_dir"]) {
		root := ProjectRoot(cwd)
		session["project_dir"] = root
		session["project"] = pyval.PathName(root)
	}
	if cwd != "" {
		session["cwd"] = pyval.Or(event["cwd"], session["cwd"])
	}
	pyval.SetDefault(session, "started", now)
	pyval.SetDefault(session, "phase", "idle")
	session["last_event"] = now
	session["last_hook"] = nameRaw
	if pyval.Truthy(event["session_name"]) {
		session["name"] = event["session_name"]
	}
	if pyval.Truthy(event["transcript_path"]) {
		session["transcript_path"] = event["transcript_path"]
	}

	agentRaw := event["agent_id"]
	agentID := ""
	if agentRaw != nil {
		agentID = pyval.Str(agentRaw)
	}
	agents := pyval.SetDefaultMap(session, "agents")
	_, inAgents := agents[agentID]
	inAgents = inAgents && agentRaw != nil
	hasAgent := pyval.Truthy(agentRaw)
	tool := pyval.StrOr(event["tool_name"])
	inp := pyval.Map(event["tool_input"])
	if inp == nil {
		inp = map[string]any{}
	}

	switch name {
	case "SessionStart":
		session["phase"] = "idle"
		session["ended"] = nil
		session["source"] = event["source"]
	case "UserPromptSubmit":
		prompt := PromptTitle(event["prompt"], 120)
		if prompt != "" {
			session["prompt"] = prompt
		}
		session["phase"] = "working"
		session["turn_started"] = now
		session["waiting_reason"] = nil
		session["activity"] = nil
		// A run still open here never got its Stop (interrupted or superseded).
		closeRun(session, now, "failed")
		seq := pyval.Int(session["run_seq"]) + 1
		session["run_seq"] = seq
		var summary any
		if prompt != "" {
			summary = prompt
		}
		runs := append(listOf(session, "runs"), map[string]any{
			"id":         "run-" + pyval.Str(seq),
			"started_at": now,
			"ended_at":   nil,
			"outcome":    "running",
			"summary":    summary,
			"tool_calls": int64(0),
		})
		if len(runs) > MaxRuns {
			runs = runs[len(runs)-MaxRuns:]
		}
		session["runs"] = runs
	case "PreToolUse":
		description := DescribeTool(tool, inp, cwd)
		startToolCall(session, event, tool, inp, cwd, now, nowMs)
		if hasAgent && inAgents {
			a := pyval.SetDefaultMap(agents, agentID)
			a["activity"] = description
			a["updated"] = now
		} else {
			session["phase"] = "working"
			session["waiting_reason"] = nil
			session["activity"] = description
			setRunOutcome(session, "running")
		}
		if (tool == "Agent" || tool == "Task") && pyval.Truthy(pyval.Or(inp["description"], inp["subagent_type"])) {
			var parent any
			if inAgents {
				parent = agentRaw
			}
			pending := append(listOf(session, "pending_agents"), map[string]any{
				"description": Short(inp["description"], 100),
				"type":        inp["subagent_type"],
				"parent":      parent,
				"model":       inp["model"],
			})
			if len(pending) > 20 {
				pending = pending[len(pending)-20:]
			}
			session["pending_agents"] = pending
		}
	case "PostToolUse", "PostToolUseFailure":
		failed := name == "PostToolUseFailure"
		session["tools"] = pyval.Int(session["tools"]) + 1
		finishToolCall(session, event, tool, failed, nowMs)
		if run := openRun(session); run != nil {
			run["tool_calls"] = pyval.Int(run["tool_calls"]) + 1
		}
		if hasAgent && inAgents {
			pyval.SetDefaultMap(agents, agentID)["updated"] = now
		} else {
			if pyval.EqualStr(session["phase"], "waiting") {
				session["phase"] = "working"
				session["waiting_reason"] = nil
				setRunOutcome(session, "running")
			}
			if failed {
				session["activity"] = DescribeTool(tool, inp, cwd) + " (fehlgeschlagen)"
			}
		}
		switch tool {
		case "TodoWrite":
			applyTodos(session, inp["todos"], now)
		case "TaskCreate", "TaskUpdate":
			applyTaskTool(session, tool, inp, event["tool_response"], now)
		}
	case "PermissionRequest":
		session["phase"] = "waiting"
		session["waiting_reason"] = "braucht Freigabe: " + DescribeTool(tool, inp, cwd)
		setRunOutcome(session, "waiting")
	case "Notification":
		kind := pyval.StrOr(event["notification_type"])
		message := Short(event["message"], 100)
		if kind == "idle_prompt" {
			session["phase"] = "idle"
		} else if kind == "permission_prompt" || kind == "elicitation_dialog" || strings.Contains(strings.ToLower(message), "permission") {
			session["phase"] = "waiting"
			if message != "" {
				session["waiting_reason"] = message
			} else {
				session["waiting_reason"] = "braucht Eingabe"
			}
			setRunOutcome(session, "waiting")
		}
	case "Stop":
		closeRun(session, now, "success")
		session["phase"] = "idle"
		session["activity"] = nil
		session["waiting_reason"] = nil
	case "StopFailure":
		closeRun(session, now, "failed")
		session["phase"] = "waiting"
		session["waiting_reason"] = "Runde fehlgeschlagen: " + Short(pyval.Or(event["error"], event["message"], "error"), 80)
	case "SubagentStart":
		if !hasAgent {
			break
		}
		agentType := event["agent_type"]
		prior := pyval.Map(agents[agentID]) // set when its Stop overtook the Start
		var match map[string]any
		if len(prior) > 0 {
			match = map[string]any{"description": prior["title"], "parent": prior["parent"], "model": prior["model"]}
		} else {
			match = TakePending(session, agentType)
		}
		if match == nil {
			match = map[string]any{}
		}
		done := pyval.EqualStr(prior["state"], "done")
		a := map[string]any{
			"title":    pyval.Or(match["description"], agentType, "subagent"),
			"type":     agentType,
			"parent":   match["parent"],
			"model":    pyval.Or(event["model"], match["model"]),
			"state":    "running",
			"started":  now,
			"updated":  now,
			"ended":    nil,
			"activity": nil,
		}
		if done {
			a["state"] = "done"
			a["ended"] = now
		}
		agents[agentID] = a
	case "SubagentStop":
		if !hasAgent {
			break
		}
		if !inAgents {
			if !pyval.Truthy(event["agent_type"]) {
				// A Stop without Start, type or transcript: Claude Code's internal helper
				// agents, not an Agent tool call. Listing them only adds "subagent" noise.
				return
			}
			match := TakePending(session, event["agent_type"])
			if match == nil {
				match = map[string]any{}
			}
			agents[agentID] = map[string]any{
				"title":   pyval.Or(match["description"], event["agent_type"]),
				"type":    event["agent_type"],
				"parent":  match["parent"],
				"model":   match["model"],
				"started": now,
			}
		}
		agent := pyval.SetDefaultMap(agents, agentID)
		agent["state"] = "done"
		agent["ended"] = now
		agent["updated"] = now
		agent["activity"] = nil
		if pyval.Truthy(event["agent_transcript_path"]) {
			agent["transcript_path"] = event["agent_transcript_path"]
		}
		if pyval.Truthy(event["model"]) {
			agent["model"] = event["model"]
		}
	case "SessionEnd":
		closeRun(session, now, "failed")
		session["phase"] = "ended"
		session["ended"] = now
		session["end_reason"] = event["reason"]
		session["activity"] = nil
		for _, x := range agents {
			if a := pyval.Map(x); a != nil && pyval.EqualStr(a["state"], "running") {
				a["state"] = "done"
				a["ended"] = now
			}
		}
	}
}
