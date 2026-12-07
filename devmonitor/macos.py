"""macOS: the engine runs inside a small signed app so Local Network privacy can allow it.

launchd agents without an app bundle (Homebrew python) are silently blocked from the
LAN on macOS 15+ (EHOSTUNREACH, "No route to host"), and never show up in System
Settings > Privacy & Security > Local Network. `build_app` creates
  ~/Library/Application Support/devmonitor/DevmonitorEngine.app
with NSLocalNetworkUsageDescription and a compiled launcher (macos/launcher.c) that
spawns `bin/devmonitor run` as a child, so the app is the responsible process. The app
is ad-hoc signed; macOS asks once ("devmonitor would like to find devices on your local
network"), or the user enables "devmonitor" in that settings list.
"""

from __future__ import annotations

import subprocess
from pathlib import Path

BUNDLE_ID = "dev.devmonitor.engine"
APP_NAME = "DevmonitorEngine.app"
EXECUTABLE = "devmonitor-engine"
LAUNCHER_SRC = Path(__file__).resolve().parent.parent / "macos" / "launcher.c"

INFO_PLIST = """<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>{bundle_id}</string>
  <key>CFBundleName</key><string>devmonitor</string>
  <key>CFBundleDisplayName</key><string>devmonitor</string>
  <key>CFBundleExecutable</key><string>{executable}</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>1.0</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>LSUIElement</key><true/>
  <key>LSMinimumSystemVersion</key><string>11.0</string>
  <key>NSLocalNetworkUsageDescription</key>
  <string>devmonitor sends your coding sessions to the dashboard machine on your local network and fetches messages for them.</string>
</dict>
</plist>
"""

LOCAL_NETWORK_HINT = (
    "macOS blocks devmonitor's local network access (No route to host). Allow \"devmonitor\" "
    "in System Settings > Privacy & Security > Local Network, then: devmonitor install service --enable"
)


def app_dir() -> Path:
    return Path.home() / "Library" / "Application Support" / "devmonitor" / APP_NAME


def launcher_path(app: Path | None = None) -> Path:
    return (app or app_dir()) / "Contents" / "MacOS" / EXECUTABLE


def build_app(app: Path | None = None, compile: bool = True) -> Path:
    """Writes the bundle, compiles the launcher and signs it ad hoc. Returns the launcher path.
    Raises RuntimeError when no C compiler is available (xcode-select --install)."""
    app = app or app_dir()
    exe = launcher_path(app)
    stamp = _stamp()
    stamp_file = app.parent / f"{app.name}.stamp"
    if compile and exe.exists() and stamp_file.exists() and stamp_file.read_text() == stamp \
            and subprocess.run(["codesign", "--verify", str(app)], capture_output=True).returncode == 0:
        # Unchanged: keep the signed bundle, or macOS would ask for Local Network again.
        return exe
    contents = app / "Contents"
    (contents / "MacOS").mkdir(parents=True, exist_ok=True)
    (contents / "Info.plist").write_text(INFO_PLIST.format(bundle_id=BUNDLE_ID, executable=EXECUTABLE))
    if not compile:
        return exe
    # `xcrun clang` sets the SDK; a bare clang path finds no system headers (errno.h).
    attempts = [["xcrun", "clang"], ["cc"]]
    errors = []
    for compiler in attempts:
        try:
            subprocess.run([*compiler, "-O2", "-o", str(exe), str(LAUNCHER_SRC)], check=True,
                           capture_output=True, text=True)
            break
        except OSError as exc:
            errors.append(f"{compiler[0]}: {exc}")
        except subprocess.CalledProcessError as exc:
            errors.append(f"{' '.join(compiler)}: {(exc.stderr or '').strip().splitlines()[-1:] or exc}")
    else:
        raise RuntimeError("cannot compile the launcher (" + "; ".join(map(str, errors)) +
                           "); install the command line tools: xcode-select --install")
    subprocess.run(["codesign", "--force", "--sign", "-", "--identifier", BUNDLE_ID, str(app)],
                   check=True, capture_output=True)
    stamp_file.write_text(stamp)
    return exe


def _stamp() -> str:
    import hashlib

    h = hashlib.sha256(LAUNCHER_SRC.read_bytes())
    h.update(INFO_PLIST.encode() + BUNDLE_ID.encode())
    return h.hexdigest()


def blocked_by_local_network(error: str | None) -> bool:
    return bool(error) and ("Errno 65" in error or "No route to host" in error)
