package install

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/macos"
)

// LaunchdLabel is the launch agent's label on macOS.
const LaunchdLabel = "dev.devmonitor.engine"

// SystemdUnitName is the systemd user unit on Linux.
const SystemdUnitName = "devmonitor.service"

// IsMacOS reports whether this is macOS.
func IsMacOS() bool { return runtime.GOOS == "darwin" }

// ServicePath is the unit (Linux) or launch agent plist (macOS) under home.
func ServicePath(home string, darwin bool) string {
	if darwin {
		return filepath.Join(home, "Library", "LaunchAgents", LaunchdLabel+".plist")
	}
	return filepath.Join(home, ".config", "systemd", "user", SystemdUnitName)
}

// systemdQuote quotes one ExecStart word when needed (spaces, quotes, backslashes, %).
func systemdQuote(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	if !strings.ContainsAny(s, " \t\"'\\") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// SystemdUnit is the user unit that runs `<binary> run`.
func SystemdUnit(binary string) string {
	return `[Unit]
Description=devmonitor engine (Claude Code activity -> opngw dashboard)

[Service]
ExecStart=` + systemdQuote(binary) + ` run
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
`
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// LaunchdPlist is the launch agent running args, tied to the engine app's bundle id so
// Local Network privacy attributes it to the app.
func LaunchdPlist(label string, args []string, path, log string) string {
	var a strings.Builder
	for _, arg := range args {
		a.WriteString("<string>" + xmlEscape(arg) + "</string>")
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + xmlEscape(label) + `</string>
  <key>ProgramArguments</key><array>` + a.String() + `</array>
  <key>AssociatedBundleIdentifiers</key><string>` + macos.BundleID + `</string>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>` + xmlEscape(path) + `</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>` + xmlEscape(log) + `</string>
  <key>StandardErrorPath</key><string>` + xmlEscape(log) + `</string>
</dict>
</plist>
`
}

// ServiceOptions configure InstallService.
type ServiceOptions struct {
	Home     string // the user's home (service file location, engine app)
	Binary   string // absolute path of the devmonitor binary
	StateDir string // engine.log on macOS
	Enable   bool   // load and start the service now
	// Darwin selects the launchd variant; set it to IsMacOS().
	Darwin bool
	// CheckPush, when set, runs after a launchd start and returns a line about the first
	// push (the engine's heartbeat; see macos.BlockedByLocalNetwork).
	CheckPush func() string
}

// runCommand runs a service manager command; tests replace it.
var runCommand = func(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func launchdDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

// InstallService writes the engine service and, with Enable, starts it. On macOS it builds
// the engine app first (macos.BuildApp) and runs the app's copy of the binary; without
// the app the engine still runs, but Local Network privacy blocks its pushes.
func InstallService(o ServiceOptions) (string, error) {
	path := ServicePath(o.Home, o.Darwin)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if !o.Darwin {
		if err := os.WriteFile(path, []byte(SystemdUnit(o.Binary)), 0o644); err != nil {
			return "", err
		}
		lines := []string{"unit written: " + path}
		if o.Enable {
			if out, err := runCommand("systemctl", "--user", "daemon-reload"); err != nil {
				return "", fmt.Errorf("systemctl --user daemon-reload: %v: %s", err, out)
			}
			if out, err := runCommand("systemctl", "--user", "enable", "--now", SystemdUnitName); err != nil {
				return "", fmt.Errorf("systemctl --user enable --now: %v: %s", err, out)
			}
			lines = append(lines, "enabled and started: systemctl --user status devmonitor")
		} else {
			lines = append(lines, "start with: systemctl --user daemon-reload && systemctl --user enable --now devmonitor")
		}
		return strings.Join(lines, "\n"), nil
	}
	log := filepath.Join(o.StateDir, "engine.log")
	if err := os.MkdirAll(o.StateDir, 0o755); err != nil {
		return "", err
	}
	var lines []string
	app := macos.AppDir(o.Home)
	argv := []string{o.Binary, "run"}
	if exe, err := macos.BuildApp(app, o.Binary, true); err == nil {
		// The app stays the responsible process (Local Network) and starts the current
		// binary as its child, so updates never touch the signed app.
		argv = []string{exe, "spawn", o.Binary, "run"}
		lines = append(lines, fmt.Sprintf("engine app: %s (Local Network: \"devmonitor\")", app))
	} else {
		lines = append(lines, fmt.Sprintf("WARNING: no engine app (%v). The engine runs without it, and macOS "+
			"Local Network privacy will block its pushes to other machines.", err))
	}
	envPath := os.Getenv("PATH")
	if envPath == "" {
		envPath = "/usr/bin:/bin"
	}
	if err := os.WriteFile(path, []byte(LaunchdPlist(LaunchdLabel, argv, envPath, log)), 0o644); err != nil {
		return "", err
	}
	lines = append([]string{"launch agent written: " + path}, lines...)
	if o.Enable {
		if err := launchdReload(path); err != nil {
			return "", err
		}
		lines = append(lines, fmt.Sprintf("loaded: launchctl print %s/%s · log %s", launchdDomain(), LaunchdLabel, log))
		if o.CheckPush != nil {
			lines = append(lines, o.CheckPush())
		}
	} else {
		lines = append(lines, fmt.Sprintf("start with: launchctl bootstrap %s %s", launchdDomain(), path))
	}
	return strings.Join(lines, "\n"), nil
}

// launchdReload boots the agent out, then in; launchd needs a moment to unload, so
// bootstrap is retried.
func launchdReload(path string) error {
	_, _ = runCommand("launchctl", "bootout", launchdDomain()+"/"+LaunchdLabel)
	var out string
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		out, err = runCommand("launchctl", "bootstrap", launchdDomain(), path)
		if err == nil {
			return nil
		}
		time.Sleep(time.Duration(500+attempt*500) * time.Millisecond)
	}
	return fmt.Errorf("launchctl bootstrap failed (%v): %s", err, out)
}

// RestartHint is the command that restarts the engine service.
func RestartHint(darwin bool) string {
	if darwin {
		return fmt.Sprintf("launchctl kickstart -k %s/%s", launchdDomain(), LaunchdLabel)
	}
	return "systemctl --user restart devmonitor"
}

// UninstallService stops the service and removes its file.
func UninstallService(home string, darwin bool) (string, error) {
	path := ServicePath(home, darwin)
	if darwin {
		_, _ = runCommand("launchctl", "bootout", launchdDomain()+"/"+LaunchdLabel)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		return "launch agent removed: " + path, nil
	}
	_, _ = runCommand("systemctl", "--user", "disable", "--now", SystemdUnitName)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	_, _ = runCommand("systemctl", "--user", "daemon-reload")
	return "service removed: " + path, nil
}
