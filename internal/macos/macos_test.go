package macos

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// plistDict reads the top-level <dict> of a plist into key -> value text ("true" for <true/>).
func plistDict(t *testing.T, data []byte) map[string]string {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	dec.Strict = false
	out := map[string]string{}
	key, inKey, inVal := "", false, false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch v := tok.(type) {
		case xml.StartElement:
			switch v.Name.Local {
			case "key":
				inKey = true
			case "string":
				inVal = true
			case "true", "false":
				out[key] = v.Name.Local
			}
		case xml.EndElement:
			inKey, inVal = false, false
		case xml.CharData:
			if inKey {
				key = string(v)
			} else if inVal {
				out[key] = string(v)
			}
		}
	}
	return out
}

func TestEngineAppBundle(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "devmonitor")
	os.WriteFile(bin, []byte("binary v1"), 0o755)
	app := filepath.Join(dir, "support", AppName)
	var calls [][]string
	orig := Codesign
	Codesign = func(args ...string) error { calls = append(calls, args); return nil }
	defer func() { Codesign = orig }()

	exe, err := BuildApp(app, bin, false)
	if err != nil || filepath.Base(exe) != Executable {
		t.Fatalf("%s %v", exe, err)
	}
	data, _ := os.ReadFile(filepath.Join(app, "Contents", "Info.plist"))
	info := plistDict(t, data)
	if info["CFBundleIdentifier"] != "dev.devmonitor.engine" || info["CFBundleExecutable"] != Executable ||
		info["NSLocalNetworkUsageDescription"] == "" || info["LSUIElement"] != "true" {
		t.Fatalf("%v", info)
	}
	if b, _ := os.ReadFile(exe); string(b) != "binary v1" || len(calls) != 0 {
		t.Fatal("copy without signing")
	}

	if _, err := BuildApp(app, bin, true); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || strings.Join(calls[0], " ") != "--force --sign - --identifier dev.devmonitor.engine "+app {
		t.Fatalf("%v", calls)
	}
	// Unchanged: verified only, never re-signed.
	BuildApp(app, bin, true)
	if len(calls) != 2 || calls[1][0] != "--verify" {
		t.Fatalf("%v", calls)
	}
	// A new binary keeps the signed app (and its Local Network approval): the app only
	// launches the installed binary, so it is verified, never copied or signed again.
	os.WriteFile(bin, []byte("binary v2"), 0o755)
	BuildApp(app, bin, true)
	if len(calls) != 3 || calls[2][0] != "--verify" {
		t.Fatalf("%v", calls)
	}
	if b, _ := os.ReadFile(exe); string(b) != "binary v1" {
		t.Fatal("app launcher replaced by an update")
	}
	if st, _ := os.Stat(exe); st.Mode()&0o111 == 0 {
		t.Fatal("not executable")
	}
}

func TestBlockedByLocalNetwork(t *testing.T) {
	if !BlockedByLocalNetwork("URLError: [Errno 65] No route to host") ||
		!BlockedByLocalNetwork("dial tcp 192.168.1.24:8791: connect: no route to host") {
		t.Fatal("not detected")
	}
	if BlockedByLocalNetwork("HTTP 401") || BlockedByLocalNetwork("") {
		t.Fatal("false positive")
	}
	if AppDir("/h") != "/h/Library/Application Support/devmonitor/DevmonitorEngine.app" {
		t.Fatal(AppDir("/h"))
	}
}
