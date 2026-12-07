// Package usage sums token usage per session from Claude Code transcripts (JSONL).
//
// Assistant lines carry message.id, message.model and message.usage. One API message is
// written as several lines (one per content block) that repeat the same usage, so lines are
// deduplicated by message id: a repeated id replaces its earlier contribution instead of
// adding to it.
//
// Reading is incremental: per file the byte offset of the last complete line is kept, so each
// engine tick only reads what was appended since. State: <state_dir>/usage/<session>.json
package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// Fields maps transcript usage keys to the dashboard's keys.
var Fields = [][2]string{
	{"input_tokens", "input_tokens"},
	{"output_tokens", "output_tokens"},
	{"cache_read_input_tokens", "cache_read_tokens"},
	{"cache_creation_input_tokens", "cache_creation_tokens"},
}

// Keys are the dashboard's usage keys, in order.
var Keys = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens"}

// RecentIDs is how many message ids per file are kept for deduplication.
const RecentIDs = 200

// orderKey keeps the insertion order of "recent" (Go maps have none). Python ignores it.
const orderKey = "recent_order"

// Path is the usage state file of a session.
func Path(cfg *config.Config, sessionID string) string {
	return filepath.Join(cfg.StateDir, "usage", store.SafeName(sessionID)+".json")
}

func blank() map[string]any {
	m := map[string]any{}
	for _, k := range Keys {
		m[k] = int64(0)
	}
	return m
}

func counts(u map[string]any) map[string]any {
	out := map[string]any{}
	for _, f := range Fields {
		out[f[1]] = pyval.Int(u[f[0]])
	}
	return out
}

func add(totals map[string]any, model string, c map[string]any, sign int64) {
	bucket, ok := totals[model].(map[string]any)
	if !ok {
		bucket = blank()
		totals[model] = bucket
	}
	for k, v := range c {
		bucket[k] = pyval.Int(bucket[k]) + sign*pyval.Int(v)
	}
}

// splitLines is Python's bytes.splitlines(): \n, \r and \r\n.
func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '\n':
			out = append(out, b[start:i])
			start = i + 1
		case '\r':
			out = append(out, b[start:i])
			if i+1 < len(b) && b[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

func decode(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	var extra any
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		return nil, false
	}
	return store.Normalize(v), true
}

func recentOrder(entry, recent map[string]any) []string {
	seen := map[string]bool{}
	var order []string
	for _, x := range pyval.List(entry[orderKey]) {
		if s, ok := x.(string); ok && !seen[s] {
			if _, in := recent[s]; in {
				seen[s] = true
				order = append(order, s)
			}
		}
	}
	for _, k := range pyval.SortedKeys(recent) { // written by Python: order unknown
		if !seen[k] {
			order = append(order, k)
		}
	}
	return order
}

// readFile reads appended lines; it returns true when the state changed.
func readFile(path string, entry, totals map[string]any) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	size := st.Size()
	offset := pyval.Int(entry["offset"])
	if size < offset { // rewritten or truncated: start over for this file
		contrib := pyval.Map(entry["contrib"])
		for _, model := range pyval.SortedKeys(contrib) {
			if c := pyval.Map(contrib[model]); c != nil {
				add(totals, model, c, -1)
			}
		}
		for k := range entry {
			delete(entry, k)
		}
		offset = 0
	}
	if size == offset {
		return false
	}
	recent := pyval.SetDefaultMap(entry, "recent")
	contrib := pyval.SetDefaultMap(entry, "contrib")
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	chunk := make([]byte, size-offset)
	n, _ := f.ReadAt(chunk, offset)
	f.Close()
	chunk = chunk[:n]
	end := bytes.LastIndexByte(chunk, '\n')
	if end < 0 {
		return false // no complete line yet
	}
	order := recentOrder(entry, recent)
	for _, raw := range splitLines(chunk[:end+1]) {
		if !bytes.Contains(raw, []byte(`"usage"`)) || !bytes.Contains(raw, []byte(`"assistant"`)) {
			continue
		}
		v, ok := decode(raw)
		if !ok {
			continue
		}
		line := pyval.Map(v)
		if line == nil {
			continue
		}
		msg := pyval.Map(line["message"])
		if !pyval.EqualStr(line["type"], "assistant") || msg == nil || pyval.Map(msg["usage"]) == nil {
			continue
		}
		model := pyval.Str(pyval.Or(msg["model"], "unknown"))
		if model == "<synthetic>" {
			continue
		}
		c := counts(pyval.Map(msg["usage"]))
		mid := pyval.StrOr(msg["id"])
		if mid != "" {
			if old, in := recent[mid]; in {
				delete(recent, mid)
				for i, k := range order {
					if k == mid {
						order = append(order[:i:i], order[i+1:]...)
						break
					}
				}
				if pair := pyval.List(old); len(pair) == 2 {
					oldModel := pyval.Str(pair[0])
					if oc := pyval.Map(pair[1]); oc != nil {
						add(totals, oldModel, oc, -1)
						add(contrib, oldModel, oc, -1)
					}
				}
			}
		}
		add(totals, model, c, 1)
		add(contrib, model, c, 1)
		pyval.SetDefault(entry, "model", model)
		if mid != "" {
			recent[mid] = []any{model, c}
			order = append(order, mid)
			for len(recent) > RecentIDs && len(order) > 0 {
				delete(recent, order[0])
				order = order[1:]
			}
		}
	}
	list := make([]any, len(order))
	for i, k := range order {
		list[i] = k
	}
	entry[orderKey] = list
	entry["offset"] = offset + int64(end) + 1
	return true
}

// TranscriptFiles lists a session's transcripts: the main one, its subagents folder and the
// agents' own transcript paths, without duplicates.
func TranscriptFiles(session map[string]any) []string {
	var files []string
	if main := session["transcript_path"]; pyval.Truthy(main) {
		p := pyval.CleanPath(pyval.Str(main))
		files = append(files, p)
		sub := filepath.Join(pyval.WithoutSuffix(p), "subagents")
		if st, err := os.Stat(sub); err == nil && st.IsDir() {
			matches, _ := filepath.Glob(filepath.Join(sub, "*.jsonl"))
			sort.Strings(matches)
			files = append(files, matches...)
		}
	}
	agents := pyval.Map(session["agents"])
	for _, id := range pyval.SortedKeys(agents) {
		if a := pyval.Map(agents[id]); a != nil && pyval.Truthy(a["transcript_path"]) {
			files = append(files, pyval.CleanPath(pyval.Str(a["transcript_path"])))
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// Update reads new transcript lines and returns the stored usage state.
func Update(cfg *config.Config, session map[string]any) (map[string]any, error) {
	path := Path(cfg, pyval.Str(session["session_id"]))
	state := store.ReadMap(path)
	if len(state) == 0 {
		state = map[string]any{"files": map[string]any{}, "totals": map[string]any{}}
	}
	files := pyval.SetDefaultMap(state, "files")
	totals := pyval.SetDefaultMap(state, "totals")
	changed := false
	for _, f := range TranscriptFiles(session) {
		if readFile(f, pyval.SetDefaultMap(files, f), totals) {
			changed = true
		}
	}
	if changed {
		if _, err := store.WriteJSON(path, state, false); err != nil {
			return state, err
		}
	}
	return state, nil
}

// ModelOf is the first model seen in a transcript, or "".
func ModelOf(state map[string]any, transcript any) string {
	if !pyval.Truthy(transcript) {
		return ""
	}
	entry := pyval.Map(pyval.Map(state["files"])[pyval.Str(transcript)])
	return pyval.StrOr(entry["model"])
}

// Summary is the dashboard shape, {total, models}, or nil when nothing was counted. No prices.
func Summary(state map[string]any) map[string]any {
	totals := pyval.Map(state["totals"])
	var models []any
	for _, m := range pyval.SortedKeys(totals) {
		c := pyval.Map(totals[m])
		nonzero := false
		for _, v := range c {
			if pyval.Truthy(v) {
				nonzero = true
			}
		}
		if !nonzero {
			continue
		}
		row := map[string]any{"model": m}
		for k, v := range c {
			row[k] = v
		}
		models = append(models, row)
	}
	if len(models) == 0 {
		return nil
	}
	total := blank()
	for _, x := range models {
		m := x.(map[string]any)
		for _, k := range Keys {
			total[k] = pyval.Int(total[k]) + pyval.Int(m[k])
		}
	}
	return map[string]any{"total": total, "models": models}
}

// Remove deletes a session's usage state.
func Remove(cfg *config.Config, sessionID string) {
	os.Remove(Path(cfg, sessionID))
}

// AgentSummary is the usage summary of a non-Claude agent session: its reported cumulative
// totals per model ("agent_usage"), or nil.
func AgentSummary(session map[string]any) map[string]any {
	perModel := pyval.Map(session["agent_usage"])
	var models []any
	for _, m := range pyval.SortedKeys(perModel) {
		c, ok := perModel[m].(map[string]any)
		if !ok {
			continue
		}
		row := map[string]any{"model": m}
		nonzero := false
		for _, k := range Keys {
			row[k] = pyval.Int(c[k])
			if row[k].(int64) != 0 {
				nonzero = true
			}
		}
		if nonzero {
			models = append(models, row)
		}
	}
	if len(models) == 0 {
		return nil
	}
	total := blank()
	for _, x := range models {
		m := x.(map[string]any)
		for _, k := range Keys {
			total[k] = total[k].(int64) + m[k].(int64)
		}
	}
	return map[string]any{"total": total, "models": models}
}
