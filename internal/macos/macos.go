// Package macos builds the small signed app the engine runs in on macOS, so Local Network
// privacy can allow it.
//
// launchd agents without an app bundle are silently blocked from the LAN on macOS 15+
// (EHOSTUNREACH, "no route to host"), and never show up in System Settings > Privacy &
// Security > Local Network. BuildApp creates
//
//	~/Library/Application Support/devmonitor/DevmonitorEngine.app
//
// with NSLocalNetworkUsageDescription and a copy of the devmonitor binary itself as
// Contents/MacOS/devmonitor-engine; the launch agent runs that copy (`run`), so the app is
// the responsible process. The app is ad-hoc signed; macOS asks once ("devmonitor would
// like to find devices on your local network"), or the user enables "devmonitor" in that
// settings list. The bundle is rebuilt only when its stamp (binary and Info.plist) changes,
// so the permission persists between restarts.
//
// Everything here compiles on every platform; only BuildApp with sign=true needs codesign.
package macos

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// BundleID is the engine app's bundle identifier (also the launchd label).
	BundleID = "dev.devmonitor.engine"
	// AppName is the bundle's folder name.
	AppName = "DevmonitorEngine.app"
	// Executable is the bundle's executable name.
	Executable = "devmonitor-engine"
)

// InfoPlist is the bundle's Info.plist.
var InfoPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>` + BundleID + `</string>
  <key>CFBundleName</key><string>devmonitor</string>
  <key>CFBundleDisplayName</key><string>devmonitor</string>
  <key>CFBundleExecutable</key><string>` + Executable + `</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>1.0</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>LSUIElement</key><true/>
  <key>LSMinimumSystemVersion</key><string>11.0</string>
  <key>NSLocalNetworkUsageDescription</key>
  <string>devmonitor sends your coding sessions to the dashboard machine on your local network and fetches messages for them.</string>
</dict>
</plist>
`

// LocalNetworkHint tells the user how to allow the engine's LAN access.
const LocalNetworkHint = `macOS blocks devmonitor's local network access (No route to host). Allow "devmonitor" ` +
	"in System Settings > Privacy & Security > Local Network, then: devmonitor install service --enable"

// AppDir is the bundle's path under home.
func AppDir(home string) string {
	return filepath.Join(home, "Library", "Application Support", "devmonitor", AppName)
}

// ExecutablePath is the bundle's executable: a copy of the devmonitor binary, used only as
// a stable launcher ("spawn") for the installed binary.
func ExecutablePath(app string) string {
	return filepath.Join(app, "Contents", "MacOS", Executable)
}

// StampFile keeps the stamp of the last signed build, next to the bundle.
func StampFile(app string) string {
	return filepath.Join(filepath.Dir(app), filepath.Base(app)+".stamp")
}

// LauncherVersion names the launcher protocol of the bundle's executable: it runs
// "<exe> spawn <binary> run". Raise it only when that protocol changes, because every
// rebuild of the bundle costs a new Local Network approval on the Mac.
const LauncherVersion = "1"

// Stamp identifies a bundle build: launcher protocol, Info.plist and bundle id. It does not
// depend on the binary, so updates keep the signed app and its Local Network approval.
func Stamp(binary string) (string, error) {
	if _, err := os.Stat(binary); err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte("launcher " + LauncherVersion + "\n" + InfoPlist + BundleID))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Codesign runs codesign; tests replace it.
var Codesign = func(args ...string) error {
	out, err := exec.Command("codesign", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("codesign %s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// BuildApp writes the bundle at app with a copy of binary as its executable. With sign it
// signs the bundle ad hoc and keeps a stamp; an unchanged, still valid bundle is left
// alone so macOS keeps the Local Network permission. Returns the executable path.
func BuildApp(app, binary string, sign bool) (string, error) {
	exe := ExecutablePath(app)
	stamp, err := Stamp(binary)
	if err != nil {
		return "", err
	}
	if sign {
		if old, err := os.ReadFile(StampFile(app)); err == nil && string(old) == stamp {
			if _, err := os.Stat(exe); err == nil && Codesign("--verify", app) == nil {
				return exe, nil
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(InfoPlist), 0o644); err != nil {
		return "", err
	}
	if err := copyExecutable(binary, exe); err != nil {
		return "", err
	}
	if !sign {
		return exe, nil
	}
	if err := Codesign("--force", "--sign", "-", "--identifier", BundleID, app); err != nil {
		return "", err
	}
	if err := os.WriteFile(StampFile(app), []byte(stamp), 0o644); err != nil {
		return "", err
	}
	return exe, nil
}

// copyExecutable copies src to dst through a temp file and a rename, so a running copy
// (the engine itself) is never written in place.
func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// BlockedByLocalNetwork reports whether a push error means Local Network privacy blocks
// the engine (EHOSTUNREACH: errno 65, "no route to host").
func BlockedByLocalNetwork(err string) bool {
	e := strings.ToLower(err)
	return strings.Contains(e, "errno 65") || strings.Contains(e, "no route to host")
}
