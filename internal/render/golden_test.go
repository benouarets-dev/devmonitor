package render_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/agents"
	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/events"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/render"
	"github.com/benouarets-dev/devmonitor/internal/store"
	"github.com/benouarets-dev/devmonitor/internal/usage"
)

// The golden files come from testdata/gen_golden.py (Python apply_event/render with a fixed
// clock, TZ=UTC, HOME=/home/golden).

func decodeJSON(t *testing.T, data []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return store.Normalize(v)
}

// roundTrip turns a Go value into the decoded-JSON shape.
func roundTrip(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return decodeJSON(t, data)
}

func deepCopy(t *testing.T, v any) any { return roundTrip(t, v) }

// diff compares decoded JSON semantically: numbers by value, objects by keys.
func diff(path string, want, got any) []string {
	if pyval.IsNumber(want) && pyval.IsNumber(got) {
		if pyval.Float(want) != pyval.Float(got) {
			return []string{fmt.Sprintf("%s: want %v, got %v", path, want, got)}
		}
		return nil
	}
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: want object, got %#v", path, got)}
		}
		var out []string
		keys := map[string]bool{}
		for k := range w {
			keys[k] = true
		}
		for k := range g {
			keys[k] = true
		}
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			wv, wok := w[k]
			gv, gok := g[k]
			switch {
			case !wok:
				out = append(out, fmt.Sprintf("%s.%s: unexpected %#v", path, k, gv))
			case !gok:
				out = append(out, fmt.Sprintf("%s.%s: missing (want %#v)", path, k, wv))
			default:
				out = append(out, diff(path+"."+k, wv, gv)...)
			}
		}
		return out
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return []string{fmt.Sprintf("%s: want %d items %v, got %#v", path, len(w), want, got)}
		}
		var out []string
		for i := range w {
			out = append(out, diff(fmt.Sprintf("%s[%d]", path, i), w[i], g[i])...)
		}
		return out
	}
	if want != got {
		return []string{fmt.Sprintf("%s: want %#v, got %#v", path, want, got)}
	}
	return nil
}

func check(t *testing.T, path string, want, got any) {
	t.Helper()
	if d := diff(path, want, roundTrip(t, got)); len(d) > 0 {
		if len(d) > 10 {
			d = d[:10]
		}
		t.Errorf("%s", strings.Join(d, "\n"))
	}
}

func goldenCfg(stateDir string) *config.Config {
	cfg := config.Defaults()
	cfg.StateDir = stateDir
	cfg.TasksDir = filepath.Join(stateDir, "tasks.d")
	cfg.Host = "golden-host"
	cfg.QuietAfter = 600
	cfg.KeepAgents = 3600
	return cfg
}

func mustTime(t *testing.T, s any) time.Time {
	t.Helper()
	tm, ok := clock.Parse(pyval.Str(s))
	if !ok {
		t.Fatalf("bad time %v", s)
	}
	return tm
}

func setupGolden(t *testing.T) {
	old := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = old })
	t.Setenv("HOME", "/home/golden")
}

func TestGolden(t *testing.T) {
	setupGolden(t)
	files, _ := filepath.Glob(filepath.Join("testdata", "golden_*.json"))
	if len(files) == 0 {
		t.Fatal("no golden files")
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		g := pyval.Map(decodeJSON(t, data))
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(name, func(t *testing.T) {
			switch g["kind"] {
			case "events":
				replayEvents(t, g)
			case "registry":
				for i, x := range pyval.List(g["cases"]) {
					c := pyval.Map(x)
					s := render.RegistrySession(pyval.Map(c["entry"]))
					check(t, fmt.Sprintf("case%d.session", i), c["session"], s)
					check(t, fmt.Sprintf("case%d.render", i), c["render"], render.RenderRegistrySession(s, "golden-host"))
				}
			case "process":
				for i, x := range pyval.List(g["cases"]) {
					c := pyval.Map(x)
					s := render.ProcessSession(pyval.Map(c["proc"]), mustTime(t, c["now"]))
					check(t, fmt.Sprintf("case%d.session", i), c["session"], s)
					check(t, fmt.Sprintf("case%d.render", i), c["render"], render.RenderProcessSession(s, "golden-host"))
				}
			case "agents":
				replayAgents(t, g)
			default:
				t.Fatalf("unknown kind %v", g["kind"])
			}
		})
	}
}

func replayEvents(t *testing.T, g map[string]any) {
	tmp := t.TempDir()
	cfg := goldenCfg(tmp)
	session := pyval.Map(deepCopy(t, g["initial"]))
	expected := map[int64]map[string]any{}
	for _, x := range pyval.List(g["after"]) {
		a := pyval.Map(x)
		expected[pyval.Int(a["step"])] = a
	}
	for i, x := range pyval.List(g["steps"]) {
		st := pyval.Map(x)
		events.ApplyEvent(session, pyval.Map(deepCopy(t, st["event"])), pyval.Str(st["now"]), pyval.Int(st["now_ms"]))
		session = pyval.Map(deepCopy(t, session)) // as if saved and loaded again
		if a, ok := expected[int64(i)]; ok {
			check(t, fmt.Sprintf("step%d.session", i), a["session"], session)
			check(t, fmt.Sprintf("step%d.render", i), a["render"], render.RenderSession(cfg, session, mustTime(t, st["now"])))
		}
	}
	if tx := pyval.Map(g["transcripts"]); tx != nil {
		dir := filepath.Join(tmp, "tx")
		for rel, text := range tx {
			p := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(pyval.Str(text)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		raw, _ := json.Marshal(session)
		sTx := pyval.Map(decodeJSON(t, []byte(strings.ReplaceAll(string(raw), "{TMP}", dir))))
		state, err := usage.Update(cfg, sTx)
		if err != nil {
			t.Fatal(err)
		}
		check(t, "usage_summary", g["usage_summary"], usage.Summary(state))
	}
	for i, x := range pyval.List(g["renders"]) {
		r := pyval.Map(x)
		check(t, fmt.Sprintf("render%d", i), r["render"], render.RenderSession(cfg, session, mustTime(t, r["now"])))
	}
	if p := pyval.Map(g["prune"]); p != nil {
		dropped := events.PruneAgents(session, mustTime(t, p["now"]), 24*3600)
		check(t, "prune.dropped", p["dropped"], dropped)
		check(t, "prune.session", p["session"], session)
	}
}

func replayAgents(t *testing.T, g map[string]any) {
	cfg := goldenCfg(t.TempDir())
	session := map[string]any{"session_id": agents.SessionKey("codex", "th-1")}
	after := pyval.List(g["after"])
	for i, raw := range pyval.List(g["raws"]) {
		a := pyval.Map(after[i])
		key, event, extra, err := agents.ToHookEvent(raw)
		if err != nil {
			t.Fatal(err)
		}
		if key != a["key"] {
			t.Errorf("step%d key %q, want %v", i, key, a["key"])
		}
		check(t, fmt.Sprintf("step%d.event", i), a["event"], event)
		events.ApplyEvent(session, event, pyval.Str(a["now"]), pyval.Int(a["now_ms"]))
		if u := pyval.Map(extra["agent_usage"]); u != nil {
			dst := pyval.SetDefaultMap(session, "agent_usage")
			for k, v := range u {
				dst[k] = v
			}
		}
		delete(extra, "agent_usage")
		for k, v := range extra {
			session[k] = v
		}
		check(t, fmt.Sprintf("step%d.session", i), a["session"], session)
		check(t, fmt.Sprintf("step%d.render", i), a["render"], render.RenderSession(cfg, session, mustTime(t, a["now"])))
	}
	for i, bad := range pyval.List(g["bad"]) {
		if _, _, _, err := agents.ToHookEvent(bad); err == nil {
			t.Errorf("bad%d: no error for %v", i, bad)
		}
	}
}
