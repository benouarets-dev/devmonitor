package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

var taskStates = []string{"running", "blocked", "queued", "done"}

// cmdTask reports a manual task, the same shape as the dashboard's `pnpm task`:
// task <owner> <title> <state> [note] [--estimate N] [--remove] [--clear].
func cmdTask(cfg *config.Config, raw []string) int {
	a := parseArgs(raw, []string{"estimate"}, []string{"remove", "clear"}, nil)
	if len(a.errors) > 0 || a.arg(0) == "" {
		fmt.Fprintln(os.Stderr, "usage: devmonitor task <owner> <title> <state> [note] [--estimate N] [--remove] [--clear]")
		return 2
	}
	owner, title, state := a.arg(0), a.arg(1), a.arg(2)
	if state != "" && !contains(taskStates, state) {
		fmt.Fprintf(os.Stderr, "devmonitor task: state must be one of %s\n", strings.Join(taskStates, ", "))
		return 2
	}
	estimate, hasEstimate, err := a.num("estimate")
	if err != nil {
		fmt.Fprintln(os.Stderr, "devmonitor task:", err)
		return 2
	}
	path := filepath.Join(cfg.TasksDir, store.SafeName(owner)+".json")
	var count int
	err = store.Locked(filepath.Join(cfg.StateDir, "manual.lock"), func() error {
		data := store.ReadMap(path)
		if data == nil {
			data = map[string]any{"owner": owner, "tasks": []any{}}
		}
		var tasks []any
		if list, ok := data["tasks"].([]any); ok {
			for _, t := range list {
				if _, ok := t.(map[string]any); ok {
					tasks = append(tasks, t)
				}
			}
		}
		switch {
		case a.bools["clear"]:
			tasks = nil
		case a.bools["remove"]:
			var kept []any
			for _, t := range tasks {
				if t.(map[string]any)["title"] != title {
					kept = append(kept, t)
				}
			}
			tasks = kept
		default:
			if title == "" || state == "" {
				return fmt.Errorf("usage: devmonitor task <owner> <title> <state> [note]")
			}
			var task map[string]any
			for _, t := range tasks {
				if t.(map[string]any)["title"] == title {
					task = t.(map[string]any)
				}
			}
			if task == nil {
				task = map[string]any{"title": title}
				tasks = append(tasks, task)
			}
			if state == "running" && task["state"] != "running" {
				task["started"] = clock.NowISO()
			}
			task["state"] = state
			if len(a.pos) > 3 {
				task["note"] = a.arg(3)
			}
			if hasEstimate {
				task["estimate_min"] = int64(estimate)
			}
		}
		if tasks == nil {
			tasks = []any{}
		}
		data["owner"] = owner
		data["updated"] = clock.NowISO()
		data["tasks"] = tasks
		count = len(tasks)
		_, err := store.WriteJSON(path, data, false)
		return err
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "devmonitor task:", err)
		return 1
	}
	fmt.Printf("%s: %d task(s)\n", path, count)
	return 0
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// setConfigKeys sets top-level keys in config.toml and keeps every other line.
func setConfigKeys(path string, values map[string]any, order []string) error {
	var lines []string
	if text, err := os.ReadFile(path); err == nil {
		lines = strings.Split(strings.TrimRight(string(text), "\n"), "\n")
		if len(lines) == 1 && lines[0] == "" {
			lines = nil
		}
	}
	for _, key := range order {
		v, err := json.Marshal(values[key])
		if err != nil {
			return err
		}
		line := key + " = " + string(v)
		done := false
		for i, old := range lines {
			if k, _, ok := strings.Cut(old, "="); ok && strings.TrimSpace(k) == key {
				lines[i], done = line, true
				break
			}
		}
		if !done {
			lines = append(lines, line)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}
