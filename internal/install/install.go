// Package install installs devmonitor into Claude Code: per-project hooks, the skill link
// and the engine service (systemd user unit on Linux, launchd agent on macOS).
//
// The only file devmonitor writes into a checkout is the git-ignored
// .claude/settings.local.json (plus agent adapter files, see package adapters). Backups
// go to the state dir.
package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/adapters"
	"github.com/benouarets-dev/devmonitor/internal/procs"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// HookEvents lists every Claude Code event devmonitor understands. No matcher: each
// entry matches all.
var HookEvents = []string{
	"SessionStart",
	"UserPromptSubmit",
	"PreToolUse",
	"PostToolUse",
	"PostToolUseFailure",
	"PermissionRequest",
	"Notification",
	"Stop",
	"StopFailure",
	"SubagentStart",
	"SubagentStop",
	"SessionEnd",
}

// InboxEvents get the message listener (asyncRewake: its exit code 2 wakes the session
// with the messages).
var InboxEvents = []string{"SessionStart", "Stop"}

const (
	// HookTimeout is the timeout of the observing hook, in seconds.
	HookTimeout = 10
	// InboxTimeout is the timeout of the inbox listener, in seconds.
	InboxTimeout = 24 * 3600
	// SettingsRel is the per-project settings file, relative to the project.
	SettingsRel = ".claude/settings.local.json"
	// LegacyBackup is the backup file older versions left inside checkouts.
	LegacyBackup = "settings.local.json.devmonitor-bak"
)

// Markers are substrings that mark a hook command as devmonitor's: the old Python entries
// (bin/devmonitor-hook, bin/devmonitor-inbox, the bin/devmonitor wrapper) included, so a
// sync replaces them in place instead of adding duplicates.
var Markers = []string{"devmonitor-hook", "devmonitor hook", "devmonitor-inbox", "devmonitor inbox", "bin/devmonitor"}

// oursRe also catches a quoted binary path: '/a b/devmonitor' hook.
var oursRe = regexp.MustCompile(`devmonitor[^\s'"/\\]*'?\s+(hook|inbox)(\s|$)`)

// IsOurs reports whether a hook command is devmonitor's.
func IsOurs(command string) bool {
	for _, m := range Markers {
		if strings.Contains(command, m) {
			return true
		}
	}
	return oursRe.MatchString(command)
}

// Commands are the commands devmonitor writes into Claude Code settings.
type Commands struct {
	Binary string // absolute path of the devmonitor binary (agent adapters)
	Hook   string // `<binary> hook`
	Inbox  string // `<binary> inbox`; "" leaves the inbox listener out
}

// NewCommands returns the commands for binary ("" = the running executable).
func NewCommands(binary string) Commands {
	b := adapters.ResolveBinary(binary)
	q := procs.ShellQuote(b)
	return Commands{Binary: b, Hook: q + " hook", Inbox: q + " inbox"}
}

func (c Commands) inboxHook() map[string]any {
	return map[string]any{"type": "command", "command": c.Inbox, "timeout": InboxTimeout, "asyncRewake": true}
}

func isOursEntry(entry any) bool {
	e, ok := entry.(map[string]any)
	if !ok {
		return false
	}
	hooks, _ := e["hooks"].([]any)
	for _, h := range hooks {
		if hm, ok := h.(map[string]any); ok {
			if cmd, _ := hm["command"].(string); IsOurs(cmd) {
				return true
			}
		}
	}
	return false
}

// MergeHooks removes old devmonitor entries, then adds one per event (plus the inbox
// listener on InboxEvents). Foreign hooks stay.
func MergeHooks(settings map[string]any, c Commands) map[string]any {
	StripHooks(settings)
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		hooks = map[string]any{}
		settings["hooks"] = hooks
	}
	for _, event := range HookEvents {
		// async: Claude Code does not wait for the hook (devmonitor only observes).
		entry := []any{map[string]any{"type": "command", "command": c.Hook, "timeout": HookTimeout, "async": true}}
		if c.Inbox != "" && contains(InboxEvents, event) {
			entry = append(entry, c.inboxHook())
		}
		existing, _ := hooks[event].([]any)
		hooks[event] = append(existing, map[string]any{"hooks": entry})
	}
	return settings
}

// StripHooks removes devmonitor's entries; emptied events and an empty hooks key go too.
func StripHooks(settings map[string]any) map[string]any {
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		return settings
	}
	for event, raw := range hooks {
		list, ok := raw.([]any)
		if !ok {
			continue
		}
		kept := []any{}
		for _, e := range list {
			if !isOursEntry(e) {
				kept = append(kept, e)
			}
		}
		if len(kept) > 0 {
			hooks[event] = kept
		} else {
			delete(hooks, event)
		}
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	return settings
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ProjectSettings is the per-project settings file, never committed.
func ProjectSettings(project string) string {
	return filepath.Join(project, ".claude", "settings.local.json")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// GitProjects lists the git repos directly under root, sorted.
func GitProjects(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		p := filepath.Join(root, e.Name())
		if isDir(p) && exists(filepath.Join(p, ".git")) {
			out = append(out, p)
		}
	}
	return out
}

// Worktrees lists every existing worktree of a repo (agent worktrees and the main one).
func Worktrees(repo string) []string {
	cmd := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain")
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := outputTimeout(cmd, 10*time.Second)
	if err != nil {
		return []string{repo}
	}
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok && isDir(p) {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return []string{repo}
	}
	return paths
}

func outputTimeout(cmd *exec.Cmd, d time.Duration) (string, error) {
	var buf strings.Builder
	cmd.Stdout = &buf
	if err := cmd.Start(); err != nil {
		return "", err
	}
	timer := time.AfterFunc(d, func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	timer.Stop()
	return buf.String(), err
}

// resolve is Python's Path.resolve(): absolute, symlinks resolved as far as the path exists.
func resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	if r, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(r, filepath.Base(abs))
	}
	return abs
}

// ProjectDirs lists every repo under roots and, with withWorktrees, all their worktrees,
// resolved and without duplicates.
func ProjectDirs(roots []string, withWorktrees bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, root := range roots {
		for _, repo := range GitProjects(root) {
			dirs := []string{repo}
			if withWorktrees {
				dirs = Worktrees(repo)
			}
			for _, d := range dirs {
				d = resolve(d)
				if !seen[d] {
					seen[d] = true
					out = append(out, d)
				}
			}
		}
	}
	return out
}

func toInt(v any) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case float64:
		return int64(t), float64(int64(t)) == t
	case int:
		return int64(t), true
	}
	return 0, false
}

func isInboxHook(h map[string]any, c Commands) bool {
	if len(h) != 4 || h["type"] != "command" || h["command"] != c.Inbox || h["asyncRewake"] != true {
		return false
	}
	n, ok := toInt(h["timeout"])
	return ok && n == InboxTimeout
}

// HasHooks reports whether the project's settings hold current devmonitor hooks for every
// event (and the inbox listener when c.Inbox is set).
func HasHooks(project string, c Commands) bool {
	data := store.ReadMap(ProjectSettings(project))
	hooks, ok := data["hooks"].(map[string]any)
	if !ok {
		return false
	}
	each := func(event string, fn func(map[string]any) bool) bool {
		entries, _ := hooks[event].([]any)
		for _, e := range entries {
			em, _ := e.(map[string]any)
			hs, _ := em["hooks"].([]any)
			for _, h := range hs {
				if hm, ok := h.(map[string]any); ok && fn(hm) {
					return true
				}
			}
		}
		return false
	}
	for _, event := range HookEvents {
		if !each(event, func(h map[string]any) bool { return h["command"] == c.Hook && h["async"] == true }) {
			return false
		}
	}
	if c.Inbox != "" {
		for _, event := range InboxEvents {
			if !each(event, func(h map[string]any) bool { return isInboxHook(h, c) }) {
				return false
			}
		}
	}
	return true
}

func mtime(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.ModTime().UnixNano()
}

// SyncSignature is a cheap fingerprint of everything that can add a project folder or
// break its hooks: the roots' listings, each repo's .git/worktrees and each known settings
// file. Only stat calls, no git process.
func SyncSignature(roots []string) string {
	var b strings.Builder
	part := func(path string, values ...int64) {
		b.WriteString(path)
		for _, v := range values {
			b.WriteByte(' ')
			b.WriteString(strconv.FormatInt(v, 10))
		}
		b.WriteByte('\n')
	}
	for _, root := range roots {
		part(root, mtime(root))
		for _, repo := range GitProjects(root) {
			wtDir := filepath.Join(repo, ".git", "worktrees")
			part(repo, mtime(wtDir), mtime(ProjectSettings(repo)), mtime(filepath.Join(repo, ".claude", LegacyBackup)))
			entries, err := os.ReadDir(wtDir)
			if err != nil {
				continue
			}
			for _, wt := range entries {
				gitdir, err := os.ReadFile(filepath.Join(wtDir, wt.Name(), "gitdir"))
				if err != nil {
					continue
				}
				checkout := filepath.Dir(strings.TrimSpace(string(gitdir)))
				part(checkout, mtime(ProjectSettings(checkout)), mtime(filepath.Join(checkout, ".claude", LegacyBackup)))
			}
		}
	}
	return b.String()
}

// SyncHooks installs per-project hooks wherever they are missing or outdated, then the
// given agent adapters. It returns what it changed. A broken project does not stop the
// others; their errors come back joined.
func SyncHooks(roots []string, c Commands, agentAdapters []string, backupDir string) ([]string, error) {
	var done []string
	var errs []error
	projects := ProjectDirs(roots, true)
	for _, project := range projects {
		if _, err := MoveLegacyBackup(project, backupDir); err != nil {
			errs = append(errs, err)
		}
		if HasHooks(project, c) {
			continue
		}
		if _, err := InstallHooks(ProjectSettings(project), c, backupDir, false); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := EnsureIgnored(project, SettingsRel); err != nil {
			errs = append(errs, err)
		}
		done = append(done, project)
	}
	for _, project := range projects {
		for _, agent := range agentAdapters {
			note, err := adapters.Install(project, agent, c.Binary, false)
			if err != nil {
				continue
			}
			if note != "" && !strings.HasPrefix(note, "skipped") {
				done = append(done, fmt.Sprintf("%s (%s)", project, agent))
			}
		}
	}
	return done, errors.Join(errs...)
}

// EnsureIgnored adds rel to the repo's .git/info/exclude (common dir, from
// `git rev-parse --git-common-dir`) unless git already ignores it.
func EnsureIgnored(project, rel string) (string, error) {
	return adapters.EnsureIgnored(project, rel)
}

func loadSettings(path string) (map[string]any, error) {
	text, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	v, err := adapters.ParsePayloadStrict(text)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a JSON object", path)
	}
	return m, nil
}

// BackupDir is where backups of settings files go: the state dir, never next to the
// settings file (a file inside a checkout shows up as untracked and breaks gates).
func BackupDir(stateDir string) string {
	return filepath.Join(stateDir, "backups")
}

func backupBase(backupDir, path string) string {
	return filepath.Join(backupDir, store.SafeName(strings.TrimLeft(resolve(path), "/")))
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// saveSettings writes settings. It keeps `<base>.original.json` (before devmonitor first
// touched the file, never overwritten) and `<base>.last.json` (before this write) in
// backupDir.
func saveSettings(path string, data map[string]any, backupDir string) (string, error) {
	note := ""
	if exists(path) {
		base := backupBase(backupDir, path)
		if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
			return "", err
		}
		if original := base + ".original.json"; !exists(original) {
			if err := copyFile(path, original); err != nil {
				return "", err
			}
		}
		last := base + ".last.json"
		if err := copyFile(path, last); err != nil {
			return "", err
		}
		note = " (backup: " + last + ")"
	}
	if _, err := store.WriteJSON(path, data, false); err != nil {
		return "", err
	}
	return note, nil
}

// MoveLegacyBackup moves a settings.local.json.devmonitor-bak left inside a checkout by
// older versions into backupDir (as the original, if none is kept yet).
func MoveLegacyBackup(project, backupDir string) (string, error) {
	legacy := filepath.Join(project, ".claude", LegacyBackup)
	if st, err := os.Stat(legacy); err != nil || !st.Mode().IsRegular() {
		return "", nil
	}
	base := backupBase(backupDir, ProjectSettings(project))
	if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
		return "", err
	}
	target := base + ".original.json"
	if exists(target) {
		target = base + ".legacy.json"
	}
	if err := os.Rename(legacy, target); err != nil {
		// Another file system: copy and remove.
		if err := copyFile(legacy, target); err != nil {
			return "", err
		}
		if err := os.Remove(legacy); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("moved %s -> %s", legacy, target), nil
}

func hooksJSON(data map[string]any) string {
	hooks, ok := data["hooks"]
	if !ok {
		hooks = map[string]any{}
	}
	b, _ := json.MarshalIndent(hooks, "", "  ")
	return string(b)
}

// InstallHooks merges devmonitor's hooks into a settings file (backups in backupDir).
// With dryRun it returns the resulting hooks as JSON and writes nothing.
func InstallHooks(path string, c Commands, backupDir string, dryRun bool) (string, error) {
	data, err := loadSettings(path)
	if err != nil {
		return "", err
	}
	MergeHooks(data, c)
	if dryRun {
		return hooksJSON(data), nil
	}
	note, err := saveSettings(path, data, backupDir)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("devmonitor hooks for %d events written to %s%s", len(HookEvents), path, note), nil
}

// UninstallHooks removes devmonitor's hooks from a settings file.
func UninstallHooks(path, backupDir string, dryRun bool) (string, error) {
	data, err := loadSettings(path)
	if err != nil {
		return "", err
	}
	StripHooks(data)
	if dryRun {
		return hooksJSON(data), nil
	}
	if _, err := saveSettings(path, data, backupDir); err != nil {
		return "", err
	}
	return "devmonitor hooks removed from " + path, nil
}

// SkillRoot is Claude Code's skill folder under home.
func SkillRoot(home string) string {
	return filepath.Join(home, ".claude", "skills")
}

// InstallSkill links targetRoot/devmonitor to src (the repo's skills/devmonitor).
func InstallSkill(targetRoot, src string) (string, error) {
	target := filepath.Join(targetRoot, "devmonitor")
	if err := os.MkdirAll(targetRoot, 0o755); err != nil {
		return "", err
	}
	if st, err := os.Lstat(target); err == nil {
		if st.Mode()&os.ModeSymlink != 0 && resolve(target) == resolve(src) {
			return fmt.Sprintf("skill already linked: %s -> %s", target, src), nil
		}
		return "", fmt.Errorf("%s exists and is not devmonitor's link; remove it first", target)
	}
	if err := os.Symlink(src, target); err != nil {
		return "", err
	}
	return fmt.Sprintf("skill linked: %s -> %s", target, src), nil
}

// UninstallSkill removes the skill link (never a real folder).
func UninstallSkill(targetRoot string) (string, error) {
	target := filepath.Join(targetRoot, "devmonitor")
	if st, err := os.Lstat(target); err == nil && st.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(target); err != nil {
			return "", err
		}
		return "skill link removed: " + target, nil
	}
	return "no devmonitor skill link found", nil
}
