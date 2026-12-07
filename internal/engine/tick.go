// Package engine keeps the dashboard's task files in step with every known session. Hooks
// render their own session on every event; the engine adds what needs a clock: quiet notes,
// expiring finished agents, removing ended and stale sessions, usage from transcripts, the
// process scan of other agents, and cleanup of orphaned task files.
package engine

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/events"
	"github.com/benouarets-dev/devmonitor/internal/procs"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/registry"
	"github.com/benouarets-dev/devmonitor/internal/render"
	"github.com/benouarets-dev/devmonitor/internal/store"
	"github.com/benouarets-dev/devmonitor/internal/usage"
)

// RegistryIdleGrace is how long a session must have been quiet before the registry's
// "idle" closes its turn.
const RegistryIdleGrace = 20.0

// ProcEvery is the interval of the process scan in seconds.
const ProcEvery = 10 * time.Second

// pruneKeep is how long finished subagents stay in the state (PruneAgents' default).
const pruneKeep = 24 * 3600.0

// Stats are the counters of one pass.
type Stats struct {
	Sessions int `json:"sessions"`
	Written  int `json:"written"`
	Removed  int `json:"removed"`
}

// ProcScan caches the process scan between passes.
type ProcScan struct {
	mu    sync.Mutex
	at    time.Time
	found []procs.Found
	// Scan is the scanner; tests replace it.
	Scan func() []procs.Found
}

func (p *ProcScan) get() []procs.Found {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at.IsZero() || time.Since(p.at) >= ProcEvery {
		scan := p.Scan
		if scan == nil {
			scan = procs.Scan
		}
		p.found = scan()
		p.at = time.Now()
	}
	return p.found
}

func expired(cfg *config.Config, session map[string]any, now time.Time) bool {
	if pyval.EqualStr(session["phase"], "ended") {
		age, ok := render.AgeSeconds(session["ended"], now)
		return ok && age > cfg.KeepEnded
	}
	age, ok := render.AgeSeconds(session["last_event"], now)
	return ok && age > cfg.StaleAfter
}

// agentModels finds models for subagents that have none yet, from their transcripts.
func agentModels(session, state map[string]any) map[string]string {
	out := map[string]string{}
	agents := pyval.Map(session["agents"])
	for _, id := range pyval.SortedKeys(agents) {
		agent := pyval.Map(agents[id])
		if pyval.Truthy(agent["model"]) {
			continue
		}
		model := usage.ModelOf(state, agent["transcript_path"])
		if model == "" {
			files := pyval.Map(state["files"])
			for _, f := range pyval.SortedKeys(files) {
				e := pyval.Map(files[f])
				if strings.Contains(filepath.Base(f), id) && pyval.Truthy(e["model"]) {
					model = pyval.Str(e["model"])
					break
				}
			}
		}
		if model != "" {
			out[id] = model
		}
	}
	return out
}

// copyForPrune copies the session with its own agents map, so PruneAgents can run on it
// without touching the original.
func copyForPrune(session map[string]any) map[string]any {
	c := make(map[string]any, len(session))
	for k, v := range session {
		c[k] = v
	}
	agents := map[string]any{}
	for k, v := range pyval.Map(session["agents"]) {
		agents[k] = v
	}
	c["agents"] = agents
	return c
}

// Tick runs one pass at now and returns its counters.
func Tick(cfg *config.Config, now time.Time, scan *ProcScan) Stats {
	var st Stats
	keep := map[string]bool{}
	live := registry.Load(cfg.ClaudeSessionsDir)
	known := map[string]bool{}
	nowISO := clock.Format(now)
	sessionsDir := cfg.SessionsDir()

	for _, session := range store.ListSessions(sessionsDir) {
		id := pyval.Str(session["session_id"])
		known[id] = true
		entry := live[id]
		changes := map[string]any{}
		if entry != nil {
			if !pyval.Truthy(session["in_registry"]) {
				changes["in_registry"] = true
			}
			if name := pyval.Str(entry["name"]); name != "" && !pyval.EqualStr(session["name"], name) {
				changes["name"] = name
			}
		}
		ended := pyval.EqualStr(session["phase"], "ended")
		closeRun := false
		models := map[string]string{}
		if pyval.Truthy(session["transcript_path"]) && (!ended || !pyval.Truthy(session["usage_final"])) {
			state, err := usage.Update(cfg, session)
			if err != nil {
				state = nil
			}
			if ended {
				changes["usage_final"] = true
			}
			if state == nil {
				state = map[string]any{}
			}
			models = agentModels(session, state)
		}
		if entry != nil && pyval.EqualStr(entry["status"], "idle") && pyval.EqualStr(session["phase"], "working") {
			if age, _ := render.AgeSeconds(session["last_event"], now); age > RegistryIdleGrace {
				// Claude Code says the session is idle, but its Stop never arrived (turns
				// started by a peer message or a task notification, or a lost async event).
				changes["phase"], changes["activity"] = "idle", nil
				closeRun = true
			}
		}
		if pid := pyval.Int(session["pid"]); pid > 0 && !ended && !registry.Alive(pid) {
			// Adapter sessions report their pid: the agent exited without session_end.
			changes["phase"], changes["ended"], changes["end_reason"], changes["activity"] = "ended", nowISO, "process exited", nil
		}
		if entry == nil && pyval.Truthy(session["in_registry"]) && !ended {
			// The process is gone without a SessionEnd event (crash, kill).
			changes["phase"], changes["ended"], changes["end_reason"], changes["activity"] = "ended", nowISO, "process exited", nil
		}
		prune := len(events.PruneAgents(copyForPrune(session), now, pruneKeep)) > 0
		if len(changes) > 0 || len(models) > 0 || prune {
			var fresh map[string]any
			err := store.EditSession(sessionsDir, id, func(s map[string]any) error {
				if closeRun && !pyval.EqualStr(s["phase"], "working") {
					changes, closeRun = map[string]any{}, false // a hook got there first
				}
				for k, v := range changes {
					s[k] = v
				}
				if closeRun {
					events.CloseOpenRun(s, nowISO, "success")
				}
				if prune {
					events.PruneAgents(s, now, pruneKeep)
				}
				agents := pyval.Map(s["agents"])
				for aid, model := range models {
					if a := pyval.Map(agents[aid]); a != nil {
						a["model"] = model
					}
				}
				fresh = s
				return nil
			})
			if err == nil && fresh != nil {
				session = fresh
			}
		}
		name := render.OutputName(cfg, session)
		if expired(cfg, session, now) {
			store.RemoveSession(sessionsDir, id)
			usage.Remove(cfg, id)
			os.Remove(filepath.Join(cfg.TasksDir, name))
			st.Removed++
			continue
		}
		st.Sessions++
		keep[name] = true
		if changed, _ := store.WriteJSON(filepath.Join(cfg.TasksDir, name), render.RenderSession(cfg, session, now), true); changed {
			st.Written++
		}
	}

	// Live sessions without hooks: one minimal task each, straight from the registry.
	if cfg.RegistrySessions {
		for _, id := range pyval.SortedKeys(live) {
			if known[id] {
				continue
			}
			session := render.RegistrySession(live[id])
			name := render.OutputName(cfg, session)
			st.Sessions++
			keep[name] = true
			if changed, _ := store.WriteJSON(filepath.Join(cfg.TasksDir, name), render.RenderRegistrySession(session, cfg.Host), true); changed {
				st.Written++
			}
		}
	}

	// Other coding agents seen only as processes (no adapter reports them).
	if cfg.ProcessAgents && scan != nil {
		reported := map[int64]bool{}
		adapterDirs := map[[2]string]bool{}
		for _, s := range store.ListSessions(sessionsDir) {
			if pyval.EqualStr(s["phase"], "ended") {
				continue
			}
			if pid := pyval.Int(s["pid"]); pid > 0 {
				reported[pid] = true
			}
			if pyval.Truthy(s["agent"]) {
				adapterDirs[[2]string{pyval.Str(s["agent"]), pyval.Str(s["cwd"])}] = true
			}
		}
		for _, p := range scan.get() {
			if reported[int64(p.PID)] || adapterDirs[[2]string{p.Agent, p.Cwd}] {
				continue
			}
			proc := map[string]any{"pid": int64(p.PID), "agent": p.Agent, "cwd": nil}
			if p.Cwd != "" {
				proc["cwd"] = p.Cwd
			}
			session := render.ProcessSession(proc, now)
			name := render.OutputName(cfg, session)
			st.Sessions++
			keep[name] = true
			path := filepath.Join(cfg.TasksDir, name)
			if old := store.ReadMap(path); old != nil && pyval.Truthy(old["updated"]) {
				session["last_event"] = old["updated"] // first seen, not every tick
			}
			if changed, _ := store.WriteJSON(path, render.RenderProcessSession(session, cfg.Host), true); changed {
				st.Written++
			}
		}
	}

	// Orphans: our own files (prefix and generator marker) without a session.
	paths, _ := filepath.Glob(filepath.Join(cfg.TasksDir, cfg.Prefix+"*.json"))
	for _, p := range paths {
		if keep[filepath.Base(p)] {
			continue
		}
		if data := store.ReadMap(p); data != nil && pyval.EqualStr(data["generator"], render.Generator) {
			os.Remove(p)
			st.Removed++
		}
	}
	return st
}
