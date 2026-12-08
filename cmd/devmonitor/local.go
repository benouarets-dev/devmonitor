package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/benouarets-dev/devmonitor/internal/adapters"
	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/engine"
	"github.com/benouarets-dev/devmonitor/internal/install"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/registry"
	"github.com/benouarets-dev/devmonitor/internal/render"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// repoDir is the checkout the binary was built from (-ldflags "-X main.repoDir=..."); the
// skill link points into it.
var repoDir = ""

func binary(cfg *config.Config) string {
	return adapters.ResolveBinary(cfg.Binary)
}

func home() string {
	h, _ := os.UserHomeDir()
	return h
}

func cmdStatus(cfg *config.Config, raw []string) int {
	a := parseArgs(raw, nil, []string{"json"}, nil)
	now := clock.Now()
	beat := store.ReadMap(engine.HeartbeatPath(cfg))
	alive := false
	if beat != nil {
		pid := int(pyval.Int(beat["pid"]))
		if pid > 0 && syscall.Kill(pid, 0) == nil {
			age, _ := render.AgeSeconds(beat["last_tick"], now)
			every := pyval.Float(beat["heartbeat_every"])
			if every == 0 {
				every = 10
			}
			interval := pyval.Float(beat["interval"])
			if interval == 0 {
				interval = 2
			}
			alive = age < 3*max(every, interval)
		}
	}
	sessions := store.ListSessions(cfg.SessionsDir())
	live := registry.Load(cfg.ClaudeSessionsDir)
	hooked := map[string]bool{}
	for _, s := range sessions {
		hooked[pyval.Str(s["session_id"])] = true
	}
	var unhooked []map[string]any
	for _, id := range pyval.SortedKeys(live) {
		if !hooked[id] {
			unhooked = append(unhooked, live[id])
		}
	}
	if a.bools["json"] {
		var engineOut any
		if alive {
			engineOut = beat
		}
		out, _ := json.MarshalIndent(map[string]any{"engine": engineOut, "sessions": orEmpty(sessions), "sessions_without_hooks": orEmpty(unhooked)}, "", "  ")
		fmt.Println(string(out))
		return 0
	}
	missing := ""
	if st, err := os.Stat(cfg.TasksDir); err != nil || !st.IsDir() {
		missing = "  (missing!)"
	}
	fmt.Printf("tasks dir : %s%s\n", cfg.TasksDir, missing)
	fmt.Printf("state dir : %s\n", cfg.StateDir)
	if alive {
		fmt.Printf("engine    : running, pid %d, last tick %s\n", pyval.Int(beat["pid"]), pyval.Str(beat["last_tick"]))
	} else {
		fmt.Println("engine    : not running")
	}
	fmt.Printf("sessions  : %d with hooks, %d live without hooks\n", len(sessions), len(unhooked))
	for _, s := range sessions {
		quiet, _ := render.AgeSeconds(s["last_event"], now)
		running := 0
		for _, ag := range pyval.Map(s["agents"]) {
			if pyval.EqualStr(pyval.Map(ag)["state"], "running") {
				running++
			}
		}
		name := pyval.Str(pyval.Or(s["name"], s["project"], "?"))
		phase := pyval.Str(pyval.Or(s["phase"], "?"))
		note := pyval.Str(pyval.Or(s["activity"], s["waiting_reason"], ""))
		fmt.Printf("  %s  %s %s %4d min ago  agents:%d  %s\n", pyval.Cut(pyval.Str(s["session_id"]), 8), pad(name, 20), pad(phase, 8), int(quiet)/60, running, note)
	}
	for _, e := range unhooked {
		fmt.Printf("  %s  %s %s  no hooks · started in %s\n", pyval.Cut(pyval.Str(e["sessionId"]), 8),
			pad(pyval.Str(pyval.Or(e["name"], "?")), 20), pad(pyval.Str(pyval.Or(e["status"], "?")), 8), pyval.Str(e["cwd"]))
	}
	if st, err := os.Stat(filepath.Join(cfg.StateDir, "hook.log")); err == nil && st.Size() > 0 {
		fmt.Printf("hook errors logged in %s\n", filepath.Join(cfg.StateDir, "hook.log"))
	}
	return 0
}

func orEmpty(v []map[string]any) []map[string]any {
	if v == nil {
		return []map[string]any{}
	}
	return v
}

func cmdSync(cfg *config.Config, _ []string) int {
	agents := cfg.AgentAdapters
	if !cfg.AgentAdaptersSet {
		agents = adapters.InstalledAgents(home())
	}
	done, err := install.SyncHooks(cfg.ProjectRoots, install.NewCommands(binary(cfg)), agents, install.BackupDir(cfg.StateDir))
	for _, d := range done {
		fmt.Println("hooks installed:", d)
	}
	if len(done) == 0 && err == nil {
		fmt.Println("all project folders have current hooks")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "devmonitor sync:", err)
		return 1
	}
	return 0
}

var installUsage = `usage: devmonitor install|uninstall hooks|skill|service|agent|all [agent]
  --project DIR (repeatable) | --all-projects [ROOT] | --global | --settings FILE
  --dry-run   --enable (install service: start it now)`

// settingsTargets resolves --settings / --project / --all-projects / --global into
// (settings file, project dir or "").
func settingsTargets(a *args) ([][2]string, error) {
	if s := a.str("settings"); s != "" {
		return [][2]string{{config.Expand(s), ""}}, nil
	}
	var projects []string
	for _, p := range a.opts["project"] {
		abs, err := filepath.Abs(config.Expand(p))
		if err != nil {
			return nil, err
		}
		projects = append(projects, abs)
	}
	if a.has("all-projects") {
		root := a.str("all-projects")
		if root == "" {
			root = filepath.Join(home(), "Projects")
		}
		projects = append(projects, install.ProjectDirs([]string{config.Expand(root)}, true)...)
	}
	if a.bools["global"] {
		return [][2]string{{filepath.Join(home(), ".claude", "settings.json"), ""}}, nil
	}
	if len(projects) == 0 {
		return nil, fmt.Errorf("name the projects: --project <dir> (repeatable) or --all-projects [root]; --global for ~/.claude/settings.json")
	}
	seen := map[string]bool{}
	var out [][2]string
	for _, p := range projects {
		if !seen[p] {
			seen[p] = true
			out = append(out, [2]string{install.ProjectSettings(p), p})
		}
	}
	return out, nil
}

func cmdInstall(cfg *config.Config, raw []string, remove bool) int {
	a := parseArgs(raw, []string{"project", "settings"}, []string{"global", "dry-run", "enable"}, []string{"all-projects"})
	what := a.arg(0)
	if len(a.errors) > 0 || !contains([]string{"hooks", "skill", "service", "agent", "all"}, what) {
		fmt.Fprintln(os.Stderr, installUsage)
		return 2
	}
	bin := binary(cfg)
	dry := a.bools["dry-run"]
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "devmonitor:", err)
		return 1
	}
	if what == "agent" {
		return agentInstall(a, bin, remove)
	}
	if what == "hooks" || what == "all" {
		targets, err := settingsTargets(a)
		if err != nil {
			return fail(err)
		}
		for _, t := range targets {
			var note string
			if remove {
				if _, err := os.Stat(t[0]); err != nil {
					continue
				}
				note, err = install.UninstallHooks(t[0], install.BackupDir(cfg.StateDir), dry)
			} else {
				note, err = install.InstallHooks(t[0], install.NewCommands(bin), install.BackupDir(cfg.StateDir), dry)
			}
			if err != nil {
				return fail(err)
			}
			fmt.Println(note)
			if !remove && t[1] != "" && !dry {
				if n, err := install.EnsureIgnored(t[1], ".claude/settings.local.json"); err == nil && n != "" {
					fmt.Println("  " + n)
				}
			}
		}
	}
	if (what == "skill" || what == "all") && !dry {
		var note string
		var err error
		if remove {
			note, err = install.UninstallSkill(install.SkillRoot(home()))
		} else {
			if repoDir == "" {
				return fail(fmt.Errorf("this binary does not know its checkout (built without -X main.repoDir); link the skill by hand"))
			}
			note, err = install.InstallSkill(install.SkillRoot(home()), filepath.Join(repoDir, "skills", "devmonitor"))
		}
		if err != nil {
			return fail(err)
		}
		fmt.Println(note)
	}
	if (what == "service" || what == "all") && !dry {
		var note string
		var err error
		if remove {
			note, err = install.UninstallService(home(), install.IsMacOS())
		} else {
			note, err = install.InstallService(install.ServiceOptions{Home: home(), Binary: bin, StateDir: cfg.StateDir,
				Enable: a.bools["enable"], Darwin: install.IsMacOS(), CheckPush: checkPush(cfg)})
		}
		if err != nil {
			return fail(err)
		}
		fmt.Println(note)
	}
	return 0
}

func agentInstall(a *args, bin string, remove bool) int {
	agent := a.arg(1)
	if agent == "" {
		agent = "all"
	}
	if agent != "all" && !contains(adapters.Adapters, agent) {
		fmt.Fprintf(os.Stderr, "devmonitor: unknown agent %q (one of %s, all)\n", agent, strings.Join(adapters.Adapters, ", "))
		return 2
	}
	agents := []string{agent}
	if agent == "all" {
		agents = append([]string(nil), adapters.Adapters...)
	}
	if contains(agents, "hermes") {
		var rest []string
		for _, x := range agents {
			if x != "hermes" {
				rest = append(rest, x)
			}
		}
		agents = rest
		if !remove {
			fmt.Println("Hermes has only a global config; add this yourself:\n" + adapters.HermesSnippet(bin))
		}
		if agent == "hermes" {
			return 0
		}
	}
	var projects []string
	for _, p := range a.opts["project"] {
		abs, _ := filepath.Abs(config.Expand(p))
		projects = append(projects, abs)
	}
	if a.has("all-projects") {
		root := a.str("all-projects")
		if root == "" {
			root = filepath.Join(home(), "Projects")
		}
		projects = append(projects, install.ProjectDirs([]string{config.Expand(root)}, true)...)
	}
	if len(projects) == 0 {
		fmt.Fprintln(os.Stderr, "name the projects: --project <dir> (repeatable) or --all-projects [root]")
		return 2
	}
	for _, project := range projects {
		for _, ag := range agents {
			var note string
			var err error
			if remove {
				note, err = adapters.Uninstall(project, ag)
			} else {
				note, err = adapters.Install(project, ag, bin, a.bools["dry-run"])
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "devmonitor:", err)
				return 1
			}
			if note != "" {
				fmt.Println(note)
			}
		}
	}
	if !remove && contains(agents, "codex") {
		fmt.Println("Codex: trust the new hooks once with /hooks in each project.")
	}
	if !remove && contains(agents, "opencode") {
		fmt.Println("OpenCode: a running server loads .opencode/plugins/ with its next session in the project.")
	}
	if !remove && contains(agents, "pi") {
		fmt.Println("Pi: trust each project once so it loads .pi/extensions/.")
	}
	return 0
}

// checkPush is set by link.go (the spoke's first connection after a launchd start).
var checkPush = func(cfg *config.Config) func() string { return nil }
