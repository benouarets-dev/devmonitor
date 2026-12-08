// Command devmonitor streams the activity of coding-agent sessions (Claude Code, Codex, Pi,
// Hermes, Gemini CLI and others) into the opngw dashboard (data/tasks.d) and relays messages
// between sessions on this and other machines. Docs: README.md and skills/devmonitor/SKILL.md.
package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/adapters"
	"github.com/benouarets-dev/devmonitor/internal/agents"
	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/engine"
	"github.com/benouarets-dev/devmonitor/internal/hook"
)

// version is set at build time (-ldflags "-X main.version=<commit>").
var version = "dev"

const usage = `usage: devmonitor <command> [args]

commands:
  hook                 handle one Claude Code hook event (JSON on stdin)
  inbox                wait for peer messages of this session (asyncRewake hook)
  event                handle neutral events from other agents' adapters (JSON on stdin)
  adapter <agent>      handle a native hook event of another coding agent (stdin)
  run [--once] [--interval S]   run the engine
  status [--json]      show engine and session state
  task <owner> <title> <state> [note] [--estimate N] [--remove] [--clear]
  sync                 install per-project hooks into new repos and worktrees
  install|uninstall hooks|skill|service|agent|all [...]
  remote token|receive|push|invite|configure|off|status [...]
  msg send|peers|inbox [...]
  update [--check] [--force]
  version`

func main() {
	started := time.Now().UnixMilli()
	os.Exit(run(os.Args[1:], started))
}

func run(argv []string, startedMs int64) int {
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" || argv[0] == "help" {
		fmt.Fprintln(os.Stderr, usage)
		if len(argv) == 0 {
			return 2
		}
		return 0
	}
	cmd, rest := argv[0], argv[1:]
	switch cmd {
	case "hook":
		// Hooks never fail and print nothing.
		return hook.Run(os.Stdin, startedMs)
	case "spawn":
		return cmdSpawn(argv[1:])
	case "version", "--version":
		fmt.Println("devmonitor", version)
		return 0
	}
	cfg, err := config.Load()
	if err != nil {
		if cmd == "event" || cmd == "adapter" || cmd == "inbox" {
			return 0
		}
		fmt.Fprintf(os.Stderr, "devmonitor: %s: %v\n", config.Path(), err)
		return 1
	}
	switch cmd {
	case "event":
		return cmdEvent(cfg, os.Stdin, startedMs)
	case "run":
		return cmdRun(cfg, rest)
	case "task":
		return cmdTask(cfg, rest)
	case "status":
		return cmdStatus(cfg, rest)
	case "sync":
		return cmdSync(cfg, rest)
	case "install":
		return cmdInstall(cfg, rest, false)
	case "uninstall":
		return cmdInstall(cfg, rest, true)
	}
	if fn, ok := extraCommands[cmd]; ok {
		return fn(cfg, rest, startedMs)
	}
	fmt.Fprintf(os.Stderr, "devmonitor: unknown command %q\n%s\n", cmd, usage)
	return 2
}

// extraCommands are registered by other files of this package (remote, msg, inbox, adapter,
// update).
var extraCommands = map[string]func(*config.Config, []string, int64) int{}

// cmdEvent handles neutral events: one JSON object or JSON lines on stdin. Like a hook it
// never fails the caller: errors go to hook.log, exit code 0.
func cmdEvent(cfg *config.Config, stdin io.Reader, startedMs int64) int {
	raw, err := io.ReadAll(stdin)
	if err != nil {
		hook.LogError(cfg, err, nil)
		return 0
	}
	trimmed := bytes.TrimSpace(raw)
	var lines [][]byte
	if bytes.HasPrefix(trimmed, []byte("{")) && !bytes.Contains(trimmed, []byte("\n{")) {
		lines = [][]byte{trimmed}
	} else {
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			lines = append(lines, append([]byte(nil), sc.Bytes()...))
		}
	}
	for _, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		// Whole numbers stay int64 (pid, token counts), as in the adapters' payloads.
		v, err := adapters.ParsePayloadStrict(line)
		if err != nil {
			hook.LogError(cfg, err, nil)
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					hook.LogError(cfg, fmt.Errorf("panic: %v", r), nil)
				}
			}()
			if _, err := agents.Handle(cfg, v, startedMs); err != nil {
				hook.LogError(cfg, err, nil)
			}
		}()
	}
	return 0
}

// engineExtensions builds the link extensions (hub, spoke); set by link.go.
var engineExtensions = func(cfg *config.Config, logf func(string)) ([]engine.Extension, error) { return nil, nil }

func cmdRun(cfg *config.Config, raw []string) int {
	a := parseArgs(raw, []string{"interval"}, []string{"once"}, nil)
	if len(a.errors) > 0 {
		fmt.Fprintln(os.Stderr, "usage: devmonitor run [--once] [--interval S]")
		return 2
	}
	if v, ok, err := a.num("interval"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	} else if ok && v > 0 {
		cfg.Interval = v
	}
	if cfg.Binary == "" {
		if exe, err := os.Executable(); err == nil {
			cfg.Binary = exe
		}
	}
	logf := func(s string) { fmt.Println(s) }
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var exts []engine.Extension
	if !a.bools["once"] {
		var err error
		if exts, err = engineExtensions(cfg, logf); err != nil {
			logf(fmt.Sprintf("Verbindung nicht gestartet: %v", err))
		}
	}
	if err := engine.Run(ctx, cfg, engine.Options{Once: a.bools["once"], Extensions: exts, Log: logf}); err != nil {
		fmt.Fprintln(os.Stderr, "devmonitor run:", err)
		return 1
	}
	return 0
}

func pad(s string, n int) string {
	if len([]rune(s)) >= n {
		return s
	}
	return s + strings.Repeat(" ", n-len([]rune(s)))
}
