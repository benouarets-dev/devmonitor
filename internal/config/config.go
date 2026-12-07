// Package config holds devmonitor's settings: defaults, ~/.config/devmonitor/config.toml and
// the environment.
package config

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/benouarets-dev/devmonitor/internal/store"
)

// DefaultAllow lists the private and loopback networks the hub serves by default.
var DefaultAllow = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8",
	"100.64.0.0/10", "::1/128", "fc00::/7", "fe80::/10"}

// Config holds every setting. Durations are seconds.
type Config struct {
	TasksDir          string   // folder the dashboard reads (opngw-dashboard/data/tasks.d)
	StateDir          string   // per-session state, locks, usage offsets, heartbeat, hook log
	Interval          float64  // engine tick when nothing wakes it earlier
	QuietAfter        float64  // a working session without events this long gets a "quiet" note
	StaleAfter        float64  // sessions without events this long are removed
	KeepEnded         float64  // ended sessions stay visible (as done) this long
	KeepAgents        float64  // finished subagents stay listed this long
	Prefix            string   // file name prefix of generated task files; only these are deleted
	ClaudeSessionsDir string   // Claude Code's live session registry
	RegistrySessions  bool     // show registry sessions without hook state yet
	ProjectRoots      []string // roots whose repos and worktrees get per-project hooks
	SyncInterval      float64  // seconds between hook syncs
	Host              string   // this machine's name in task files and on the link
	PushURL           string   // spoke: the hub, e.g. http://192.168.1.24:8791
	TokenFile         string   // shared secret of hub and spokes (0600)
	ReceivePort       int      // hub: port of the link and the v1 receiver (0 = off)
	ReceiveBind       string
	ReceiveAllow      []string // client networks the hub serves
	RemoteStaleAfter  float64  // files of a host silent this long are removed
	ProcessAgents     bool     // show other coding agents found by process scan
	AgentAdapters     []string // nil: every agent installed on this machine
	AgentAdaptersSet  bool
	Binary            string // path of the devmonitor binary hooks call (set by install)
	TasksDirSet       bool   // tasks_dir came from the config file
}

// ConfigFile is the default config path.
func ConfigFile() string {
	return filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "devmonitor", "config.toml")
}

func xdg(env, fallback string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return filepath.Join(home(), fallback)
}

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

// Expand resolves a leading "~".
func Expand(p string) string {
	if p == "~" {
		return home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home(), p[2:])
	}
	return p
}

// DefaultHost is this machine's short host name, made safe.
func DefaultHost() string {
	name, err := os.Hostname()
	if err != nil {
		name = "unknown"
	}
	return HostName(strings.SplitN(name, ".", 2)[0])
}

// HostName makes a host name safe: SafeName without "--", at most 64 characters.
func HostName(name string) string {
	h := strings.ReplaceAll(store.SafeName(name), "--", "-")
	if len(h) > 64 {
		h = h[:64]
	}
	return h
}

// Defaults returns the settings without config file or environment.
func Defaults() *Config {
	return &Config{
		TasksDir:          filepath.Join(home(), "Projects", "opngw-dashboard", "data", "tasks.d"),
		StateDir:          filepath.Join(xdg("XDG_STATE_HOME", ".local/state"), "devmonitor"),
		Interval:          2,
		QuietAfter:        10 * 60,
		StaleAfter:        6 * 3600,
		KeepEnded:         15 * 60,
		KeepAgents:        60 * 60,
		Prefix:            "claude-",
		ClaudeSessionsDir: filepath.Join(home(), ".claude", "sessions"),
		RegistrySessions:  true,
		ProjectRoots:      []string{filepath.Join(home(), "Projects")},
		SyncInterval:      30,
		Host:              DefaultHost(),
		TokenFile:         filepath.Join(filepath.Dir(ConfigFile()), "token"),
		ReceiveBind:       "0.0.0.0",
		ReceiveAllow:      append([]string(nil), DefaultAllow...),
		RemoteStaleAfter:  180,
		ProcessAgents:     true,
	}
}

// SessionsDir is the folder of per-session state files.
func (c *Config) SessionsDir() string { return filepath.Join(c.StateDir, "sessions") }

// Path is the config file in use (DEVMONITOR_CONFIG or the default).
func Path() string {
	if v := os.Getenv("DEVMONITOR_CONFIG"); v != "" {
		return v
	}
	return ConfigFile()
}

// Load reads defaults, the config file and the environment. A broken config file is
// returned as an error together with the defaults.
func Load() (*Config, error) {
	cfg := Defaults()
	var loadErr error
	data := map[string]any{}
	if text, err := os.ReadFile(Path()); err == nil {
		parsed, err := parseTOML(string(text))
		if err != nil {
			loadErr = err
		} else {
			data = parsed
		}
	}
	apply(cfg, data)
	if v := os.Getenv("DEVMONITOR_STATE_DIR"); v != "" {
		cfg.StateDir = Expand(v)
	}
	if cfg.PushURL != "" && !cfg.TasksDirSet {
		// No dashboard here: render into the state dir and send from there.
		cfg.TasksDir = filepath.Join(cfg.StateDir, "tasks.d")
	}
	if v := os.Getenv("DEVMONITOR_TASKS_DIR"); v != "" {
		cfg.TasksDir = Expand(v)
	}
	if v := os.Getenv("DEVMONITOR_CLAUDE_SESSIONS"); v != "" {
		cfg.ClaudeSessionsDir = Expand(v)
	}
	return cfg, loadErr
}

func apply(cfg *Config, d map[string]any) {
	str := func(k string) (string, bool) {
		v, ok := d[k]
		if !ok {
			return "", false
		}
		s, ok := v.(string)
		return s, ok
	}
	num := func(k string) (float64, bool) {
		switch v := d[k].(type) {
		case int64:
			return float64(v), true
		case float64:
			return v, true
		}
		return 0, false
	}
	boolean := func(k string) (bool, bool) {
		b, ok := d[k].(bool)
		return b, ok
	}
	strs := func(k string) ([]string, bool) {
		arr, ok := d[k].([]any)
		if !ok {
			return nil, false
		}
		out := []string{}
		for _, x := range arr {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out, true
	}
	if v, ok := str("tasks_dir"); ok {
		cfg.TasksDir, cfg.TasksDirSet = Expand(v), true
	}
	if v, ok := str("state_dir"); ok {
		cfg.StateDir = Expand(v)
	}
	if v, ok := num("interval"); ok {
		cfg.Interval = v
	}
	if v, ok := num("quiet_after_min"); ok {
		cfg.QuietAfter = v * 60
	}
	if v, ok := num("stale_after_h"); ok {
		cfg.StaleAfter = v * 3600
	}
	if v, ok := num("keep_ended_min"); ok {
		cfg.KeepEnded = v * 60
	}
	if v, ok := num("keep_agents_min"); ok {
		cfg.KeepAgents = v * 60
	}
	if v, ok := str("claude_sessions_dir"); ok {
		cfg.ClaudeSessionsDir = Expand(v)
	}
	if v, ok := boolean("registry_sessions"); ok {
		cfg.RegistrySessions = v
	}
	if v, ok := strs("project_roots"); ok {
		cfg.ProjectRoots = nil
		for _, p := range v {
			cfg.ProjectRoots = append(cfg.ProjectRoots, Expand(p))
		}
	}
	if v, ok := num("sync_interval"); ok {
		cfg.SyncInterval = v
	}
	if v, ok := str("prefix"); ok {
		cfg.Prefix = v
	}
	if v, ok := str("host"); ok {
		cfg.Host = HostName(v)
	}
	if v, ok := str("push_url"); ok {
		cfg.PushURL = v
	}
	if v, ok := str("token_file"); ok {
		cfg.TokenFile = Expand(v)
	}
	if v, ok := num("receive_port"); ok {
		cfg.ReceivePort = int(v)
	}
	if v, ok := str("receive_bind"); ok {
		cfg.ReceiveBind = v
	}
	if v, ok := strs("receive_allow"); ok {
		cfg.ReceiveAllow = v
	}
	if v, ok := str("binary"); ok && v != "" {
		cfg.Binary = Expand(v)
	}
	if v, ok := strs("agent_adapters"); ok {
		cfg.AgentAdapters, cfg.AgentAdaptersSet = v, true
	}
	if v, ok := boolean("process_agents"); ok {
		cfg.ProcessAgents = v
	}
	if v, ok := num("remote_stale_after_min"); ok {
		cfg.RemoteStaleAfter = v * 60
	}
}
