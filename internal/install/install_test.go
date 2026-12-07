package install

import (
	"encoding/json"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/benouarets-dev/devmonitor/internal/macos"
)

var testCmds = Commands{Binary: "/r/devmonitor", Hook: "/r/devmonitor hook", Inbox: "/r/devmonitor inbox"}

func gitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no global excludes file
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sorted(list []string) []string {
	out := append([]string(nil), list...)
	sort.Strings(out)
	return out
}

func TestMergeKeepsForeignHooks(t *testing.T) {
	foreign := func() map[string]any {
		return map[string]any{"theme": "dark", "hooks": map[string]any{"Stop": []any{
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "other"}}}}}}
	}
	settings := foreign()
	MergeHooks(settings, testCmds)
	MergeHooks(settings, testCmds) // idempotent
	hooks := settings["hooks"].(map[string]any)
	if len(hooks["Stop"].([]any)) != 2 || len(hooks["PreToolUse"].([]any)) != 1 {
		t.Fatalf("%v", hooks)
	}
	StripHooks(settings)
	if !reflect.DeepEqual(settings, foreign()) {
		t.Fatalf("%v", settings)
	}
}

func TestHooksIncludeTheInboxListener(t *testing.T) {
	c := NewCommands("/opt/dev monitor/devmonitor")
	if c.Hook != "'/opt/dev monitor/devmonitor' hook" || c.Inbox != "'/opt/dev monitor/devmonitor' inbox" {
		t.Fatalf("%+v", c)
	}
	settings := MergeHooks(map[string]any{}, c)
	stop := settings["hooks"].(map[string]any)["Stop"].([]any)[0].(map[string]any)["hooks"].([]any)
	inbox := stop[1].(map[string]any)
	if inbox["asyncRewake"] != true || inbox["command"] != c.Inbox || inbox["timeout"] != InboxTimeout {
		t.Fatalf("%v", inbox)
	}
	pre := settings["hooks"].(map[string]any)["PreToolUse"].([]any)[0].(map[string]any)["hooks"].([]any)
	if len(pre) != 1 {
		t.Fatal("inbox on PreToolUse")
	}
	StripHooks(settings)
	if len(settings) != 0 {
		t.Fatalf("%v", settings)
	}
}

func TestInstallHooksFileWithBackup(t *testing.T) {
	dir := t.TempDir()
	backups := BackupDir(filepath.Join(dir, "state"))
	path := filepath.Join(dir, "settings.json")
	os.WriteFile(path, []byte(`{"theme": "x"}`), 0o644)
	if _, err := InstallHooks(path, testCmds, backups, false); err != nil {
		t.Fatal(err)
	}
	data := readJSON(t, path)
	if !reflect.DeepEqual(keys(data["hooks"].(map[string]any)), sorted(HookEvents)) {
		t.Fatalf("%v", data)
	}
	entries, _ := os.ReadDir(backups)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 2 || !strings.HasSuffix(names[0], ".last.json") || !strings.HasSuffix(names[1], ".original.json") {
		t.Fatalf("backups %v", names)
	}
	entry := data["hooks"].(map[string]any)["PreToolUse"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if entry["async"] != true {
		t.Fatal("not async")
	}
	if out, _ := InstallHooks(path, testCmds, backups, true); !strings.Contains(out, "PreToolUse") {
		t.Fatal("dry run")
	}
	os.WriteFile(path, []byte(`[1]`), 0o644)
	if _, err := InstallHooks(path, testCmds, backups, false); err == nil {
		t.Fatal("non-object settings accepted")
	}
}

// Python entries (python3 -S bin/devmonitor-hook / -inbox, the bin/devmonitor wrapper)
// are replaced in place, not duplicated.
func TestSyncMigratesPythonHooks(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "p")
	settings := ProjectSettings(proj)
	os.MkdirAll(filepath.Dir(settings), 0o755)
	old := map[string]any{}
	for _, e := range HookEvents {
		hooks := []any{map[string]any{"type": "command", "command": "python3 -S '/x/devmonitor/bin/devmonitor-hook'", "timeout": 10, "async": true}}
		if e == "Stop" || e == "SessionStart" {
			hooks = append(hooks, map[string]any{"type": "command", "command": "python3 -S /x/devmonitor/bin/devmonitor-inbox",
				"timeout": InboxTimeout, "asyncRewake": true})
		}
		old[e] = []any{map[string]any{"hooks": hooks}}
	}
	old["PreCompact"] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "/r/bin/devmonitor hook"}}}}
	b, _ := json.Marshal(map[string]any{"hooks": old})
	os.WriteFile(settings, b, 0o644)
	c := NewCommands("/usr/local/bin/devmonitor")
	if HasHooks(proj, c) {
		t.Fatal("old hooks count as current")
	}
	if _, err := InstallHooks(settings, c, BackupDir(filepath.Join(dir, "state")), false); err != nil {
		t.Fatal(err)
	}
	if !HasHooks(proj, c) {
		t.Fatal("hooks missing after install")
	}
	data := readJSON(t, settings)
	hooks := data["hooks"].(map[string]any)
	stop := hooks["Stop"].([]any)
	if len(stop) != 1 || strings.Contains(string(mustJSON(data)), "python3") {
		t.Fatalf("old entries kept: %s", mustJSON(data))
	}
	if _, ok := hooks["PreCompact"]; ok {
		t.Fatal("old wrapper entry kept")
	}
	if got := stop[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"]; got != "/usr/local/bin/devmonitor hook" {
		t.Fatalf("command %v", got)
	}
	for cmd, want := range map[string]bool{"python3 -S '/x/bin/devmonitor-hook'": true, "'/a b/devmonitor' inbox": true,
		"/r/bin/devmonitor hook": true, "other": false, "/usr/bin/monitor hook": false} {
		if IsOurs(cmd) != want {
			t.Errorf("IsOurs(%q) != %v", cmd, want)
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestProjectHooksAndExclude(t *testing.T) {
	gitEnv(t)
	dir := t.TempDir()
	proj := filepath.Join(dir, "proj")
	run(t, "git", "init", "-q", proj)
	backups := BackupDir(filepath.Join(dir, "state"))
	if _, err := InstallHooks(ProjectSettings(proj), testCmds, backups, false); err != nil {
		t.Fatal(err)
	}
	if note, err := EnsureIgnored(proj, SettingsRel); err != nil || note == "" {
		t.Fatalf("%q %v", note, err)
	}
	if note, _ := EnsureIgnored(proj, SettingsRel); note != "" {
		t.Fatal("excluded twice")
	}
	run(t, "git", "-C", proj, "check-ignore", "-q", SettingsRel)
	if _, err := UninstallHooks(ProjectSettings(proj), backups, false); err != nil {
		t.Fatal(err)
	}
	if data := readJSON(t, ProjectSettings(proj)); len(data) != 0 {
		t.Fatalf("%v", data)
	}
}

func TestSyncCoversWorktrees(t *testing.T) {
	gitEnv(t)
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	root := filepath.Join(tmp, "projects")
	repo := filepath.Join(root, "repo")
	backups := BackupDir(filepath.Join(tmp, "state"))
	run(t, "git", "init", "-q", repo)
	run(t, "git", "-C", repo, "commit", "-q", "--allow-empty", "-m", "x")
	wt := filepath.Join(tmp, "elsewhere", "wt")
	run(t, "git", "-C", repo, "worktree", "add", "-q", wt)
	os.MkdirAll(filepath.Join(wt, ".claude"), 0o755)
	os.WriteFile(filepath.Join(wt, ".claude", LegacyBackup), []byte(`{"old": true}`), 0o644)

	done, err := SyncHooks([]string{root}, testCmds, nil, backups)
	if err != nil || !reflect.DeepEqual(sorted(done), sorted([]string{repo, wt})) {
		t.Fatalf("%v %v", done, err)
	}
	if exists(filepath.Join(wt, ".claude", LegacyBackup)) {
		t.Fatal("legacy backup left in the checkout")
	}
	entries, _ := os.ReadDir(filepath.Join(wt, ".claude"))
	if len(entries) != 1 || entries[0].Name() != "settings.local.json" {
		t.Fatalf("%v", entries)
	}
	if status := run(t, "git", "-C", wt, "status", "--porcelain", "--ignored=no"); strings.Contains(status, ".claude") {
		t.Fatalf("devmonitor files show up in git: %s", status)
	}
	if !HasHooks(wt, testCmds) {
		t.Fatal("worktree without hooks")
	}
	if done, _ := SyncHooks([]string{root}, testCmds, nil, backups); len(done) != 0 {
		t.Fatalf("not idempotent: %v", done)
	}
	sig := SyncSignature([]string{root})
	if SyncSignature([]string{root}) != sig {
		t.Fatal("signature not stable")
	}
	wt2 := filepath.Join(tmp, "elsewhere", "wt2")
	run(t, "git", "-C", repo, "worktree", "add", "-q", wt2)
	if SyncSignature([]string{root}) == sig {
		t.Fatal("new worktree not noticed")
	}
	os.WriteFile(ProjectSettings(wt), []byte("{}"), 0o644) // hooks removed by hand
	done, _ = SyncHooks([]string{root}, testCmds, []string{"codex"}, backups)
	want := []string{wt, wt2, repo + " (codex)", wt + " (codex)", wt2 + " (codex)"}
	if !reflect.DeepEqual(sorted(done), sorted(want)) {
		t.Fatalf("%v", done)
	}
	if status := run(t, "git", "-C", repo, "status", "--porcelain"); status != "" {
		t.Fatalf("adapter files show up in git: %s", status)
	}
}

func TestSkillLink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "skills", "devmonitor")
	os.MkdirAll(src, 0o755)
	root := filepath.Join(dir, "home", ".claude", "skills")
	if _, err := InstallSkill(root, src); err != nil {
		t.Fatal(err)
	}
	if out, err := InstallSkill(root, src); err != nil || !strings.Contains(out, "already linked") {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := InstallSkill(root, filepath.Join(dir, "other")); err == nil {
		t.Fatal("foreign link replaced")
	}
	if out, _ := UninstallSkill(root); !strings.Contains(out, "removed") {
		t.Fatal(out)
	}
	if out, _ := UninstallSkill(root); out != "no devmonitor skill link found" {
		t.Fatal(out)
	}
}

// plistArgs returns ProgramArguments of a launchd plist.
func plistArgs(t *testing.T, plist string) []string {
	t.Helper()
	var doc struct {
		Dict struct {
			Inner []byte `xml:",innerxml"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal([]byte(plist), &doc); err != nil {
		t.Fatalf("invalid plist: %v", err)
	}
	var parts struct {
		Arrays []struct {
			Strings []string `xml:"string"`
		} `xml:"array"`
	}
	if err := xml.Unmarshal([]byte("<x>"+string(doc.Dict.Inner)+"</x>"), &parts); err != nil || len(parts.Arrays) != 1 {
		t.Fatalf("plist arrays: %v", err)
	}
	return parts.Arrays[0].Strings
}

func TestServiceFiles(t *testing.T) {
	plist := LaunchdPlist("l", []string{"/a & b/devmonitor-engine", "run"}, "/usr/bin", "/tmp/x.log")
	if got := plistArgs(t, plist); !reflect.DeepEqual(got, []string{"/a & b/devmonitor-engine", "run"}) {
		t.Fatalf("%v", got)
	}
	if !strings.Contains(plist, "<key>AssociatedBundleIdentifiers</key><string>dev.devmonitor.engine</string>") {
		t.Fatal("no bundle id")
	}
	if !strings.Contains(SystemdUnit("/usr/bin/devmonitor"), "\nExecStart=/usr/bin/devmonitor run\n") ||
		!strings.Contains(SystemdUnit("/a b/50%/devmonitor"), `ExecStart="/a b/50%%/devmonitor" run`) {
		t.Fatal(SystemdUnit("/a b/50%/devmonitor"))
	}

	home := t.TempDir()
	calls := 0
	orig := runCommand
	runCommand = func(string, ...string) (string, error) { calls++; return "", nil }
	defer func() { runCommand = orig }()
	out, err := InstallService(ServiceOptions{Home: home, Binary: "/usr/bin/devmonitor", StateDir: filepath.Join(home, "state")})
	if err != nil || !strings.Contains(out, "unit written") {
		t.Fatalf("%q %v", out, err)
	}
	unit, _ := os.ReadFile(ServicePath(home, false))
	if !strings.Contains(string(unit), "ExecStart=/usr/bin/devmonitor run") || calls != 0 {
		t.Fatal(string(unit))
	}

	// macOS variant: the app's copy of the binary spawns the installed binary.
	bin := filepath.Join(home, "devmonitor")
	os.WriteFile(bin, []byte("bin"), 0o755)
	origSign := macos.Codesign
	macos.Codesign = func(...string) error { return nil }
	defer func() { macos.Codesign = origSign }()
	out, err = InstallService(ServiceOptions{Home: home, Binary: bin, StateDir: filepath.Join(home, "state"), Darwin: true})
	if err != nil || !strings.Contains(out, "engine app:") {
		t.Fatalf("%q %v", out, err)
	}
	b, _ := os.ReadFile(ServicePath(home, true))
	if got := plistArgs(t, string(b)); !reflect.DeepEqual(got, []string{macos.ExecutablePath(macos.AppDir(home)), "spawn", bin, "run"}) {
		t.Fatalf("%v", got)
	}
}
