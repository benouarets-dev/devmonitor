package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/adapters"
	"github.com/benouarets-dev/devmonitor/internal/clock"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/install"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// HeartbeatEvery is how often the heartbeat file is rewritten when nothing changed.
const HeartbeatEvery = 10 * time.Second

// Extension adds work to every pass: the hub and the spoke of the host link.
type Extension interface {
	// Pass runs after the local tick and adds its counters and status to beat.
	Pass(cfg *config.Config, stats *Stats, beat map[string]any)
	// Close stops the extension when the engine stops.
	Close()
}

// Options tunes Run.
type Options struct {
	Once       bool
	Extensions []Extension
	// Log receives one-line status messages (default: stdout).
	Log func(string)
	// Wake makes the loop run a pass before the interval is over.
	Wake <-chan struct{}
}

// HeartbeatPath is the engine's heartbeat file.
func HeartbeatPath(cfg *config.Config) string { return filepath.Join(cfg.StateDir, "engine.json") }

// Run runs passes until ctx ends (or once) and keeps the heartbeat file current.
func Run(ctx context.Context, cfg *config.Config, opt Options) error {
	logf := opt.Log
	if logf == nil {
		logf = func(s string) { fmt.Println(s) }
	}
	started := clock.NowISO()
	scan := &ProcScan{}
	var nextSync time.Time
	syncSig := ""
	var synced []string
	var nextBeat time.Time
	var lastStats map[string]any
	home, _ := os.UserHomeDir()
	defer func() {
		for _, e := range opt.Extensions {
			e.Close()
		}
	}()
	for {
		if len(cfg.ProjectRoots) > 0 && !time.Now().Before(nextSync) {
			nextSync = time.Now().Add(time.Duration(cfg.SyncInterval * float64(time.Second)))
			if sig := install.SyncSignature(cfg.ProjectRoots); sig != syncSig {
				// git only runs when repos, worktrees or settings changed
				agents := cfg.AgentAdapters
				if !cfg.AgentAdaptersSet {
					agents = adapters.InstalledAgents(home)
				}
				done, err := install.SyncHooks(cfg.ProjectRoots, install.NewCommands(cfg.Binary), agents, install.BackupDir(cfg.StateDir))
				if len(done) > 0 {
					logf("Hooks installiert in: " + strings.Join(done, ", "))
					synced = append(synced, done...)
					if len(synced) > 20 {
						synced = synced[len(synced)-20:]
					}
				}
				if err != nil {
					logf(fmt.Sprintf("Hook-Sync fehlgeschlagen: %v", err))
				} else {
					syncSig = install.SyncSignature(cfg.ProjectRoots)
				}
			}
		}
		st := Tick(cfg, clock.Now(), scan)
		beat := map[string]any{}
		for _, e := range opt.Extensions {
			e.Pass(cfg, &st, beat)
		}
		stats := map[string]any{"sessions": st.Sessions, "written": st.Written, "removed": st.Removed}
		for k, v := range beat {
			stats[k] = v
		}
		// Heartbeat: every 10 s, or at once when the counters change (fewer disk writes).
		if opt.Once || fmt.Sprint(stats) != fmt.Sprint(lastStats) || !time.Now().Before(nextBeat) {
			nextBeat = time.Now().Add(HeartbeatEvery)
			lastStats = stats
			roots := []string{}
			roots = append(roots, cfg.ProjectRoots...)
			out := map[string]any{
				"pid":             os.Getpid(),
				"started":         started,
				"last_tick":       clock.NowISO(),
				"interval":        cfg.Interval,
				"heartbeat_every": HeartbeatEvery.Seconds(),
				"tasks_dir":       cfg.TasksDir,
				"project_roots":   roots,
				"recently_synced": append([]string{}, synced...),
				"host":            cfg.Host,
				"push_url":        nilIfEmpty(cfg.PushURL),
				"receive":         nil,
				"implementation":  "go",
			}
			for k, v := range stats {
				out[k] = v
			}
			store.WriteJSON(HeartbeatPath(cfg), out, false)
		}
		if opt.Once {
			return nil
		}
		timer := time.NewTimer(time.Duration(cfg.Interval * float64(time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
			os.Remove(HeartbeatPath(cfg))
			return nil
		case <-opt.Wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
